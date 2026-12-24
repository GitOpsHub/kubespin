package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	"github.com/GitOpsHub/kubespin/internal/catalog"
	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
	"github.com/GitOpsHub/kubespin/internal/registry"
	"github.com/GitOpsHub/kubespin/internal/repo"
)

// fakeHealth reports unhealthy for its first few checks, then healthy.
type fakeHealth struct {
	unhealthyChecks int
	err             error
	calls           int
}

func (f *fakeHealth) Unhealthy(context.Context, *rest.Config, core.Profile) ([]string, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.calls <= f.unhealthyChecks {
		return []string{"kyverno (Degraded, Synced)"}, nil
	}
	return nil, nil
}

func TestVerifyAddonsStep(t *testing.T) {
	interval, timeout := addonHealthInterval, addonHealthTimeout
	t.Cleanup(func() { addonHealthInterval, addonHealthTimeout = interval, timeout })
	addonHealthInterval = time.Millisecond

	for name, tc := range map[string]struct {
		health  *fakeHealth
		timeout time.Duration
		wantLog string
		wantErr bool
	}{
		"waits until healthy":        {&fakeHealth{unhealthyChecks: 2}, time.Minute, "Addons Healthy", false},
		"names what stays unhealthy": {&fakeHealth{unhealthyChecks: 1 << 30}, 5 * time.Millisecond, "kyverno (Degraded, Synced)", false},
		"fails when it cannot ask":   {&fakeHealth{err: errors.New("unreachable")}, 5 * time.Millisecond, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			addonHealthTimeout = tc.timeout
			var log bytes.Buffer
			step := verifyAddonsStep(newFakeCloud().cloud(), tc.health, catalog.NewBuiltinResolver(),
				slog.New(slog.NewTextHandler(&log, nil)))

			err := step(t.Context(), testSpec(), registry.Record{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if !strings.Contains(log.String(), tc.wantLog) {
				t.Errorf("log %q lacks %q", log.String(), tc.wantLog)
			}
		})
	}
}

func TestTeardown_UnreachableLiveClusterStops(t *testing.T) {
	f := newFakeCloud()

	err := Teardown(f.cloud(), repo.NewMemory(), quietLogger())(t.Context(), testSpec(), registry.Record{})
	if err == nil || !strings.Contains(err.Error(), "--skip-lb-drain") {
		t.Fatalf("err = %v, want one naming the way out", err)
	}
	for _, call := range f.calls {
		if call == "Delete" {
			t.Fatal("the cluster was deleted with its load balancers undrained")
		}
	}
}

func TestTeardown_SkipLoadBalancerDrain(t *testing.T) {
	f := newFakeCloud()
	repoProv := repo.NewMemory()
	if err := repoProv.Create(t.Context(), testSpec()); err != nil {
		t.Fatal(err)
	}
	err := Teardown(f.cloud(), repoProv, quietLogger(), SkipLoadBalancerDrain())(t.Context(), testSpec(), registry.Record{})
	if err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	for _, call := range f.calls {
		if call == "RESTConfig" {
			t.Error("the drain ran although it was skipped")
		}
	}
}

// A failed cluster may still be running, so the drain is tried, but a create
// that never produced an API server must still be deletable without a flag.
func TestTeardown_FailedClusterTriesTheDrain(t *testing.T) {
	f := newFakeCloud()
	f.statuses = []provisioner.Status{provisioner.StatusFailed}
	repoProv := repo.NewMemory()
	if err := repoProv.Create(t.Context(), testSpec()); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	err := Teardown(f.cloud(), repoProv, slog.New(slog.NewTextHandler(&log, nil)))(t.Context(), testSpec(), registry.Record{})
	if err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if !strings.Contains(log.String(), "Load Balancers Not Drained") {
		t.Errorf("no warning about possible leftovers: %s", log.String())
	}
}
