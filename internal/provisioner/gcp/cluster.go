package gcp

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
)

// ClusterProvisioner creates and reconciles GKE clusters.
type ClusterProvisioner struct {
	c *Clients

	// pollInterval spaces waitOperation's polls; tests set it to zero.
	pollInterval time.Duration
}

// NewClusterProvisioner builds a GKE provisioner over the given clients.
func NewClusterProvisioner(c *Clients) *ClusterProvisioner {
	return &ClusterProvisioner{c: c, pollInterval: operationPollInterval}
}

// Provider identifies this implementation's cloud.
func (p *ClusterProvisioner) Provider() core.Provider { return core.ProviderGCP }

func (p *ClusterProvisioner) names(spec core.ClusterSpec) names {
	return names{project: p.c.project, spec: spec}
}

// Create requests a cluster and its node pools.
//
// It is idempotent at every step: an existing cluster or node pool is left
// alone rather than treated as an error, so a resumed run passes straight
// through to whatever is still missing.
func (p *ClusterProvisioner) Create(ctx context.Context, spec core.ClusterSpec) error {
	if err := validateForGKE(spec); err != nil {
		return err
	}

	state, err := p.Describe(ctx, spec)
	if err != nil {
		return err
	}

	if state.Status == provisioner.StatusAbsent {
		return p.createCluster(ctx, spec)
	}

	if state.Status == provisioner.StatusActive && !state.Autopilot {
		n, err := p.locate(ctx, p.names(spec))
		if err != nil {
			return err
		}
		return p.ensureNodePools(ctx, n, nil)
	}
	return nil
}

func (p *ClusterProvisioner) createCluster(ctx context.Context, spec core.ClusterSpec) error {
	n := p.names(spec)

	network := ""
	if sub := subnetwork(spec); sub != "" {
		net, err := p.subnetworkNetwork(ctx, spec, sub)
		if err != nil {
			return err
		}
		network = net
	}

	cluster := &containerpb.Cluster{
		Name:                  n.cluster(),
		InitialClusterVersion: spec.KubernetesVersion,
		Network:               network,
		Subnetwork:            subnetwork(spec),
		ResourceLabels:        labels(spec),
		WorkloadIdentityConfig: &containerpb.WorkloadIdentityConfig{
			WorkloadPool: p.c.project + ".svc.id.goog",
		},
		NetworkConfig:               networkConfig(spec),
		ControlPlaneEndpointsConfig: controlPlaneEndpointsConfig(spec),
	}

	if spec.Autopilot {
		// Autopilot manages its own node pools internally and rejects a
		// CreateCluster request that also sets NodePools/InitialNodeCount.
		cluster.Autopilot = &containerpb.Autopilot{Enabled: true}
	} else {
		// The default node pool is not used (InitialNodeCount stays at its
		// zero value); node pools are created explicitly once the control
		// plane is active, mirroring the AWS provisioner.
		zone, err := p.nodeZone(ctx, n)
		if err != nil {
			return err
		}
		cluster.NodePools = []*containerpb.NodePool{placeholderNodePool(spec, zone)}
	}

	_, err := p.c.cluster.CreateCluster(ctx, &containerpb.CreateClusterRequest{
		Parent:  n.parent(),
		Cluster: cluster,
	})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			// Another run got there first; that is convergence, not failure.
			p.c.logger.Debug("GKE Cluster Already Exists")
			return nil
		}
		return fmt.Errorf("creating GKE cluster %s: %w", spec.ID, err)
	}
	p.c.logger.Info("Requested GKE Cluster", "region", spec.Region)
	return nil
}

// placeholderNodePool satisfies GKE's requirement that CreateCluster include
// at least one node pool. It uses the first configured pool's shape; the real
// pools (including this one, if it still needs adjusting) are reconciled by
// ensureNodePools once the control plane is active.
func placeholderNodePool(spec core.ClusterSpec, zone string) *containerpb.NodePool {
	if len(spec.NodePools) == 0 {
		return &containerpb.NodePool{Name: "default", InitialNodeCount: 1}
	}
	pool := spec.NodePools[0]
	return &containerpb.NodePool{
		Name:             pool.Name,
		InitialNodeCount: pool.DesiredSize,
		Locations:        []string{zone},
		Config:           nodeConfig(pool),
		Autoscaling:      nodePoolAutoscaling(pool),
	}
}

