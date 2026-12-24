package aws

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/GitOpsHub/kubespin/internal/core"
)

// fakeNodePools holds one NodePool, bumping its generation only when its spec
// changes, as the API server does.
type fakeNodePools struct {
	pool     *unstructured.Unstructured
	failures []error // returned, in order, before any call succeeds
	applies  int
	onApply  func()
}

func (f *fakeNodePools) fail() error {
	if len(f.failures) == 0 {
		return nil
	}
	err := f.failures[0]
	f.failures = f.failures[1:]
	return err
}

func notFound() error {
	return apierrors.NewNotFound(schema.GroupResource{Group: "karpenter.sh", Resource: "nodepools"}, spotNodePoolName)
}

func (f *fakeNodePools) Get(context.Context, string, metav1.GetOptions, ...string) (*unstructured.Unstructured, error) {
	if err := f.fail(); err != nil {
		return nil, err
	}
	if f.pool == nil {
		return nil, notFound()
	}
	return f.pool, nil
}

func (f *fakeNodePools) Apply(_ context.Context, _ string, obj *unstructured.Unstructured, _ metav1.ApplyOptions, _ ...string) (*unstructured.Unstructured, error) {
	if err := f.fail(); err != nil {
		return nil, err
	}
	f.applies++
	if f.onApply != nil {
		f.onApply()
	}
	generation := int64(1)
	if f.pool != nil {
		generation = f.pool.GetGeneration()
		if !reflect.DeepEqual(f.pool.Object["spec"], obj.Object["spec"]) {
			generation++
		}
	}
	f.pool = obj.DeepCopy()
	f.pool.SetGeneration(generation)
	return f.pool, nil
}

func (f *fakeNodePools) Delete(context.Context, string, metav1.DeleteOptions, ...string) error {
	if err := f.fail(); err != nil {
		return err
	}
	if f.pool == nil {
		return notFound()
	}
	f.pool = nil
	return nil
}

func autoSpotSpec() core.ClusterSpec {
	spec := testSpec()
	spec.NodePools = nil
	spec.Autopilot = true
	spec.AutopilotSpot = true
	return spec
}

func TestReconcile_AutoModeSpotPool(t *testing.T) {
	f := newFakeAWS()
	spec := autoSpotSpec()
	f.activeCluster(spec)
	f.kube.onApply = func() {
		if f.called("CreateAddon") {
			t.Error("an add-on was installed before the spot pool, so its node could be on-demand")
		}
	}
	p := NewClusterProvisioner(f.clients())

	change, err := p.Reconcile(t.Context(), spec)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	f.kube.onApply = nil // ordering only matters on the first run
	if !slices.Contains(change.Details, "apply spot node pool "+spotNodePoolName) {
		t.Errorf("Details = %v, want the spot pool reported", change.Details)
	}
	if f.kube.pool == nil {
		t.Fatal("no spot node pool was applied")
	}

	reqs, _, err := unstructured.NestedSlice(f.kube.pool.Object, "spec", "template", "spec", "requirements")
	if err != nil {
		t.Fatalf("reading requirements: %v", err)
	}
	want := map[string]any{"key": "karpenter.sh/capacity-type", "operator": "In", "values": []any{"spot"}}
	if !slices.ContainsFunc(reqs, func(r any) bool { return reflect.DeepEqual(r, want) }) {
		t.Errorf("requirements = %v, want spot as the only capacity type", reqs)
	}

	// A second run changes nothing.
	if change, err = p.Reconcile(t.Context(), spec); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if change.Changed {
		t.Errorf("second Reconcile reported %v, want no change", change.Details)
	}

	// Drift on the pool is put back.
	if err := unstructured.SetNestedField(f.kube.pool.Object, int64(1), "spec", "weight"); err != nil {
		t.Fatal(err)
	}
	if change, err = p.Reconcile(t.Context(), spec); err != nil || !change.Changed {
		t.Errorf("Reconcile after drift = %+v, %v; want a change", change, err)
	}

	// A spec that never mentions Auto Mode leaves the pool alone.
	silent := spec
	silent.Autopilot, silent.AutopilotSpot = false, false
	if _, err = p.Reconcile(t.Context(), silent); err != nil || f.kube.pool == nil {
		t.Errorf("pool = %v, err = %v; want the pool kept", f.kube.pool, err)
	}

	// Turning spot off removes it.
	spec.AutopilotSpot = false
	if change, err = p.Reconcile(t.Context(), spec); err != nil {
		t.Fatalf("Reconcile without spot: %v", err)
	}
	if f.kube.pool != nil || !change.Changed {
		t.Errorf("pool = %v, change = %+v; want it removed and reported", f.kube.pool, change)
	}
}

