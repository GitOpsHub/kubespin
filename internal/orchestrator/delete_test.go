package orchestrator

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/registry"
	"github.com/GitOpsHub/kubespin/internal/repo"
)

// seedReadyCluster registers and advances spec to PhaseReady, the state a
// cluster is in before anyone would call Delete on it.
func seedReadyCluster(t *testing.T, reg registry.Registry, spec core.ClusterSpec) {
	t.Helper()
	if _, err := newOrchestrator(t, reg, newRecorder().steps()).Apply(t.Context(), spec); err != nil {
		t.Fatalf("seeding a ready cluster: %v", err)
	}
}

func TestDelete_TearsDownAReadyCluster(t *testing.T) {
	reg := registry.NewMemory()
	spec := testSpec()
	seedReadyCluster(t, reg, spec)

	var torndown bool
	o := newOrchestrator(t, reg, newRecorder().steps())

	rec, err := o.Delete(t.Context(), spec, func(context.Context, core.ClusterSpec, registry.Record) error {
		torndown = true
		return nil
	})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if rec.Phase != core.PhaseDecommissioned {
		t.Errorf("Phase = %s, want decommissioned", rec.Phase)
	}
	if !torndown {
		t.Error("teardown was never called")
	}

	if _, err := reg.Get(t.Context(), spec.ID); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("Get after delete: error = %v, want ErrNotFound; the record should be removed", err)
	}
}

func TestDelete_RemovesALegacyDecommissionedRecord(t *testing.T) {
	reg := registry.NewMemory()
	spec := testSpec()

	created, err := reg.Create(t.Context(), registry.NewRecord(spec, time.Now()))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	decommissioning, err := reg.UpdatePhase(t.Context(), created, core.PhaseDecommissioning)
	if err != nil {
		t.Fatalf("UpdatePhase: %v", err)
	}
	if _, err := reg.UpdatePhase(t.Context(), decommissioning, core.PhaseDecommissioned); err != nil {
		t.Fatalf("UpdatePhase: %v", err)
	}

	var torndown bool
	rec, err := newOrchestrator(t, reg, newRecorder().steps()).Delete(t.Context(), spec,
		func(context.Context, core.ClusterSpec, registry.Record) error {
			torndown = true
			return nil
		})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if torndown {
		t.Error("teardown ran again on an already-decommissioned cluster")
	}
	if rec.Phase != core.PhaseDecommissioned {
		t.Errorf("Phase = %s, want decommissioned", rec.Phase)
	}
	if _, err := reg.Get(t.Context(), spec.ID); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("Get after delete: error = %v, want ErrNotFound", err)
	}
}