// nodePoolAutoscaling is the GKE autoscaler bounds for pool. DesiredSize is
// only the pool's starting size: once it exists, GKE's own autoscaler owns
// the node count.
func nodePoolAutoscaling(pool core.NodePool) *containerpb.NodePoolAutoscaling {
	return &containerpb.NodePoolAutoscaling{
		Enabled:      true,
		MinNodeCount: pool.MinSize,
		MaxNodeCount: pool.MaxSize,
	}
}

// nodeConfig builds a node pool's Config, requesting Spot VMs when the pool's
// CapacityType asks for it.
func nodeConfig(pool core.NodePool) *containerpb.NodeConfig {
	return &containerpb.NodeConfig{
		MachineType: pool.InstanceType,
		Labels:      pool.Labels,
		DiskSizeGb:  pool.DiskSizeGB,
		Spot:        pool.CapacityType == core.CapacityTypeSpot,
	}
}

// nodeZone pins a node pool to a single zone within spec.Region.
//
// A regional GKE control plane otherwise defaults an unzoned node pool's
// Locations to every zone in the region, which silently multiplies
// InitialNodeCount/DesiredSize per zone instead of treating it as the pool's
// total node count — a small pool asking for 2 nodes in a 3-zone region
// gets 6, blowing through regional disk/CPU quota for no operator-visible
// reason. Pinning to one zone keeps DesiredSize meaning what it says; the
// control plane itself stays regional (multi-zone) regardless.
//
// A zonal cluster's pools live in its zone. Otherwise the zone is the
// region's first UP zone rather than an assumed "<region>-a", which several
// regions (us-east1, europe-west1) lack.
func (p *ClusterProvisioner) nodeZone(ctx context.Context, n names) (string, error) {
	if loc := n.controlPlaneLocation(); loc != n.spec.Region {
		return loc, nil
	}
	return firstZone(ctx, p.c.zones, p.c.project, n.spec.Region)
}

func subnetwork(spec core.ClusterSpec) string {
	if len(spec.Subnets) == 0 {
		return ""
	}
	return spec.Subnets[0]
}

// subnetworkNetwork resolves the VPC network a subnetwork belongs to.
//
// GKE does not infer this from Subnetwork alone — an unset Network field
// defaults to the project's "default" VPC, which a kubespin-created (or any
// non-default) subnetwork does not belong to, and cluster creation is
// rejected. Looking the subnetwork up directly, rather than assuming
// kubespin's own deterministic network name, keeps this correct for
// operator-supplied subnets too.
func (p *ClusterProvisioner) subnetworkNetwork(ctx context.Context, spec core.ClusterSpec, subnet string) (string, error) {
	name := subnet
	if i := strings.LastIndex(subnet, "/"); i >= 0 {
		name = subnet[i+1:]
	}

	sn, err := p.c.subnetworks.GetSubnetwork(ctx, p.c.project, spec.Region, name)
	if err != nil {
		return "", fmt.Errorf("resolving network for subnetwork %s: %w", subnet, err)
	}

	netName := sn.Network
	if i := strings.LastIndex(netName, "/"); i >= 0 {
		netName = netName[i+1:]
	}
	return fmt.Sprintf("projects/%s/global/networks/%s", p.c.project, netName), nil
}

// networkConfig keeps node IPs private unless spec.PublicNodes opts out, which
// is what lets network.go skip the Cloud Router/Cloud NAT it would otherwise
// need to provision. PublicNodes is meant for cost-sensitive dev clusters, not
// production, and is independent of Access, which governs the control plane
// endpoint rather than node reachability.
func networkConfig(spec core.ClusterSpec) *containerpb.NetworkConfig {
	private := !spec.PublicNodes
	return &containerpb.NetworkConfig{DefaultEnablePrivateNodes: &private}
}

