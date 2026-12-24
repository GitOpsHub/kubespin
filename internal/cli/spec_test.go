package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/GitOpsHub/kubespin/internal/core"
)

// TestMain stands in for the Compute API behind --spot's GCP zone lookup, so
// no test in this package reaches Google.
func TestMain(m *testing.M) {
	gcpDefaultZone = fakeGCPDefaultZone
	os.Exit(m.Run())
}

// fakeGCPDefaultZone answers like real GCP for the regions tests use:
// us-central1's first zone is -a, us-east1 has no -a zone at all.
func fakeGCPDefaultZone(_ context.Context, project, region string) (string, error) {
	if project == "" {
		return "", errors.New("no project")
	}
	switch region {
	case "us-central1":
		return "us-central1-a", nil
	case "us-east1":
		return "us-east1-b", nil
	}
	return "", fmt.Errorf("unknown region %s", region)
}

// applyCmd returns the apply command with args parsed, ready for loadSpec.
func applyCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()

	cmd := newApplyCommand()
	if err := cmd.Flags().Parse(args); err != nil {
		t.Fatalf("parsing %v: %v", args, err)
	}
	return cmd
}

// deleteCmd returns the delete command with args parsed, ready for loadSpec.
func deleteCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()

	cmd := newDeleteCommand()
	if err := cmd.Flags().Parse(args); err != nil {
		t.Fatalf("parsing %v: %v", args, err)
	}
	return cmd
}

func writeSpec(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing spec: %v", err)
	}
	return path
}

const validSpecYAML = `
id: team-payments-prod
provider: aws
region: us-east-1
access: private
kubernetesVersion: "1.34"
subnets:
  - subnet-aaa
  - subnet-bbb
size: small
nodePools:
  - name: default
    instanceType: m6i.large
    minSize: 1
    maxSize: 5
    desiredSize: 3
  - name: spot
    instanceType: m6i.xlarge
    minSize: 0
    maxSize: 10
    desiredSize: 2
`

func TestLoadSpec_FromFile(t *testing.T) {
	spec, err := loadSpec(applyCmd(t, "--spec", writeSpec(t, validSpecYAML)))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}

	if spec.ID != "team-payments-prod" || spec.Provider != core.ProviderAWS {
		t.Errorf("spec = %+v, want the file's values", spec)
	}
	if len(spec.NodePools) != 2 {
		t.Errorf("NodePools = %d, want both from the file", len(spec.NodePools))
	}
	if len(spec.Subnets) != 2 {
		t.Errorf("Subnets = %v, want both from the file", spec.Subnets)
	}
	if spec.Size != core.SizeSmall {
		t.Errorf("Size = %+v, want small", spec.Size)
	}
}

func TestLoadSpec_FromFlags(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "aws",
		"--region", "eu-west-1",
		"--subnets", "subnet-aaa,subnet-bbb",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}

	if spec.ID != "team-alpha" || spec.Region != "eu-west-1" {
		t.Errorf("spec = %+v, want the flag values", spec)
	}
	// Private is the default: a cluster should not become publicly reachable
	// because someone forgot a flag.
	if spec.Access != core.AccessPrivate {
		t.Errorf("Access = %s, want private by default", spec.Access)
	}
	if len(spec.NodePools) != 1 || spec.NodePools[0].Name != defaultPoolName {
		t.Errorf("NodePools = %+v, want one default pool", spec.NodePools)
	}
}

