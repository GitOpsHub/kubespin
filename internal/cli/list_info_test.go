package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/registry"
)

func withFakeRegistry(t *testing.T, reg registry.Registry) {
	t.Helper()
	t.Setenv("KUBESPIN_REGISTRY_DSN", "postgres://fake:fake@localhost:5432/fake")
	prev := openRegistry
	openRegistry = func(_ context.Context, _ string, _ ...registry.Option) (registry.Registry, error) {
		return reg, nil
	}
	t.Cleanup(func() { openRegistry = prev })
}

func seedMemoryRegistry(t *testing.T) *registry.Memory {
	t.Helper()
	mem := registry.NewMemory()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	for _, spec := range []core.ClusterSpec{
		{ID: "demo-aws", Provider: core.ProviderAWS, Region: "us-east-1", Access: core.AccessPrivate, Size: core.SizeSmall},
		{ID: "demo-gcp", Provider: core.ProviderGCP, Region: "us-central1", Access: core.AccessPublic, Size: core.SizeMedium},
	} {
		rec, err := mem.Create(context.Background(), registry.NewRecord(spec, now))
		if err != nil {
			t.Fatalf("Create(%s): %v", spec.ID, err)
		}
		if spec.ID == "demo-aws" {
			for _, next := range []core.Phase{
				core.PhaseClusterCreated, core.PhaseRepoPushed, core.PhaseArgoCDInstalled, core.PhaseReady,
			} {
				rec, err = mem.UpdatePhase(context.Background(), rec, next)
				if err != nil {
					t.Fatalf("UpdatePhase(%s -> %s): %v", spec.ID, next, err)
				}
			}
			if err := mem.RecordArgoCDAccess(context.Background(), spec.ID, registry.ArgoCDAccess{
				Provider:    core.ProviderAWS,
				Region:      "us-east-1",
				KubeContext: "demo-aws",
				Endpoint:    "argocd.example.com",
				Username:    "admin",
				Password:    "super-secret-password",
			}); err != nil {
				t.Fatalf("RecordArgoCDAccess: %v", err)
			}
		}
	}
	return mem
}

func TestListCommand_TableAndFilters(t *testing.T) {
	mem := seedMemoryRegistry(t)
	withFakeRegistry(t, mem)

	out, err := execute(t, "list")
	if err != nil {
		t.Fatalf("list returned %v", err)
	}
	for _, want := range []string{"CLUSTER ID", "demo-aws", "demo-gcp", "ready", "pending"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}

	out, err = execute(t, "list", "--provider", "aws", "--phase", "ready", "--output", "json")
	if err != nil {
		t.Fatalf("list --provider aws --phase ready --output json returned %v", err)
	}
	var recs []registry.Record
	if err := json.Unmarshal([]byte(out), &recs); err != nil {
		t.Fatalf("unmarshaling json output: %v\n%s", err, out)
	}
	if len(recs) != 1 || recs[0].ClusterID != "demo-aws" {
		t.Errorf("got %+v, want single demo-aws record", recs)
	}
}

func TestListCommand_Empty(t *testing.T) {
	withFakeRegistry(t, registry.NewMemory())

	out, err := execute(t, "list")
	if err != nil {
		t.Fatalf("list returned %v", err)
	}
	if !strings.Contains(out, "No clusters registered.") {
		t.Errorf("got %q, want empty notice", out)
	}
}

func TestInfoCommand_MasksPasswordByDefault(t *testing.T) {
	mem := seedMemoryRegistry(t)
	withFakeRegistry(t, mem)

	out, err := execute(t, "info", "--cluster-id", "demo-aws")
	if err != nil {
		t.Fatalf("info returned %v", err)
	}
	if strings.Contains(out, "super-secret-password") {
		t.Errorf("password leaked without --show-password:\n%s", out)
	}
	if !strings.Contains(out, "********") || !strings.Contains(out, "argocd.example.com") {
		t.Errorf("expected masked password and endpoint in output:\n%s", out)
	}

	out, err = execute(t, "info", "--cluster-id", "demo-aws", "--show-password")
	if err != nil {
		t.Fatalf("info --show-password returned %v", err)
	}
	if !strings.Contains(out, "super-secret-password") {
		t.Errorf("expected plain password with --show-password:\n%s", out)
	}
}