// controlPlaneEndpointsConfig translates the access mode into GKE's endpoint
// settings. AccessPrivate turns the public endpoint off; AccessPublic keeps
// both, restricted to AuthorizedCIDRs when any are given.
//
// IP access is enabled explicitly because kubespin connects by IP, and GKE 1.38
// and later otherwise default to a DNS-only endpoint.
func controlPlaneEndpointsConfig(spec core.ClusterSpec) *containerpb.ControlPlaneEndpointsConfig {
	enabled, public := true, spec.Access == core.AccessPublic
	ip := &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{
		Enabled:              &enabled,
		EnablePublicEndpoint: &public,
	}
	// A private endpoint needs authorized networks on, even with an empty list
	// (which just means "no networks besides the VPC itself may reach it").
	if !public || len(spec.AuthorizedCIDRs) > 0 {
		ip.AuthorizedNetworksConfig = authorizedNetworks(spec.AuthorizedCIDRs)
	}
	return &containerpb.ControlPlaneEndpointsConfig{IpEndpointsConfig: ip}
}

func authorizedNetworks(cidrs []string) *containerpb.MasterAuthorizedNetworksConfig {
	cidrs = canonicalCIDRs(cidrs)
	blocks := make([]*containerpb.MasterAuthorizedNetworksConfig_CidrBlock, 0, len(cidrs))
	for _, cidr := range cidrs {
		blocks = append(blocks, &containerpb.MasterAuthorizedNetworksConfig_CidrBlock{CidrBlock: cidr})
	}
	return &containerpb.MasterAuthorizedNetworksConfig{Enabled: true, CidrBlocks: blocks}
}

