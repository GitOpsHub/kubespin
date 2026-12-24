package azure

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v6"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
)

// serviceCIDR/dnsServiceIP are the Kubernetes service network AKS is given.
// AKS otherwise defaults the service CIDR to 10.0.0.0/16, which collides with
// the 10.0.0.0/16 VNet (and its 10.0.1.0/24 subnet) EnsureNetwork creates by
// default, so an explicit, disjoint range must always be supplied.
const (
	serviceCIDR  = "172.16.0.0/16"
	dnsServiceIP = "172.16.0.10"
)

// ClusterProvisioner creates and reconciles AKS clusters.
type ClusterProvisioner struct {
	c *Clients
}

// NewClusterProvisioner builds an AKS provisioner over the given clients.
func NewClusterProvisioner(c *Clients) *ClusterProvisioner { return &ClusterProvisioner{c: c} }

// Provider identifies this implementation's cloud.
func (p *ClusterProvisioner) Provider() core.Provider { return core.ProviderAzure }

// Create requests a cluster and its node pools.
//
// It is idempotent at every step: an existing cluster or node pool is left
// alone rather than treated as an error, so a resumed run passes straight
// through to whatever is still missing.
func (p *ClusterProvisioner) Create(ctx context.Context, spec core.ClusterSpec) error {
	if err := validateForAKS(spec); err != nil {
		return err
	}

	state, err := p.Describe(ctx, spec)
	if err != nil {
		return err
	}

	if state.Status == provisioner.StatusAbsent {
		return p.createCluster(ctx, spec)
	}

	if state.Status == provisioner.StatusActive {
		return p.ensureNodePools(ctx, spec, nil)
	}
	return nil
}

func (p *ClusterProvisioner) createCluster(ctx context.Context, spec core.ClusterSpec) error {
	n := names{spec}

	location := spec.Region
	subnetID := ""
	if len(spec.Subnets) > 0 {
		subnetID = spec.Subnets[0]
	}
	agentPools := []*armcontainerservice.ManagedClusterAgentPoolProfile{}
	if len(spec.NodePools) > 0 {
		agentPools = append(agentPools, agentPoolProfile(spec.NodePools[0], subnetID))
	}

	cluster := armcontainerservice.ManagedCluster{
		Location: &location,
		// Explicitly requesting the Free tier avoids relying on whatever the
		// API version's implicit default happens to be (it has changed
		// across AKS API versions) — this guarantees no control-plane charge
		// rather than trusting an undocumented default.
		SKU: &armcontainerservice.ManagedClusterSKU{
			Name: ptr(armcontainerservice.ManagedClusterSKUNameBase),
			Tier: ptr(armcontainerservice.ManagedClusterSKUTierFree),
		},
		Identity: &armcontainerservice.ManagedClusterIdentity{
			Type: ptr(armcontainerservice.ResourceIdentityTypeSystemAssigned),
		},
		Tags: tags(spec),
		Properties: &armcontainerservice.ManagedClusterProperties{
			DNSPrefix:         ptr(n.cluster()),
			AgentPoolProfiles: agentPools,
			APIServerAccessProfile: &armcontainerservice.ManagedClusterAPIServerAccessProfile{
				EnablePrivateCluster: ptr(spec.Access == core.AccessPrivate),
				AuthorizedIPRanges:   ptrSlice(canonicalCIDRs(spec.AuthorizedCIDRs)),
			},
			OidcIssuerProfile: &armcontainerservice.ManagedClusterOIDCIssuerProfile{
				Enabled: ptr(true),
			},
			SecurityProfile: &armcontainerservice.ManagedClusterSecurityProfile{
				WorkloadIdentity: &armcontainerservice.ManagedClusterSecurityProfileWorkloadIdentity{
					Enabled: ptr(true),
				},
			},
			NetworkProfile: &armcontainerservice.NetworkProfile{
				NetworkPlugin: ptr(armcontainerservice.NetworkPluginAzure),
				ServiceCidr:   ptr(serviceCIDR),
				DNSServiceIP:  ptr(dnsServiceIP),
			},
		},
	}
	if spec.KubernetesVersion != "" {
		cluster.Properties.KubernetesVersion = ptr(spec.KubernetesVersion)
	}

	if err := p.c.cluster.CreateOrUpdate(ctx, n.resourceGroup(), n.cluster(), cluster); err != nil {
		return fmt.Errorf("creating AKS cluster %s: %w", spec.ID, err)
	}
	p.c.logger.Info("Requested AKS Cluster", "region", spec.Region)
	return nil
}

