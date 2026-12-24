package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/GitOpsHub/kubespin/internal/core"
	gcpprov "github.com/GitOpsHub/kubespin/internal/provisioner/gcp"
)

// gcpDefaultZone resolves the zone --spot makes a GCP cluster zonal in. A
// variable so tests can stand in for the Compute API.
var gcpDefaultZone func(ctx context.Context, project, region string) (string, error) = gcpprov.DefaultZone

// defaultPoolName is the node pool created when a spec is built from flags
// rather than a file.
const defaultPoolName = "default"

// defaultInstanceType is the node pool instance type used when --instance-type
// is left at its registered default, keyed by provider. Instance type naming
// is cloud-specific (AWS "m6i.large" vs Azure "Standard_D4s_v7" vs GCP
// "e2-standard-4"), so a single flag default can only ever be right for one
// cloud; the other two silently get an invalid value passed straight through
// to the cloud API.
var defaultInstanceType = map[core.Provider]string{
	core.ProviderAWS:   "m6i.large",
	core.ProviderGCP:   "e2-standard-4",
	core.ProviderAzure: "Standard_D4s_v7",
}

// spotNodePoolDefault is the node pool shape --spot implies unless the
// operator overrides a piece of it explicitly. The default (size=small)
// addon set (kube-prometheus-stack, ingress-nginx, kyverno, ...) needs more
// headroom than a free-tier micro instance provides — these are the
// smallest instance types that reliably schedule it, not each cloud's
// absolute cheapest SKU, plus a small node count and disk size to match.
// This is what lets --spot alone be enough for a cheap dev cluster instead
// of also requiring --instance-type/--min-size/--max-size/--desired-size/
// --disk-size to avoid launching at m6i.large-equivalent size and cost.
//
// AWS gets core.InstanceTypeAuto rather than a fixed type: the provisioner
// prices every 2 vCPU / 4 GiB+ spot type live at node-group creation and
// hands EKS the cheapest few, so the pool always runs on whatever is lowest
// cost in that region right now. GKE and AKS pools take a single machine
// size, so those clouds keep a fixed cheap one.
type spotNodePoolDefault struct {
	instanceType string
	minSize      int32
	maxSize      int32
	desiredSize  int32
	diskSizeGB   int32
}

var spotNodePoolDefaults = map[core.Provider]spotNodePoolDefault{
	core.ProviderAWS:   {instanceType: core.InstanceTypeAuto, minSize: 1, maxSize: 2, desiredSize: 1, diskSizeGB: 20},
	core.ProviderGCP:   {instanceType: "e2-medium", minSize: 1, maxSize: 2, desiredSize: 1, diskSizeGB: 30},
	core.ProviderAzure: {instanceType: "Standard_D4s_v7", minSize: 1, maxSize: 2, desiredSize: 1, diskSizeGB: 30},
}

// loadSpec builds a cluster spec from --spec, or from the individual flags.
//
// The file form is the same cluster.yaml that lives in a cluster's repository,
// so what an operator passes here is what the repository will hold — rather
// than a separate input format that has to be kept in step with it.
func loadSpec(cmd *cobra.Command) (core.ClusterSpec, error) {
	path, err := cmd.Flags().GetString("spec")
	if err != nil {
		return core.ClusterSpec{}, fmt.Errorf("reading --spec: %w", err)
	}

	var spec core.ClusterSpec
	if path != "" {
		if spec, err = readSpecFile(path); err != nil {
			return core.ClusterSpec{}, err
		}
	}

	if err := applySpecFlags(cmd, &spec); err != nil {
		return core.ClusterSpec{}, err
	}

	if err := spec.Validate(); err != nil {
		return core.ClusterSpec{}, fmt.Errorf("invalid cluster spec: %w", err)
	}
	return spec, nil
}

func readSpecFile(path string) (core.ClusterSpec, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-supplied path, by design
	if err != nil {
		return core.ClusterSpec{}, fmt.Errorf("reading spec file %s: %w", path, err)
	}

	var spec core.ClusterSpec
	// Strict: an unknown field is far more likely a typo in a key that silently
	// does nothing than a deliberate extension.
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)

	if err := decoder.Decode(&spec); err != nil {
		return core.ClusterSpec{}, fmt.Errorf("parsing spec file %s: %w", path, err)
	}
	return spec, nil
}