func TestLoadSpec_Spot_PicksCheapDefaultsPerProvider(t *testing.T) {
	for _, tc := range []struct {
		provider     string
		region       string
		instanceType string
		disk         int32
	}{
		{"aws", "us-east-1", core.InstanceTypeAuto, 20},
		{"gcp", "us-central1", "e2-medium", 30},
		{"azure", "eastus", "Standard_D4s_v7", 30},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			args := []string{
				"--cluster-id", "team-alpha",
				"--provider", tc.provider,
				"--region", tc.region,
				"--spot",
			}
			if tc.provider == "gcp" {
				args = append(args, "--subnets", "projects/p/regions/us-central1/subnetworks/default", "--gcp-project", "p")
			}
			spec, err := loadSpec(applyCmd(t, args...))
			if err != nil {
				t.Fatalf("loadSpec: %v", err)
			}

			pool := spec.NodePools[0]
			if pool.InstanceType != tc.instanceType {
				t.Errorf("InstanceType = %q, want %q", pool.InstanceType, tc.instanceType)
			}
			if pool.MinSize != 1 || pool.MaxSize != 2 || pool.DesiredSize != 1 {
				t.Errorf("sizing = %d/%d/%d, want 1/2/1", pool.MinSize, pool.MaxSize, pool.DesiredSize)
			}
			if pool.DiskSizeGB != tc.disk {
				t.Errorf("DiskSizeGB = %d, want %d", pool.DiskSizeGB, tc.disk)
			}
		})
	}
}

func TestLoadSpec_Spot_ExplicitFlagsOverrideTheCheapDefault(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "aws",
		"--region", "us-east-1",
		"--spot",
		"--instance-type", "t3.large",
		"--max-size", "4",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}

	pool := spec.NodePools[0]
	if pool.InstanceType != "t3.large" {
		t.Errorf("InstanceType = %q, want the explicitly-passed t3.large", pool.InstanceType)
	}
	if pool.MaxSize != 4 {
		t.Errorf("MaxSize = %d, want the explicitly-passed 4", pool.MaxSize)
	}
	// min-size and desired-size were not overridden, so the spot default still
	// applies to them.
	if pool.MinSize != 1 || pool.DesiredSize != 1 {
		t.Errorf("min/desired = %d/%d, want the spot default 1/1 for flags not overridden", pool.MinSize, pool.DesiredSize)
	}
}

func TestLoadSpec_Spot_GCPImpliesZonalAndPublicNodes(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--gcp-project", "p",
		"--region", "us-central1",
		"--subnets", "projects/p/regions/us-central1/subnetworks/default",
		"--spot",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}

	if spec.Zone != "us-central1-a" {
		t.Errorf("Zone = %q, want us-central1-a implied by --spot", spec.Zone)
	}
	if !spec.PublicNodes {
		t.Error("PublicNodes = false, want true implied by --spot")
	}
}

func TestLoadSpec_Spot_GCPOverridesRespected(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--gcp-project", "p",
		"--region", "us-central1",
		"--subnets", "projects/p/regions/us-central1/subnetworks/default",
		"--spot",
		"--gcp-public-nodes=false",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}

	if spec.Zone != "us-central1-a" {
		t.Errorf("Zone = %q, want us-central1-a still implied by --spot", spec.Zone)
	}
	if spec.PublicNodes {
		t.Error("PublicNodes = true, want the explicit --gcp-public-nodes=false to be respected")
	}
}

// --spot's zone is the region's first real zone: us-east1 has no "-a".
func TestLoadSpec_Spot_GCPResolvesARealZone(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--gcp-project", "p",
		"--region", "us-east1",
		"--subnets", "projects/p/regions/us-east1/subnetworks/default",
		"--spot",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if spec.Zone != "us-east1-b" {
		t.Errorf("Zone = %q, want us-east1-b, the region's first real zone", spec.Zone)
	}
}

func TestLoadSpec_Spot_GCPExplicitZoneSkipsLookup(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--region", "us-central1",
		"--zone", "us-central1-c",
		"--subnets", "projects/p/regions/us-central1/subnetworks/default",
		"--spot",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if spec.Zone != "us-central1-c" {
		t.Errorf("Zone = %q, want the explicit us-central1-c", spec.Zone)
	}
}

func TestLoadSpec_Spot_GCPRequiresProjectToResolveZone(t *testing.T) {
	_, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--region", "us-central1",
		"--subnets", "projects/p/regions/us-central1/subnetworks/default",
		"--spot",
	))
	if !errors.Is(err, core.ErrInvalidSpec) {
		t.Fatalf("err = %v, want ErrInvalidSpec for a missing --gcp-project", err)
	}
}