func TestReconcile_AutoModeSpotPool_Retries(t *testing.T) {
	t.Run("waits out a cluster that is not serving yet", func(t *testing.T) {
		f := newFakeAWS()
		spec := autoSpotSpec()
		f.activeCluster(spec)
		f.kube.failures = []error{errors.New("no such host"), apierrors.NewUnauthorized("not yet")}
		p := NewClusterProvisioner(f.clients())
		p.kubeRetryInterval = time.Millisecond

		if _, err := p.Reconcile(t.Context(), spec); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if f.kube.applies != 1 {
			t.Errorf("applies = %d, want 1", f.kube.applies)
		}
	})

	t.Run("fails at once on an invalid manifest", func(t *testing.T) {
		f := newFakeAWS()
		spec := autoSpotSpec()
		f.activeCluster(spec)
		f.kube.failures = []error{apierrors.NewInvalid(schema.GroupKind{Kind: "NodePool"}, spotNodePoolName, nil)}

		_, err := NewClusterProvisioner(f.clients()).Reconcile(t.Context(), spec)
		if !apierrors.IsInvalid(err) {
			t.Errorf("err = %v, want the API server's rejection", err)
		}
	})
}

func TestReconcile_AutoModeSpotRejectedOnStandardCluster(t *testing.T) {
	f := newFakeAWS()
	f.activeCluster(testSpec())

	_, err := NewClusterProvisioner(f.clients()).Reconcile(t.Context(), autoSpotSpec())
	if !errors.Is(err, core.ErrInvalidSpec) {
		t.Errorf("err = %v, want ErrInvalidSpec", err)
	}
}

func TestReconcile_AuthorizedCIDRs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		live, want []string
		update     bool
	}{
		{"narrowing an open endpoint", []string{"0.0.0.0/0"}, []string{"203.0.113.4/32"}, true},
		{"same list, other spelling", []string{"10.0.0.0/8", "203.0.113.0/24"}, []string{"203.0.113.4/24", "10.0.0.0/8"}, false},
		{"none given keeps the live allowlist", []string{"203.0.113.4/32"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAWS()
			spec := testSpec()
			spec.Access = core.AccessPublic
			f.activeCluster(spec)
			f.cluster.ResourcesVpcConfig.PublicAccessCidrs = tc.live
			spec.AuthorizedCIDRs = tc.want

			p := NewClusterProvisioner(f.clients())
			p.wait.Interval = time.Millisecond
			if _, err := p.Reconcile(t.Context(), spec); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if got := f.called("UpdateClusterConfig"); got != tc.update {
				t.Fatalf("UpdateClusterConfig called = %v, want %v", got, tc.update)
			}
			if tc.update && f.lastUpdateConfig.ResourcesVpcConfig.SubnetIds != nil {
				t.Error("an access update must not carry subnets")
			}
		})
	}
}

// A first create given the wrong CIDR leaves an active cluster nothing can
// reach. Rerunning with the right one must open the allowlist, and wait for
// it, before using the Kubernetes API.
func TestCreate_ResumeFixesAllowlistFirst(t *testing.T) {
	f := newFakeAWS()
	spec := autoSpotSpec()
	spec.Access = core.AccessPublic
	f.activeCluster(spec)
	f.cluster.ResourcesVpcConfig.PublicAccessCidrs = []string{"198.51.100.1/32"}
	spec.AuthorizedCIDRs = []string{"203.0.113.4/32"}
	f.kube.onApply = func() {
		if !f.called("DescribeUpdate") || f.cluster.Status != ekstypes.ClusterStatusActive {
			t.Error("the Kubernetes API was used before the allowlist update finished")
		}
	}
	p := NewClusterProvisioner(f.clients())
	p.wait.Interval = time.Millisecond

	if err := p.Create(t.Context(), spec); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if f.kube.applies != 1 {
		t.Errorf("applies = %d, want 1", f.kube.applies)
	}
}

func TestReconcile_FailedAccessUpdateIsAnError(t *testing.T) {
	f := newFakeAWS()
	spec := testSpec()
	f.activeCluster(spec)
	f.updateStatus = ekstypes.UpdateStatusFailed
	spec.Access = core.AccessPublic
	p := NewClusterProvisioner(f.clients())
	p.wait.Interval = time.Millisecond

	if _, err := p.Reconcile(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "fake reason") {
		t.Errorf("err = %v, want the update's failure reason", err)
	}
}