// agentPoolProfile always builds a System-mode, on-demand pool. AKS requires
// the cluster's initial/default agent pool to be System mode, and System
// pools cannot use Spot priority (they may need to host system pods at any
// time, which a pool subject to eviction can't guarantee) — so pool.
// CapacityType is intentionally not read here. Cost-sensitive Azure dev
// clusters get their savings from a small VMSize instead of spot pricing.
func agentPoolProfile(pool core.NodePool, subnetID string) *armcontainerservice.ManagedClusterAgentPoolProfile {
	name := pool.Name
	profile := &armcontainerservice.ManagedClusterAgentPoolProfile{
		Name:              &name,
		VMSize:            ptr(pool.InstanceType),
		Count:             ptr(pool.DesiredSize),
		MinCount:          ptr(pool.MinSize),
		MaxCount:          ptr(pool.MaxSize),
		EnableAutoScaling: ptr(true),
		NodeLabels:        ptrMap(pool.Labels),
		Mode:              ptr(armcontainerservice.AgentPoolModeSystem),
		// The API documents no default, and AKS has dropped availability sets.
		Type: ptr(armcontainerservice.AgentPoolTypeVirtualMachineScaleSets),
	}
	if subnetID != "" {
		profile.VnetSubnetID = ptr(subnetID)
	}
	if pool.DiskSizeGB > 0 {
		profile.OSDiskSizeGB = ptr(pool.DiskSizeGB)
	}
	return profile
}

// Describe reports the cluster's current state.
func (p *ClusterProvisioner) Describe(ctx context.Context, spec core.ClusterSpec) (provisioner.ClusterState, error) {
	n := names{spec}

	cluster, err := p.c.cluster.Get(ctx, n.resourceGroup(), n.cluster())
	if err != nil {
		if code(err) == 404 {
			// Absent is a normal answer while polling, not an error.
			return provisioner.ClusterState{Status: provisioner.StatusAbsent}, nil
		}
		return provisioner.ClusterState{}, fmt.Errorf("describing AKS cluster %s: %w", spec.ID, err)
	}
	if cluster.Properties == nil {
		return provisioner.ClusterState{Status: provisioner.StatusCreating}, nil
	}

	props := cluster.Properties
	state := provisioner.ClusterState{
		Status:  normaliseStatus(deref(props.ProvisioningState)),
		Version: deref(props.CurrentKubernetesVersion),
		Access:  accessFrom(props.APIServerAccessProfile),
	}
	if props.Fqdn != nil {
		state.Endpoint = deref(props.Fqdn)
	} else if props.PrivateFQDN != nil {
		state.Endpoint = deref(props.PrivateFQDN)
	}
	if props.OidcIssuerProfile != nil {
		state.OIDCIssuer = deref(props.OidcIssuerProfile.IssuerURL)
	}
	if props.NodeResourceGroup != nil {
		// The node resource group is where AKS places the cluster's NSG, so it
		// is the network scope egress rules are provisioned against.
		state.NetworkID = deref(props.NodeResourceGroup)
	}

	if state.Status == provisioner.StatusActive {
		pools, err := p.describeNodePools(ctx, spec)
		if err != nil {
			return state, err
		}
		state.NodePools = pools
	}

	return state, nil
}

func normaliseStatus(provisioningState string) provisioner.Status {
	switch provisioningState {
	case "Succeeded":
		return provisioner.StatusActive
	case "Creating":
		return provisioner.StatusCreating
	case "Updating", "Upgrading", "Scaling":
		return provisioner.StatusUpdating
	case "Deleting":
		return provisioner.StatusDeleting
	case "Failed", "Canceled":
		return provisioner.StatusFailed
	default:
		return provisioner.StatusCreating
	}
}

func accessFrom(profile *armcontainerservice.ManagedClusterAPIServerAccessProfile) core.Access {
	if profile != nil && profile.EnablePrivateCluster != nil && *profile.EnablePrivateCluster {
		return core.AccessPrivate
	}
	return core.AccessPublic
}

func (p *ClusterProvisioner) describeNodePools(ctx context.Context, spec core.ClusterSpec) ([]core.NodePool, error) {
	listed, err := p.listAgentPools(ctx, spec)
	if err != nil {
		return nil, err
	}
	return nodePoolsFrom(listed), nil
}