// A file supplies the base; an explicitly-set flag overrides it. A flag left at
// its default must not quietly replace what the file said.
func TestLoadSpec_FlagsOverrideFileOnlyWhenSet(t *testing.T) {
	path := writeSpec(t, validSpecYAML)

	t.Run("explicit flag wins", func(t *testing.T) {
		spec, err := loadSpec(applyCmd(t, "--spec", path, "--region", "eu-west-1"))
		if err != nil {
			t.Fatalf("loadSpec: %v", err)
		}
		if spec.Region != "eu-west-1" {
			t.Errorf("Region = %q, want the flag to override the file", spec.Region)
		}
	})

	t.Run("unset flag leaves the file alone", func(t *testing.T) {
		// --access defaults to private and the file also says private; the
		// meaningful case is a file value the default would clobber.
		spec, err := loadSpec(applyCmd(t, "--spec", path))
		if err != nil {
			t.Fatalf("loadSpec: %v", err)
		}
		if spec.KubernetesVersion != "1.34" {
			t.Errorf("KubernetesVersion = %q, want the file's value", spec.KubernetesVersion)
		}
		if len(spec.NodePools) != 2 {
			t.Errorf("NodePools = %d, want the file's pools rather than a synthesised default",
				len(spec.NodePools))
		}
	})
}

// A mistyped key that silently does nothing is worse than a failure.
func TestLoadSpec_RejectsUnknownFields(t *testing.T) {
	path := writeSpec(t, validSpecYAML+"\nnodepoolz: oops\n")

	_, err := loadSpec(applyCmd(t, "--spec", path))
	if err == nil {
		t.Fatal("expected an error for an unknown field")
	}
	if !strings.Contains(err.Error(), "nodepoolz") {
		t.Errorf("error %q does not name the offending field", err)
	}
}

func TestLoadSpec_Invalid(t *testing.T) {
	tests := map[string]struct {
		args    []string
		wantMsg string
	}{
		"no cluster id": {
			[]string{"--provider", "aws", "--region", "us-east-1", "--subnets", "a,b"},
			"cluster id",
		},
		"bad size": {
			[]string{"--cluster-id", "team-alpha", "--provider", "aws", "--region", "us-east-1", "--subnets", "a,b", "--size", "extra-large"},
			"size",
		},
		"missing file": {
			[]string{"--spec", "/nonexistent/cluster.yaml"},
			"reading spec file",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := loadSpec(applyCmd(t, tc.args...))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error %q does not mention %q", err, tc.wantMsg)
			}
		})
	}
}

// delete's flagset must define every flag loadSpec/applySpecFlags touches —
// this is what a mismatch (a flag apply defines that delete forgot) would
// fail on: GetString/GetInt32 against a flag that doesn't exist returns an
// error, not a zero value.
func TestDelete_LoadSpecFromFile(t *testing.T) {
	spec, err := loadSpec(deleteCmd(t, "--spec", writeSpec(t, validSpecYAML)))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if spec.ID.String() != "team-payments-prod" {
		t.Errorf("ID = %q", spec.ID)
	}
}

func TestDelete_LoadSpecFromFlags(t *testing.T) {
	spec, err := loadSpec(deleteCmd(t,
		"--cluster-id", "team-payments-prod",
		"--provider", "aws",
		"--region", "us-east-1",
		"--subnets", "subnet-aaa,subnet-bbb",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if spec.Provider != core.ProviderAWS {
		t.Errorf("Provider = %q", spec.Provider)
	}
}

// Every provider now creates its own network when --subnets is omitted, so
// none of them should fail validation on a missing subnet.
func TestLoadSpec_AllowsOmittedSubnets(t *testing.T) {
	for _, provider := range []string{"aws", "gcp", "azure"} {
		t.Run(provider, func(t *testing.T) {
			spec, err := loadSpec(applyCmd(t,
				"--cluster-id", "team-alpha",
				"--provider", provider,
				"--region", "eastus2",
			))
			if err != nil {
				t.Fatalf("loadSpec: %v", err)
			}
			if len(spec.Subnets) != 0 {
				t.Errorf("Subnets = %v, want none supplied", spec.Subnets)
			}
		})
	}
}

// --vpc-cidr, --vnet-cidr, and --subnet-cidr override the spec exactly like
// the other CIDR-shaped flags: they take effect and are validated as CIDRs.
func TestLoadSpec_NetworkCIDRFlags(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "aws",
		"--region", "us-east-1",
		"--vpc-cidr", "172.16.0.0/16",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if spec.VPCCIDR != "172.16.0.0/16" {
		t.Errorf("VPCCIDR = %q, want the flag value", spec.VPCCIDR)
	}

	_, err = loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "aws",
		"--region", "us-east-1",
		"--vpc-cidr", "not-a-cidr",
	))
	if !errors.Is(err, core.ErrInvalidSpec) {
		t.Fatalf("error = %v, want one wrapping ErrInvalidSpec for a bad --vpc-cidr", err)
	}

	specGCP, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--region", "us-central1",
		"--subnet-cidr", "10.1.0.0/20",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if specGCP.SubnetCIDR != "10.1.0.0/20" {
		t.Errorf("SubnetCIDR = %q, want the flag value", specGCP.SubnetCIDR)
	}
}