// canonicalCIDRs masks, sorts and dedupes CIDRs, so two spellings of the same
// allowlist compare equal.
func canonicalCIDRs(cidrs []string) []string {
	out := make([]string, 0, len(cidrs))
	for _, cidr := range cidrs {
		if prefix, err := netip.ParsePrefix(cidr); err == nil {
			cidr = prefix.Masked().String()
		}
		out = append(out, cidr)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// locate resolves n to wherever the cluster actually lives, discovering it
// via a project-wide search when the path spec.Zone/spec.Region implies 404s.
//
// spec.Zone is what tells clusterPath() whether to address a zonal or
// regional cluster (see names.controlPlaneLocation), and it is only ever set
// from the --zone/--spot flags. apply's own repeat runs are expected to keep
// passing the same ones (or a --spec file that records it), but `delete`
// explicitly does not require them — its flag help even calls them "unused,
// kept for spec compatibility". Without this, a zonal cluster's Describe/
// Delete would address the wrong (regional) path, get NotFound, and treat
// that as "already gone" — decommissioning the registry record and archiving
// the repo while the real cluster keeps running and billing, exactly what
// happened before this existed.
//
// A non-empty spec.Zone is not trusted either: `delete --spot` derives one
// (see the CLI's --spot handling), and an operator can pass a wrong --zone.
// Reading that path's 404 as "already gone" would delete the network and
// repository out from under a live regional cluster.
func (p *ClusterProvisioner) locate(ctx context.Context, n names) (names, error) {
	if _, err := p.c.cluster.GetCluster(ctx, &containerpb.GetClusterRequest{Name: n.clusterPath()}); err == nil {
		return n, nil
	} else if status.Code(err) != codes.NotFound {
		return names{}, fmt.Errorf("describing GKE cluster %s: %w", n.spec.ID, err)
	}

	resp, err := p.c.cluster.ListClusters(ctx, &containerpb.ListClustersRequest{
		Parent: fmt.Sprintf("projects/%s/locations/-", n.project),
	})
	if err != nil {
		return names{}, fmt.Errorf("listing GKE clusters to locate %s: %w", n.spec.ID, err)
	}
	inRegion := func(loc string) bool {
		return loc == n.spec.Region || strings.HasPrefix(loc, n.spec.Region+"-")
	}
	var unlabelled string
	for _, c := range resp.GetClusters() {
		if c.GetName() != n.cluster() {
			continue
		}
		// A name is unique only within a location, so elsewhere in the project
		// it may belong to someone else. The label is what makes it this one.
		if c.GetResourceLabels()["kubespin-cluster"] == n.spec.ID.String() {
			// Whatever GKE reports here — a zone or a region string — is
			// exactly what controlPlaneLocation() needs to address it; this
			// copy is local to the call, never written back to the caller's
			// spec.
			found := n
			found.located = c.GetLocation()
			return found, nil
		}
		// In the cluster's own region it is more likely ours with the label
		// stripped, and calling that absent would abandon a running cluster.
		if inRegion(c.GetLocation()) {
			unlabelled = c.GetLocation()
		}
	}
	if unlabelled != "" {
		return names{}, fmt.Errorf("a GKE cluster named %s exists in %s without the label kubespin-cluster=%s; "+
			"add the label if it is this cluster, or use another --cluster-id", n.cluster(), unlabelled, n.spec.ID)
	}
	// An unreachable location is left out of the listing, not reported as an
	// error, so a cluster there must not be read as already gone.
	for _, loc := range resp.GetMissingZones() {
		if inRegion(loc) {
			return names{}, fmt.Errorf("locating GKE cluster %s: GKE could not list clusters in %s", n.spec.ID, loc)
		}
	}
	// Genuinely absent (or already deleted): fall through to the
	// region-derived path so callers see the ordinary NotFound behavior.
	return n, nil
}

// Describe reports the cluster's current state.
func (p *ClusterProvisioner) Describe(ctx context.Context, spec core.ClusterSpec) (provisioner.ClusterState, error) {
	n, err := p.locate(ctx, p.names(spec))
	if err != nil {
		return provisioner.ClusterState{}, err
	}
	state, _, err := p.describe(ctx, n)
	return state, err
}

// describe also returns the cluster itself, for reconcileAccess to read the
// live allowlist from. n must already be located.
func (p *ClusterProvisioner) describe(
	ctx context.Context, n names,
) (provisioner.ClusterState, *containerpb.Cluster, error) {
	cluster, err := p.c.cluster.GetCluster(ctx, &containerpb.GetClusterRequest{Name: n.clusterPath()})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// Absent is a normal answer while polling, not an error.
			return provisioner.ClusterState{Status: provisioner.StatusAbsent}, nil, nil
		}
		return provisioner.ClusterState{}, nil, fmt.Errorf("describing GKE cluster %s: %w", n.spec.ID, err)
	}

	state := provisioner.ClusterState{
		Status:    normaliseStatus(cluster.GetStatus()),
		Endpoint:  cluster.GetEndpoint(),
		Version:   cluster.GetCurrentMasterVersion(),
		Access:    accessFrom(cluster),
		NetworkID: cluster.GetNetwork(),
		Autopilot: cluster.GetAutopilot().GetEnabled(),
	}
	if wi := cluster.GetWorkloadIdentityConfig(); wi != nil {
		// GKE's federated OIDC issuer for a workload pool is a fixed, well
		// known URL rather than something CreateCluster returns.
		state.OIDCIssuer = "https://container.googleapis.com/v1/" + n.clusterPath()
	}
	if ca := cluster.GetMasterAuth().GetClusterCaCertificate(); ca != "" {
		if decoded, err := base64.StdEncoding.DecodeString(ca); err == nil {
			state.CertificateAuthorityData = decoded
		}
	}

	if state.Status == provisioner.StatusActive && !state.Autopilot {
		pools, err := p.describeNodePools(ctx, n)
		if err != nil {
			return state, cluster, err
		}
		state.NodePools = pools
	}

	return state, cluster, nil
}