func (p *ClusterProvisioner) listAgentPools(ctx context.Context, spec core.ClusterSpec) ([]*armcontainerservice.AgentPool, error) {
	n := names{spec}
	listed, err := p.c.cluster.ListAgentPools(ctx, n.resourceGroup(), n.cluster())
	if err != nil {
		return nil, fmt.Errorf("listing node pools for %s: %w", spec.ID, err)
	}
	return listed, nil
}

func nodePoolsFrom(listed []*armcontainerservice.AgentPool) []core.NodePool {
	pools := make([]core.NodePool, 0, len(listed))
	for _, ap := range listed {
		if ap.Properties == nil {
			continue
		}
		pool := core.NodePool{
			Name:         deref(ap.Name),
			InstanceType: deref(ap.Properties.VMSize),
			MinSize:      derefInt32(ap.Properties.MinCount),
			MaxSize:      derefInt32(ap.Properties.MaxCount),
			DesiredSize:  derefInt32(ap.Properties.Count),
			DiskSizeGB:   derefInt32(ap.Properties.OSDiskSizeGB),
			Labels:       derefMap(ap.Properties.NodeLabels),
		}
		pools = append(pools, pool)
	}

	slices.SortFunc(pools, func(a, b core.NodePool) int { return strings.Compare(a.Name, b.Name) })
	return pools
}

// agentPoolSubnet returns the VNet subnet the cluster's live pools run in.
func agentPoolSubnet(listed []*armcontainerservice.AgentPool) string {
	for _, ap := range listed {
		if ap.Properties == nil {
			continue
		}
		if subnet := deref(ap.Properties.VnetSubnetID); subnet != "" {
			return subnet
		}
	}
	return ""
}

// Reconcile brings an existing cluster in line with the spec.
//
// It reports whether it changed anything as data. `apply` proves it made no
// cloud calls when nothing differs, and that cannot be inferred by diffing
// state before and after.
func (p *ClusterProvisioner) Reconcile(ctx context.Context, spec core.ClusterSpec) (provisioner.Change, error) {
	var change provisioner.Change

	state, err := p.Describe(ctx, spec)
	if err != nil {
		return change, err
	}
	if state.Status == provisioner.StatusAbsent {
		return change, fmt.Errorf("%w: %s", provisioner.ErrNotFound, spec.ID)
	}

	accessChange, err := p.reconcileAccess(ctx, spec, state)
	if err != nil {
		return change, err
	}
	change.Merge(accessChange)

	if err := p.ensureNodePools(ctx, spec, &change); err != nil {
		return change, err
	}
	if err := p.ensureNetworkAccess(ctx, spec, &change); err != nil {
		return change, err
	}
	return change, nil
}

// reconcileAccess converges the API server allowlist. A spec that lists no
// CIDRs leaves the live allowlist alone, so an apply never widens exposure.
//
// The access mode itself is refused rather than sent: AKS only toggles it on
// clusters with API Server VNet Integration, which kubespin does not create.
func (p *ClusterProvisioner) reconcileAccess(
	ctx context.Context, spec core.ClusterSpec, state provisioner.ClusterState,
) (provisioner.Change, error) {
	if state.Access != spec.Access {
		return provisioner.Change{}, fmt.Errorf(
			"cluster %s: access is %s, spec wants %s: AKS cannot switch an existing cluster between "+
				"private and public; create a new cluster instead", spec.ID, state.Access, spec.Access)
	}
	if spec.Access != core.AccessPublic || len(spec.AuthorizedCIDRs) == 0 {
		return provisioner.Change{}, nil
	}

	n := names{spec}
	cluster, err := p.c.cluster.Get(ctx, n.resourceGroup(), n.cluster())
	if err != nil {
		return provisioner.Change{}, fmt.Errorf("reading %s before updating access: %w", spec.ID, err)
	}
	if cluster.Properties == nil {
		return provisioner.Change{}, fmt.Errorf("reading %s before updating access: response has no properties", spec.ID)
	}

	// Edited in place, so the profile's other live fields survive the PUT.
	profile := cluster.Properties.APIServerAccessProfile
	if profile == nil {
		profile = &armcontainerservice.ManagedClusterAPIServerAccessProfile{}
		cluster.Properties.APIServerAccessProfile = profile
	}
	current := make([]string, 0, len(profile.AuthorizedIPRanges))
	for _, cidr := range profile.AuthorizedIPRanges {
		current = append(current, deref(cidr))
	}
	want := canonicalCIDRs(spec.AuthorizedCIDRs)
	if slices.Equal(canonicalCIDRs(current), want) {
		return provisioner.Change{}, nil
	}
	profile.AuthorizedIPRanges = ptrSlice(want)

	if err := p.c.cluster.Update(ctx, n.resourceGroup(), n.cluster(), *cluster); err != nil {
		return provisioner.Change{}, fmt.Errorf("updating authorized CIDRs for %s: %w", spec.ID, err)
	}
	detail := "authorized CIDRs -> " + strings.Join(want, ", ")
	p.c.logger.Info("Updated API Server Access", "changes", []string{detail})

	return provisioner.Change{Changed: true, Details: []string{detail}}, nil
}