func TestLoadSpec_Autopilot_RejectsConflictingNodePoolFlags(t *testing.T) {
	_, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--region", "us-central1",
		"--subnets", "projects/p/regions/us-central1/subnetworks/default",
		"--autopilot",
		"--instance-type", "c5.xlarge",
	))
	if err == nil {
		t.Fatal("expected an error combining --autopilot with --instance-type")
	}
	if !errors.Is(err, core.ErrInvalidSpec) {
		t.Errorf("error %v does not wrap ErrInvalidSpec", err)
	}
	if !strings.Contains(err.Error(), "--instance-type") {
		t.Errorf("error %q does not name the conflicting flag", err)
	}
}

func TestLoadSpec_Autopilot_NoSyntheticNodePool(t *testing.T) {
	spec, err := loadSpec(applyCmd(t,
		"--cluster-id", "team-alpha",
		"--provider", "gcp",
		"--region", "us-central1",
		"--subnets", "projects/p/regions/us-central1/subnetworks/default",
		"--autopilot",
	))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if len(spec.NodePools) != 0 {
		t.Errorf("NodePools = %v, want none synthesised under --autopilot", spec.NodePools)
	}
	if !spec.Autopilot {
		t.Error("expected spec.Autopilot to be true")
	}
}

func TestApply_ProvidersRequireCloudCredentials(t *testing.T) {
	// GCP and Azure provisioners exist, but building their clients requires
	// operator-supplied cloud scoping (project, subscription) that has no
	// sensible default. Omitting it must fail with a clear statement rather
	// than a generic error.
	for _, provider := range []string{"gcp", "azure"} {
		t.Run(provider, func(t *testing.T) {
			cmd := applyCmd(t)
			spec := core.ClusterSpec{Provider: core.Provider(provider), Region: "r"}

			_, err := buildCloud(t.Context(), cmd, spec)
			if !errors.Is(err, core.ErrInvalidSpec) {
				t.Fatalf("error = %v, want one wrapping ErrInvalidSpec", err)
			}
		})
	}
}

func TestLoadSpec_AutopilotSpot(t *testing.T) {
	aws := []string{"--cluster-id", "team-alpha", "--provider", "aws", "--region", "us-east-1", "--autopilot"}

	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"with --spot", append(slices.Clone(aws), "--spot"), true},
		{"without --spot", aws, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := loadSpec(applyCmd(t, tc.args...))
			if err != nil {
				t.Fatalf("loadSpec: %v", err)
			}
			if spec.AutopilotSpot != tc.want {
				t.Errorf("AutopilotSpot = %v, want %v", spec.AutopilotSpot, tc.want)
			}
			if len(spec.NodePools) != 0 {
				t.Errorf("NodePools = %v, want none under --autopilot", spec.NodePools)
			}
		})
	}

	t.Run("rejected on gcp", func(t *testing.T) {
		_, err := loadSpec(applyCmd(t, "--cluster-id", "team-alpha", "--provider", "gcp",
			"--region", "us-central1", "--autopilot", "--spot"))
		if !errors.Is(err, core.ErrInvalidSpec) || !strings.Contains(err.Error(), "--spot") {
			t.Errorf("error = %v, want ErrInvalidSpec naming --spot", err)
		}
	})
}