// A crashed teardown must leave the cluster resumable: retrying Delete has to
// run teardown again rather than believing decommissioning already finished.
func TestDelete_ResumesAfterAFailedTeardown(t *testing.T) {
	reg := registry.NewMemory()
	spec := testSpec()
	seedReadyCluster(t, reg, spec)

	o := newOrchestrator(t, reg, newRecorder().steps())
	sentinel := errors.New("cloud API unavailable")

	if _, err := o.Delete(t.Context(), spec, func(context.Context, core.ClusterSpec, registry.Record) error {
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want it to wrap the teardown failure", err)
	}

	stored, err := reg.Get(t.Context(), spec.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.Phase != core.PhaseDecommissioning {
		t.Errorf("phase after a failed teardown = %s, want decommissioning so a retry resumes it", stored.Phase)
	}

	var retried bool
	rec, err := o.Delete(t.Context(), spec, func(context.Context, core.ClusterSpec, registry.Record) error {
		retried = true
		return nil
	})
	if err != nil {
		t.Fatalf("retried Delete: %v", err)
	}
	if !retried {
		t.Error("retried Delete did not run teardown again")
	}
	if rec.Phase != core.PhaseDecommissioned {
		t.Errorf("Phase = %s, want decommissioned", rec.Phase)
	}
}

func TestDelete_UnknownClusterErrors(t *testing.T) {
	reg := registry.NewMemory()
	o := newOrchestrator(t, reg, newRecorder().steps())

	_, err := o.Delete(t.Context(), testSpec(), func(context.Context, core.ClusterSpec, registry.Record) error {
		return nil
	})
	if !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("error = %v, want one wrapping ErrNotFound", err)
	}
}

// Teardown builds a real TeardownFunc; this proves the ordering and that
// every sub-step gets called with real (fake) provisioners.
func TestTeardown_CallsClusterThenNetworkThenRepo(t *testing.T) {
	f := newFakeCloud()
	repoProv := repo.NewMemory()
	spec := testSpec()

	if err := repoProv.Create(t.Context(), spec); err != nil {
		t.Fatalf("seeding repo: %v", err)
	}

	teardown := Teardown(f.cloud(), repoProv, slog.New(slog.NewTextHandler(io.Discard, nil)), SkipLoadBalancerDrain())
	if err := teardown(t.Context(), spec, registry.Record{}); err != nil {
		t.Fatalf("Teardown: %v", err)
	}

	del := slices.Index(f.calls, "Delete")
	deleteNetwork := slices.Index(f.calls, "DeleteNetwork")
	if del < 0 {
		t.Errorf("calls = %v, want the cluster deleted", f.calls)
	}
	if deleteNetwork < 0 || deleteNetwork < del {
		t.Errorf("calls = %v, want DeleteNetwork after Delete", f.calls)
	}
	if !repoProv.Deleted(spec) {
		t.Error("expected the repository to have been deleted")
	}
}

// A network kubespin failed to tear down must fail the whole teardown,
// leaving the phase at decommissioning for a retry — not archive the repo
// and let the caller mark it decommissioned while a VPC/network still lingers
// unaccounted for.
func TestTeardown_FailsWhenNetworkDeletionFails(t *testing.T) {
	f := newFakeCloud()
	f.deleteNetworkErr = errors.New("dependency violation")
	spec := testSpec()

	repoProv := repo.NewMemory()
	if err := repoProv.Create(t.Context(), spec); err != nil {
		t.Fatalf("seeding repo: %v", err)
	}

	err := Teardown(f.cloud(), repoProv, quietLogger(), SkipLoadBalancerDrain())(t.Context(), spec, registry.Record{})
	if err == nil {
		t.Fatal("Teardown succeeded, want the DeleteNetwork error surfaced")
	}
	if repoProv.Deleted(spec) {
		t.Error("the repository was deleted even though the network was never deleted")
	}
}

// Delete only requests the teardown; the cluster lingers in a deleting state
// for minutes afterwards. Teardown has to see it gone before it returns, or
// the caller records decommissioned while the cloud is still working.
func TestTeardown_WaitsForTheClusterToBeGone(t *testing.T) {
	f := newFakeCloud()
	f.deletingPolls = 3
	spec := testSpec()

	repoProv := repo.NewMemory()
	if err := repoProv.Create(t.Context(), spec); err != nil {
		t.Fatalf("seeding repo: %v", err)
	}

	teardown := Teardown(f.cloud(), repoProv, quietLogger(), SkipLoadBalancerDrain())
	if err := teardown(t.Context(), spec, registry.Record{}); err != nil {
		t.Fatalf("Teardown: %v", err)
	}

	del := slices.Index(f.calls, "Delete")
	polls := 0
	for _, call := range f.calls[del:] {
		if call == "Describe" {
			polls++
		}
	}
	if polls < 4 { // three deleting answers, then absent
		t.Errorf("calls after Delete = %v, want Describe polled until the cluster was absent", f.calls[del:])
	}
}

// A cluster the cloud never finishes deleting must fail the teardown, leaving
// the phase at decommissioning for a retry — not archive the repo and let the
// caller mark it decommissioned.
func TestTeardown_FailsWhenTheClusterNeverGoesAway(t *testing.T) {
	f := newFakeCloud()
	f.deletingPolls = 1_000_000
	spec := testSpec()

	repoProv := repo.NewMemory()
	if err := repoProv.Create(t.Context(), spec); err != nil {
		t.Fatalf("seeding repo: %v", err)
	}

	err := Teardown(f.cloud(), repoProv, quietLogger(), SkipLoadBalancerDrain())(t.Context(), spec, registry.Record{})
	if err == nil {
		t.Fatal("Teardown succeeded, want a timeout waiting for the cluster to be deleted")
	}
	if repoProv.Deleted(spec) {
		t.Error("the repository was deleted even though the cluster was never deleted")
	}
}