func normaliseStatus(status containerpb.Cluster_Status) provisioner.Status {
	switch status {
	case containerpb.Cluster_RUNNING:
		return provisioner.StatusActive
	case containerpb.Cluster_PROVISIONING:
		return provisioner.StatusCreating
	case containerpb.Cluster_RECONCILING:
		return provisioner.StatusUpdating
	case containerpb.Cluster_STOPPING:
		return provisioner.StatusDeleting
	case containerpb.Cluster_ERROR, containerpb.Cluster_DEGRADED:
		return provisioner.StatusFailed
	default:
		return provisioner.StatusFailed
	}
}

// accessFrom and liveAuthorizedNetworks fall back to the deprecated fields for
// a response that carries only those.
func accessFrom(cluster *containerpb.Cluster) core.Access {
	private := cluster.GetPrivateClusterConfig().GetEnablePrivateEndpoint() //nolint:staticcheck // see above
	if ip := cluster.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig(); ip != nil && ip.EnablePublicEndpoint != nil {
		private = !ip.GetEnablePublicEndpoint()
	}
	if private {
		return core.AccessPrivate
	}
	return core.AccessPublic
}

func liveAuthorizedNetworks(cluster *containerpb.Cluster) *containerpb.MasterAuthorizedNetworksConfig {
	if cfg := cluster.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig().GetAuthorizedNetworksConfig(); cfg != nil {
		return cfg
	}
	return cluster.GetMasterAuthorizedNetworksConfig() //nolint:staticcheck // see above
}

func (p *ClusterProvisioner) describeNodePools(ctx context.Context, n names) ([]core.NodePool, error) {
	listed, err := p.c.cluster.ListNodePools(ctx, &containerpb.ListNodePoolsRequest{Parent: n.clusterPath()})
	if err != nil {
		return nil, fmt.Errorf("listing node pools for %s: %w", n.spec.ID, err)
	}

	pools := make([]core.NodePool, 0, len(listed.GetNodePools()))
	for _, np := range listed.GetNodePools() {
		pool := core.NodePool{Name: np.GetName()}
		if cfg := np.GetConfig(); cfg != nil {
			pool.InstanceType = cfg.GetMachineType()
			pool.Labels = cfg.GetLabels()
			pool.DiskSizeGB = cfg.GetDiskSizeGb()
		}
		// DesiredSize stays unset: GKE's InitialNodeCount is fixed at
		// creation and never tracks the live count, which the autoscaler owns.
		if as := np.GetAutoscaling(); as != nil && as.GetEnabled() {
			pool.MinSize = as.GetMinNodeCount()
			pool.MaxSize = as.GetMaxNodeCount()
		}
		pools = append(pools, pool)
	}

	slices.SortFunc(pools, func(a, b core.NodePool) int { return strings.Compare(a.Name, b.Name) })
	return pools, nil
}

// Reconcile brings an existing cluster in line with the spec.
//
// It reports whether it changed anything as data. `apply` proves it made no
// cloud calls when nothing differs, and that cannot be inferred by diffing
// state before and after.
func (p *ClusterProvisioner) Reconcile(ctx context.Context, spec core.ClusterSpec) (provisioner.Change, error) {
	var change provisioner.Change

	// Every call below must address the cluster where it actually lives, not
	// where spec.Zone/spec.Region imply.
	n, err := p.locate(ctx, p.names(spec))
	if err != nil {
		return change, err
	}
	state, cluster, err := p.describe(ctx, n)
	if err != nil {
		return change, err
	}
	if state.Status == provisioner.StatusAbsent {
		return change, fmt.Errorf("%w: %s", provisioner.ErrNotFound, spec.ID)
	}

	accessChange, err := p.reconcileAccess(ctx, n, state, liveAuthorizedNetworks(cluster))
	if err != nil {
		return change, err
	}
	change.Merge(accessChange)

	if !state.Autopilot {
		if err := p.ensureNodePools(ctx, n, &change); err != nil {
			return change, err
		}
	}
	return change, nil
}