// applySpecFlags overlays explicitly-set flags onto the spec, so a file can be
// used as a base and a single field overridden without editing it.
func applySpecFlags(cmd *cobra.Command, spec *core.ClusterSpec) error {
	flags := cmd.Flags()

	for _, field := range []struct {
		name    string
		current func() string
		apply   func(string)
	}{
		{"cluster-id", func() string { return spec.ID.String() }, func(v string) { spec.ID = core.ClusterID(v) }},
		{"provider", func() string { return spec.Provider.String() }, func(v string) { spec.Provider = core.Provider(v) }},
		{"region", func() string { return spec.Region }, func(v string) { spec.Region = v }},
		{"access", func() string { return spec.Access.String() }, func(v string) { spec.Access = core.Access(v) }},
		{"kubernetes-version", func() string { return spec.KubernetesVersion }, func(v string) { spec.KubernetesVersion = v }},
		{"vpc-cidr", func() string { return spec.VPCCIDR }, func(v string) { spec.VPCCIDR = v }},
		{"vnet-cidr", func() string { return spec.VNetCIDR }, func(v string) { spec.VNetCIDR = v }},
		{"subnet-cidr", func() string { return spec.SubnetCIDR }, func(v string) { spec.SubnetCIDR = v }},
		{"zone", func() string { return spec.Zone }, func(v string) { spec.Zone = v }},
	} {
		// An explicitly-set flag always wins. A flag left at its default only
		// applies when the file did not set the field, so passing a spec file
		// does not have every value quietly replaced by flag defaults.
		if !flags.Changed(field.name) && field.current() != "" {
			continue
		}

		value, err := flags.GetString(field.name)
		if err != nil {
			return fmt.Errorf("reading --%s: %w", field.name, err)
		}
		if value != "" {
			field.apply(value)
		}
	}

	if flags.Changed("size") || spec.Size == "" {
		size, err := flags.GetString("size")
		if err != nil {
			return fmt.Errorf("reading --size: %w", err)
		}
		if size != "" {
			if !core.ClusterSize(size).Valid() {
				return fmt.Errorf("%w: size %q must be one of small, medium, large", core.ErrInvalidSpec, size)
			}
			spec.Size = core.ClusterSize(size)
		}
	}

	if flags.Changed("subnets") || len(spec.Subnets) == 0 {
		subnets, err := flags.GetStringSlice("subnets")
		if err != nil {
			return fmt.Errorf("reading --subnets: %w", err)
		}
		if len(subnets) > 0 {
			spec.Subnets = subnets
		}
	}

	if flags.Changed("authorized-cidrs") || len(spec.AuthorizedCIDRs) == 0 {
		cidrs, err := flags.GetStringSlice("authorized-cidrs")
		if err != nil {
			return fmt.Errorf("reading --authorized-cidrs: %w", err)
		}
		if len(cidrs) > 0 {
			spec.AuthorizedCIDRs = cidrs
		}
	}

	if flags.Changed("gcp-public-nodes") {
		publicNodes, err := flags.GetBool("gcp-public-nodes")
		if err != nil {
			return fmt.Errorf("reading --gcp-public-nodes: %w", err)
		}
		spec.PublicNodes = publicNodes
	}

	if flags.Changed("autopilot") {
		autopilot, err := flags.GetBool("autopilot")
		if err != nil {
			return fmt.Errorf("reading --autopilot: %w", err)
		}
		spec.Autopilot = autopilot
	}
	if err := rejectAutopilotNodePoolFlags(cmd, spec); err != nil {
		return err
	}

	spot, err := flags.GetBool("spot")
	if err != nil {
		return fmt.Errorf("reading --spot: %w", err)
	}
	if spec.Autopilot && flags.Changed("spot") {
		spec.AutopilotSpot = spot
	}
	// --spot alone is meant to be enough for a cheap GCP dev cluster: unless
	// --zone/--gcp-public-nodes were passed explicitly, it also switches the
	// cluster to zonal (free-tier eligible) and gives nodes public IPs
	// (skipping Cloud NAT), rather than requiring three separate flags to get
	// the low-cost configuration.
	if spot && spec.Provider == core.ProviderGCP {
		if !flags.Changed("zone") && spec.Zone == "" {
			// The region's first available zone, not an assumed "<region>-a":
			// us-east1 and europe-west1, for two, have no "-a" zone.
			project, err := flags.GetString("gcp-project")
			if err != nil {
				return fmt.Errorf("reading --gcp-project: %w", err)
			}
			if project == "" {
				return fmt.Errorf("%w: --gcp-project is required for provider gcp", core.ErrInvalidSpec)
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			zone, err := gcpDefaultZone(ctx, project, spec.Region)
			if err != nil {
				return fmt.Errorf("resolving a zone for --spot in %s: %w", spec.Region, err)
			}
			spec.Zone = zone
		}
		if !flags.Changed("gcp-public-nodes") {
			spec.PublicNodes = true
		}
	}

	return applyNodePoolFlags(cmd, spec)
}

// autopilotConflictingFlags lists the node-pool-shaping flags --autopilot
// makes meaningless: GKE Autopilot / EKS Auto Mode manage compute
// themselves, so an operator who passes one of these explicitly almost
// certainly does not realize it will be silently discarded — erroring is
// safer than guessing whether "left at default" or "explicitly asked for"
// applies, since these flags all have non-zero registered defaults.
var autopilotConflictingFlags = []string{
	"instance-type", "min-size", "max-size", "desired-size", "disk-size",
}

// rejectAutopilotNodePoolFlags errors when an operator combines --autopilot
// with a flag that only makes sense for standard node-pool provisioning.
func rejectAutopilotNodePoolFlags(cmd *cobra.Command, spec *core.ClusterSpec) error {
	if !spec.Autopilot {
		return nil
	}
	flags := cmd.Flags()
	var conflicts []string
	for _, name := range autopilotConflictingFlags {
		if flags.Changed(name) {
			conflicts = append(conflicts, "--"+name)
		}
	}
	// EKS Auto Mode takes spot for the whole cluster; GKE Autopilot only per pod.
	if spec.Provider != core.ProviderAWS && flags.Changed("spot") {
		conflicts = append(conflicts, "--spot")
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("%w: --autopilot manages compute itself; remove %s",
			core.ErrInvalidSpec, strings.Join(conflicts, ", "))
	}
	return nil
}

// applyNodePoolFlags builds a single default node pool when the spec has none.
// Richer topologies belong in a spec file: expressing several pools through
// flags is more error-prone than editing the file the repository will hold.
func applyNodePoolFlags(cmd *cobra.Command, spec *core.ClusterSpec) error {
	if spec.Autopilot {
		return nil
	}
	if len(spec.NodePools) > 0 {
		return nil
	}
	flags := cmd.Flags()

	spot, err := flags.GetBool("spot")
	if err != nil {
		return fmt.Errorf("reading --spot: %w", err)
	}
	spotDefault, hasSpotDefault := spotNodePoolDefaults[spec.Provider]
	useSpotDefault := spot && hasSpotDefault

	instanceType, err := flags.GetString("instance-type")
	if err != nil {
		return fmt.Errorf("reading --instance-type: %w", err)
	}
	if !flags.Changed("instance-type") {
		switch {
		case useSpotDefault:
			instanceType = spotDefault.instanceType
		default:
			if def, ok := defaultInstanceType[spec.Provider]; ok {
				instanceType = def
			}
		}
	}
	minSize, err := flags.GetInt32("min-size")
	if err != nil {
		return fmt.Errorf("reading --min-size: %w", err)
	}
	maxSize, err := flags.GetInt32("max-size")
	if err != nil {
		return fmt.Errorf("reading --max-size: %w", err)
	}
	desired, err := flags.GetInt32("desired-size")
	if err != nil {
		return fmt.Errorf("reading --desired-size: %w", err)
	}
	diskSize, err := flags.GetInt32("disk-size")
	if err != nil {
		return fmt.Errorf("reading --disk-size: %w", err)
	}
	if useSpotDefault {
		if !flags.Changed("min-size") {
			minSize = spotDefault.minSize
		}
		if !flags.Changed("max-size") {
			maxSize = spotDefault.maxSize
		}
		if !flags.Changed("desired-size") {
			desired = spotDefault.desiredSize
		}
		if !flags.Changed("disk-size") {
			diskSize = spotDefault.diskSizeGB
		}
	}
	capacityType := core.CapacityTypeOnDemand
	if spot {
		capacityType = core.CapacityTypeSpot
	}

	spec.NodePools = []core.NodePool{{
		Name:         defaultPoolName,
		InstanceType: instanceType,
		MinSize:      minSize,
		MaxSize:      maxSize,
		DesiredSize:  desired,
		DiskSizeGB:   diskSize,
		CapacityType: capacityType,
	}}
	return nil
}
