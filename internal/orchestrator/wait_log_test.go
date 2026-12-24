package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/GitOpsHub/kubespin/internal/catalog"
	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
	"github.com/GitOpsHub/kubespin/internal/registry"
	"github.com/GitOpsHub/kubespin/internal/repo"
)

// A long wait logs that it is still going, and stops logging once stopped.
func TestLogWhileWaiting_LogsUntilStopped(t *testing.T) {
	previous := waitingLogInterval
	waitingLogInterval = 10 * time.Millisecond
	t.Cleanup(func() { waitingLogInterval = previous })

	var buf syncBuffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	stop := logWhileWaiting(context.Background(), logger, "eks-spot", "control plane")
	time.Sleep(35 * time.Millisecond)
	stop()
	logged := strings.Count(buf.String(), "Still Waiting")
	if logged == 0 {
		t.Fatal("expected at least one Still Waiting line")
	}

	time.Sleep(30 * time.Millisecond)
	if after := strings.Count(buf.String(), "Still Waiting"); after != logged {
		t.Errorf("logged %d more lines after stop", after-logged)
	}
	if !strings.Contains(buf.String(), "for=\"control plane\"") {
		t.Errorf("line does not say what it waits for: %q", buf.String())
	}
}

// slowInstaller blocks like a Helm install waiting for Argo CD's pods.
type slowInstaller struct{ delay time.Duration }

func (s slowInstaller) Install(context.Context, *rest.Config, core.AddonRef) error {
	time.Sleep(s.delay)
	return nil
}

// The Argo CD install waits up to ten minutes inside one Helm call, so the
// step has to say it is still going.
func TestInstallArgoCDStep_LogsHeartbeat(t *testing.T) {
	previous := waitingLogInterval
	waitingLogInterval = 5 * time.Millisecond
	t.Cleanup(func() { waitingLogInterval = previous })

	var buf syncBuffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	repoProv := repo.NewMemory()
	if err := repoProv.Create(t.Context(), testSpec()); err != nil {
		t.Fatalf("creating repo: %v", err)
	}

	step := installArgoCDStep(newFakeCloud().cloud(), slowInstaller{delay: 60 * time.Millisecond}, &fakeApplier{},
		repoProv, catalog.NewBuiltinResolver(), logger)
	if err := step(t.Context(), testSpec(), registry.Record{}); err != nil {
		t.Fatalf("step: %v", err)
	}
	if !strings.Contains(buf.String(), `for="Argo CD to become ready"`) {
		t.Errorf("no heartbeat while Argo CD installs: %s", buf.String())
	}
}

// Poll failures that a wait rides out go to the run's logger, not
// slog.Default(), which ignores --log-format and --log-level.
func TestWaitOptions_LogsThroughTheRunsLogger(t *testing.T) {
	logger := quietLogger()
	if got := waitOptions(Cloud{}, logger).Logger; got != logger {
		t.Error("an unset wait logger was not replaced with the run's")
	}
	own := quietLogger()
	if got := waitOptions(Cloud{Wait: provisioner.WaitOptions{Logger: own}}, logger).Logger; got != own {
		t.Error("an explicit wait logger was overridden")
	}
}

// The API server refusing the Service list is the last chance to say that
// load balancers may outlive the cluster.
func TestDrainLoadBalancers_WarnsWhenServicesCannotBeListed(t *testing.T) {
	clientset := fake.NewClientset()
	clientset.PrependReactor("list", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("dial tcp: i/o timeout")
	})

	var buf syncBuffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	if err := drainLoadBalancersWith(t.Context(), clientset, testSpec(), logger); err != nil {
		t.Fatalf("drainLoadBalancersWith: %v", err)
	}
	for _, want := range []string{"level=WARN", "Skipped Load Balancer Drain", "next="} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log is missing %q: %s", want, buf.String())
		}
	}
}

func TestDrainLoadBalancers_NamesTheServices(t *testing.T) {
	clientset := fake.NewClientset(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "argocd-server", Namespace: "argocd"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
	})

	var buf syncBuffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	if err := drainLoadBalancersWith(t.Context(), clientset, testSpec(), logger); err != nil {
		t.Fatalf("drainLoadBalancersWith: %v", err)
	}
	if !strings.Contains(buf.String(), "argocd/argocd-server") {
		t.Errorf("drain does not name the service: %s", buf.String())
	}
}

func TestNextAction(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		phase core.Phase
		want  string
	}{
		"lease lost beats cancellation": {
			fmt.Errorf("%w (run stopped at: %w)", ErrLeaseLost, context.Canceled), core.PhasePending, "another run"},
		"interrupted":    {fmt.Errorf("waiting: %w", context.Canceled), core.PhaseRepoPushed, "interrupted"},
		"argocd install": {errors.New("timed out"), core.PhaseRepoPushed, "argocd namespace"},
		"anything else":  {errors.New("quota exceeded"), core.PhasePending, "fix the cause"},
	} {
		if got := nextAction(tc.err, "apply", tc.phase); !strings.Contains(got, tc.want) {
			t.Errorf("%s: nextAction = %q, want it to mention %q", name, got, tc.want)
		}
	}
}

// A failed teardown leaves one structured error saying what to do next, as a
// failed apply step does.
func TestDelete_LogsAFailedTeardownOnce(t *testing.T) {
	reg := registry.NewMemory()
	seedReadyCluster(t, reg, testSpec())

	var buf syncBuffer
	o := New(reg, WithHolder("test-runner"), WithLogger(slog.New(slog.NewTextHandler(&buf, nil))))
	_, err := o.Delete(t.Context(), testSpec(), func(context.Context, core.ClusterSpec, registry.Record) error {
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("Delete succeeded, want the teardown's error")
	}
	if got := strings.Count(buf.String(), "level=ERROR"); got != 1 {
		t.Errorf("logged %d errors, want 1: %s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "rerun the same kubespin delete") {
		t.Errorf("error does not say what to do next: %s", buf.String())
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