// reconcileAccess converges the endpoint's access mode and, on a public one,
// its allowlist. A spec that lists no CIDRs leaves the live allowlist alone:
// dropping it would open the endpoint to the internet.
//
// Both go in DesiredControlPlaneEndpointsConfig because GKE accepts only one
// ClusterUpdate field per request. Fields left unset there are not changed.
func (p *ClusterProvisioner) reconcileAccess(
	ctx context.Context, n names, state provisioner.ClusterState, live *containerpb.MasterAuthorizedNetworksConfig,
) (provisioner.Change, error) {
	spec := n.spec
	public := spec.Access == core.AccessPublic
	update := &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{}
	var details []string

	if state.Access != spec.Access {
		details = append(details, fmt.Sprintf("access %s -> %s", state.Access, spec.Access))
		update.EnablePublicEndpoint = &public
		if !public {
			update.AuthorizedNetworksConfig = authorizedNetworks(nil)
		}
	}
	if public && len(spec.AuthorizedCIDRs) > 0 {
		var current []string
		for _, block := range live.GetCidrBlocks() {
			current = append(current, block.GetCidrBlock())
		}
		want := canonicalCIDRs(spec.AuthorizedCIDRs)
		if !live.GetEnabled() || !slices.Equal(canonicalCIDRs(current), want) {
			details = append(details, "authorized CIDRs -> "+strings.Join(want, ", "))
			update.AuthorizedNetworksConfig = authorizedNetworks(want)
		}
	}
	if len(details) == 0 {
		return provisioner.Change{}, nil
	}

	// The allowlist is replaced whole, so carry over the settings kubespin does
	// not manage.
	if cfg := update.AuthorizedNetworksConfig; cfg != nil && live != nil {
		cfg.GcpPublicCidrsAccessEnabled = live.GcpPublicCidrsAccessEnabled
		cfg.PrivateEndpointEnforcementEnabled = live.PrivateEndpointEnforcementEnabled
	}

	op, err := p.c.cluster.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{
		Name: n.clusterPath(),
		Update: &containerpb.ClusterUpdate{
			DesiredControlPlaneEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig{IpEndpointsConfig: update},
		},
	})
	if err == nil {
		err = p.waitOperation(ctx, n, op)
	}
	if err != nil {
		return provisioner.Change{}, fmt.Errorf("updating control plane access for %s: %w", spec.ID, err)
	}
	p.c.logger.Info("Updated Control Plane Access", "changes", details)

	return provisioner.Change{Changed: true, Details: details}, nil
}

// waitOperation blocks until a GKE operation is done and surfaces its error.
// GKE rejects a change while another operation on the cluster is in flight, so
// each step of a reconcile has to finish before the next one starts.
func (p *ClusterProvisioner) waitOperation(ctx context.Context, n names, op *containerpb.Operation) error {
	name := op.GetName()
	for op.GetStatus() != containerpb.Operation_DONE {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for operation %s: %w", name, ctx.Err())
		case <-time.After(p.pollInterval):
		}
		var err error
		op, err = p.c.cluster.GetOperation(ctx, &containerpb.GetOperationRequest{
			Name: n.parent() + "/operations/" + name,
		})
		if err != nil {
			return fmt.Errorf("polling operation %s: %w", name, err)
		}
	}
	if e := op.GetError(); e != nil {
		return fmt.Errorf("operation %s failed: %s", name, e.GetMessage())
	}
	return nil
}