// canonicalCIDRs masks, sorts and dedupes CIDRs, so two spellings of the same
// allowlist compare equal. A bare IP, which AKS may hold, is a single-host range.
func canonicalCIDRs(cidrs []string) []string {
	out := make([]string, 0, len(cidrs))
	for _, cidr := range cidrs {
		if prefix, err := netip.ParsePrefix(cidr); err == nil {
			cidr = prefix.Masked().String()
		} else if addr, err := netip.ParseAddr(cidr); err == nil {
			cidr = netip.PrefixFrom(addr, addr.BitLen()).String()
		}
		out = append(out, cidr)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ensureNodePools creates missing node pools and converges drifted
// autoscaler bounds. It never deletes: removing a node pool evicts running
// workloads, which is a decision that belongs to a human rather than to a
// reconcile loop.
//
// Only min/max are compared. A pool's live Count moves whenever the AKS
// cluster autoscaler acts, and resetting it to spec's DesiredSize on every
// apply would fight the autoscaler and report a change on every run.
func (p *ClusterProvisioner) ensureNodePools(
	ctx context.Context, spec core.ClusterSpec, change *provisioner.Change,
) error {
	listed, err := p.listAgentPools(ctx, spec)
	if err != nil {
		return err
	}
	existing := nodePoolsFrom(listed)

	n := names{spec}
	subnetID := ""
	if len(spec.Subnets) > 0 {
		subnetID = spec.Subnets[0]
	} else {
		// A ready cluster's apply carries no subnets for a kubespin-managed
		// VNet: only the create path resolves them through EnsureNetwork. A
		// new pool has to join the subnet the cluster's pools already run
		// in, since AKS rejects a pool outside the cluster's VNet.
		subnetID = agentPoolSubnet(listed)
	}
	for _, want := range spec.NodePools {
		current, found := findPool(existing, want.Name)
		if !found {
			if err := p.c.cluster.CreateOrUpdateAgentPool(
				ctx, n.resourceGroup(), n.cluster(), want.Name, *agentPoolProfileAsPool(want, subnetID),
			); err != nil {
				return fmt.Errorf("creating node pool %s: %w", want.Name, err)
			}
			p.c.logger.Info("Created Node Pool", "pool", want.Name)
			record(change, fmt.Sprintf("create node pool %s", want.Name))
			continue
		}

		if current.InstanceType != want.InstanceType {
			return fmt.Errorf(
				"node pool %s: instance type is %s, spec wants %s: AKS does not allow changing "+
					"vmSize on an existing agent pool; create a differently-named node pool instead",
				want.Name, current.InstanceType, want.InstanceType,
			)
		}

		if current.MinSize == want.MinSize && current.MaxSize == want.MaxSize {
			continue
		}

		// Keep the autoscaler's live count, only moved into the new bounds.
		desired := min(max(current.DesiredSize, want.MinSize), want.MaxSize)
		if err := p.c.cluster.CreateOrUpdateAgentPool(
			ctx, n.resourceGroup(), n.cluster(), want.Name, resizedAgentPool(listed, want, desired),
		); err != nil {
			return fmt.Errorf("resizing node pool %s: %w", want.Name, err)
		}
		p.c.logger.Info("Resized Node Pool", "pool", want.Name,
			"min", want.MinSize, "desired", desired, "max", want.MaxSize)
		record(change, fmt.Sprintf("resize node pool %s to %d-%d",
			want.Name, want.MinSize, want.MaxSize))
	}

	return nil
}

// resizedAgentPool is the live pool with only its scaling and any labels the
// spec lists changed, because the PUT replaces every other setting too.
func resizedAgentPool(
	listed []*armcontainerservice.AgentPool, want core.NodePool, desired int32,
) armcontainerservice.AgentPool {
	var props armcontainerservice.ManagedClusterAgentPoolProfileProperties
	for _, ap := range listed {
		if ap.Properties != nil && deref(ap.Name) == want.Name {
			props = *ap.Properties
		}
	}
	props.Count = ptr(desired)
	props.MinCount = ptr(want.MinSize)
	props.MaxCount = ptr(want.MaxSize)
	props.EnableAutoScaling = ptr(true)
	if len(want.Labels) > 0 {
		props.NodeLabels = ptrMap(want.Labels)
	}
	return armcontainerservice.AgentPool{Name: ptr(want.Name), Properties: &props}
}

// agentPoolProfileAsPool builds a pool added to an existing cluster. One that
// may scale to zero is a User pool: a System pool needs at least one node.
func agentPoolProfileAsPool(pool core.NodePool, subnetID string) *armcontainerservice.AgentPool {
	profile := agentPoolProfile(pool, subnetID)
	if pool.MinSize == 0 {
		profile.Mode = ptr(armcontainerservice.AgentPoolModeUser)
	}
	return &armcontainerservice.AgentPool{
		Name: profile.Name,
		Properties: &armcontainerservice.ManagedClusterAgentPoolProfileProperties{
			VMSize:            profile.VMSize,
			Count:             profile.Count,
			MinCount:          profile.MinCount,
			MaxCount:          profile.MaxCount,
			EnableAutoScaling: profile.EnableAutoScaling,
			NodeLabels:        profile.NodeLabels,
			Mode:              profile.Mode,
			Type:              profile.Type,
			VnetSubnetID:      profile.VnetSubnetID,
			OSDiskSizeGB:      profile.OSDiskSizeGB,
		},
	}
}

// Delete tears down the cluster. AKS deletes its node pools along with it, so
// unlike EKS there is no separate node-pool teardown step.
//
// Deletion is asynchronous: BeginDelete starts the long-running operation and
// this returns once Azure has accepted it, leaving the caller to poll Describe
// (provisioner.WaitUntilGone) until the cluster is really gone. A cluster
// already tearing down is convergence rather than an error — Azure answers a
// second delete against a Deleting cluster with 409, and a retried teardown
// has to resume, not fail.
func (p *ClusterProvisioner) Delete(ctx context.Context, spec core.ClusterSpec) error {
	if done, err := p.alreadyGoing(ctx, spec); err != nil || done {
		return err
	}

	n := names{spec}
	if err := p.c.cluster.Delete(ctx, n.resourceGroup(), n.cluster()); err != nil {
		if code(err) == 404 {
			return nil
		}
		// Lost a race with another teardown between the check above and here.
		if code(err) == 409 {
			if done, derr := p.alreadyGoing(ctx, spec); derr == nil && done {
				return nil
			}
		}
		return fmt.Errorf("deleting AKS cluster %s: %w", spec.ID, err)
	}
	p.c.logger.Info("Requested AKS Cluster Deletion")
	return nil
}

// alreadyGoing reports whether the cluster is gone or on its way out, in which
// case there is nothing left for Delete to request.
func (p *ClusterProvisioner) alreadyGoing(ctx context.Context, spec core.ClusterSpec) (bool, error) {
	state, err := p.Describe(ctx, spec)
	if err != nil {
		return false, err
	}
	return state.Status == provisioner.StatusAbsent || state.Status == provisioner.StatusDeleting, nil
}

// validateForAKS covers requirements AKS adds beyond the shared spec rules.
func validateForAKS(spec core.ClusterSpec) error {
	if len(spec.Subnets) == 0 {
		return fmt.Errorf("%w: AKS requires a subnet", core.ErrInvalidSpec)
	}
	return nil
}

func findPool(pools []core.NodePool, name string) (core.NodePool, bool) {
	for _, pool := range pools {
		if pool.Name == name {
			return pool, true
		}
	}
	return core.NodePool{}, false
}

// record notes a change when the caller is collecting them. Create passes nil,
// because creating a cluster is not a reconcile finding.
func record(change *provisioner.Change, detail string) {
	if change == nil {
		return
	}
	change.Changed = true
	change.Details = append(change.Details, detail)
}

// --- pointer helpers ---
//
// The Azure SDK represents every optional field as a pointer, so these
// convert between kubespin's plain core types and the SDK's *T convention.

func ptr[T any](v T) *T { return &v }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt32(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

func ptrSlice(ss []string) []*string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]*string, len(ss))
	for i, s := range ss {
		out[i] = &s
	}
	return out
}

func ptrMap(m map[string]string) map[string]*string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*string, len(m))
	for k, v := range m {
		out[k] = &v
	}
	return out
}

func derefMap(m map[string]*string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = deref(v)
	}
	return out
}