// ensureNodePools creates missing node pools and converges drifted autoscaler
// bounds. It never deletes: removing a node pool evicts running workloads,
// which is a decision that belongs to a human rather than to a reconcile loop.
//
// Only min/max are compared. The live node count moves whenever GKE's
// autoscaler acts, and resetting it to spec's DesiredSize on every apply would
// fight the autoscaler and report a change on every run.
func (p *ClusterProvisioner) ensureNodePools(
	ctx context.Context, n names, change *provisioner.Change,
) error {
	spec := n.spec
	existing, err := p.describeNodePools(ctx, n)
	if err != nil {
		return err
	}

	for _, want := range spec.NodePools {
		current, found := findPool(existing, want.Name)
		if !found {
			if err := p.createNodePool(ctx, n, want); err != nil {
				return err
			}
			p.c.logger.Info("Created Node Pool", "pool", want.Name)
			record(change, fmt.Sprintf("create node pool %s", want.Name))
			continue
		}

		if current.MinSize == want.MinSize && current.MaxSize == want.MaxSize {
			continue
		}

		op, err := p.c.cluster.SetNodePoolAutoscaling(ctx, &containerpb.SetNodePoolAutoscalingRequest{
			Name:        n.nodePoolPath(want.Name),
			Autoscaling: nodePoolAutoscaling(want),
		})
		if err == nil {
			err = p.waitOperation(ctx, n, op)
		}
		if err != nil {
			return fmt.Errorf("resizing node pool %s: %w", want.Name, err)
		}
		p.c.logger.Info("Resized Node Pool", "pool", want.Name,
			"min", want.MinSize, "max", want.MaxSize)
		record(change, fmt.Sprintf("resize node pool %s to %d-%d",
			want.Name, want.MinSize, want.MaxSize))
	}

	return nil
}

func (p *ClusterProvisioner) createNodePool(ctx context.Context, n names, pool core.NodePool) error {
	// n, not the caller's spec: when locate found a zonal cluster, the pool
	// has to live in that cluster's zone.
	zone, err := p.nodeZone(ctx, n)
	if err != nil {
		return err
	}

	op, err := p.c.cluster.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{
		Parent: n.clusterPath(),
		NodePool: &containerpb.NodePool{
			Name:             pool.Name,
			InitialNodeCount: pool.DesiredSize,
			Locations:        []string{zone},
			Config:           nodeConfig(pool),
			Autoscaling:      nodePoolAutoscaling(pool),
		},
	})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return nil
		}
		return fmt.Errorf("creating node pool %s: %w", pool.Name, err)
	}
	if err := p.waitOperation(ctx, n, op); err != nil {
		return fmt.Errorf("creating node pool %s: %w", pool.Name, err)
	}
	return nil
}

// Delete tears down the cluster. GKE deletes its node pools along with it, so
// unlike EKS there is no separate node-pool teardown step.
//
// Deletion is asynchronous: this returns once GKE has accepted the request,
// and the caller polls Describe (provisioner.WaitUntilGone) until the cluster
// is really gone. A cluster already tearing down is convergence rather than an
// error — GKE rejects a second DeleteCluster with FailedPrecondition while an
// operation is in flight, and a retried teardown has to resume, not fail.
func (p *ClusterProvisioner) Delete(ctx context.Context, spec core.ClusterSpec) error {
	if done, err := p.alreadyGoing(ctx, spec); err != nil || done {
		return err
	}

	n, err := p.locate(ctx, p.names(spec))
	if err != nil {
		return err
	}
	if _, err := p.c.cluster.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: n.clusterPath()}); err != nil {
		if status.Code(err) == codes.NotFound {
			return nil
		}
		// Lost a race with another teardown between the check above and here.
		if status.Code(err) == codes.FailedPrecondition {
			if done, derr := p.alreadyGoing(ctx, spec); derr == nil && done {
				return nil
			}
		}
		return fmt.Errorf("deleting GKE cluster %s: %w", spec.ID, err)
	}
	p.c.logger.Info("Requested GKE Cluster Deletion")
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

// validateForGKE covers requirements GKE adds beyond the shared spec rules.
func validateForGKE(spec core.ClusterSpec) error {
	if len(spec.Subnets) == 0 {
		return fmt.Errorf("%w: GKE requires a subnetwork", core.ErrInvalidSpec)
	}
	if spec.Zone != "" && !strings.HasPrefix(spec.Zone, spec.Region+"-") {
		return fmt.Errorf("%w: zone %q must be within region %q", core.ErrInvalidSpec, spec.Zone, spec.Region)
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
