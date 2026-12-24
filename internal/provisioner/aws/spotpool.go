package aws

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
)

// spotNodePoolName is the Karpenter NodePool kubespin owns on an Auto Mode
// cluster that asked for spot capacity.
const spotNodePoolName = "kubespin-spot"

// spotNodePoolWeight ranks the spot pool above Auto Mode's built-in pools,
// which carry no weight. Karpenter tries the heaviest pool first, so new nodes
// prefer spot and fall back to on-demand when AWS has none.
const spotNodePoolWeight = 100

const (
	// spotNodePoolTimeout covers a new cluster's lag between EKS reporting it
	// active and its endpoint resolving, admitting its creator, and serving
	// the NodePool type.
	spotNodePoolTimeout  = 3 * time.Minute
	spotNodePoolInterval = 5 * time.Second

	// kubeRequestTimeout bounds one attempt, so an endpoint that silently
	// drops packets cannot use up the whole retry window on its own.
	kubeRequestTimeout = 15 * time.Second
)

// nodePoolAPI is the part of dynamic.ResourceInterface the spot pool needs.
type nodePoolAPI interface {
	Get(context.Context, string, metav1.GetOptions, ...string) (*unstructured.Unstructured, error)
	Apply(context.Context, string, *unstructured.Unstructured, metav1.ApplyOptions, ...string) (*unstructured.Unstructured, error)
	Delete(context.Context, string, metav1.DeleteOptions, ...string) error
}

func newNodePoolClient(cfg *rest.Config) (nodePoolAPI, error) {
	cfg = rest.CopyConfig(cfg)
	cfg.Timeout = kubeRequestTimeout
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client: %w", err)
	}
	return client.Resource(schema.GroupVersionResource{
		Group: "karpenter.sh", Version: "v1", Resource: "nodepools",
	}), nil
}

// spotNodePool mirrors Auto Mode's built-in general-purpose pool with spot as
// the only capacity type. The instance families stay broad on purpose: spot
// is interrupted less, and costs less, the more pools it can draw from.
func spotNodePool(spec core.ClusterSpec) *unstructured.Unstructured {
	in := func(key string, values ...any) any {
		return map[string]any{"key": key, "operator": "In", "values": values}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1",
		"kind":       "NodePool",
		"metadata": map[string]any{
			"name": spotNodePoolName,
			"labels": map[string]any{
				"app.kubernetes.io/managed-by": "kubespin",
				"kubespin/cluster":             spec.ID.String(),
			},
		},
		"spec": map[string]any{
			"weight": int64(spotNodePoolWeight),
			"disruption": map[string]any{
				"budgets":             []any{map[string]any{"nodes": "10%"}},
				"consolidationPolicy": "WhenEmptyOrUnderutilized",
				"consolidateAfter":    "30s",
			},
			"template": map[string]any{
				"spec": map[string]any{
					"expireAfter":            "336h",
					"terminationGracePeriod": "24h0m0s",
					// Auto Mode creates this NodeClass with its built-in pools.
					"nodeClassRef": map[string]any{
						"group": "eks.amazonaws.com", "kind": "NodeClass", "name": "default",
					},
					"requirements": []any{
						in("karpenter.sh/capacity-type", "spot"),
						in("eks.amazonaws.com/instance-category", "c", "m", "r"),
						map[string]any{
							"key": "eks.amazonaws.com/instance-generation", "operator": "Gt", "values": []any{"4"},
						},
						in("kubernetes.io/arch", "amd64"),
					},
				},
			},
		},
	}}
}

// reconcileSpotNodePool makes the spot NodePool match spec: present when it
// asks for spot, removed when it no longer does.
func (p *ClusterProvisioner) reconcileSpotNodePool(
	ctx context.Context, spec core.ClusterSpec, change *provisioner.Change,
) error {
	restConfig, err := p.RESTConfig(ctx, spec)
	if err != nil {
		return fmt.Errorf("reaching %s for its spot node pool: %w", spec.ID, err)
	}
	pools, err := p.c.nodePools(restConfig)
	if err != nil {
		return fmt.Errorf("building node pool client for %s: %w", spec.ID, err)
	}

	if !spec.AutopilotSpot {
		var removed bool
		err := p.retryKube(ctx, func() error {
			err := pools.Delete(ctx, spotNodePoolName, metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("deleting NodePool: %w", err)
			}
			removed = true
			return nil
		})
		if err != nil {
			return fmt.Errorf("removing spot node pool from %s: %w", spec.ID, err)
		}
		if removed {
			p.c.logger.Info("Removed Spot Node Pool", "pool", spotNodePoolName)
			record(change, "remove spot node pool "+spotNodePoolName)
		}
		return nil
	}

	var before, after int64
	err = p.retryKube(ctx, func() error {
		before = 0
		current, err := pools.Get(ctx, spotNodePoolName, metav1.GetOptions{})
		switch {
		case err == nil:
			before = current.GetGeneration()
		case !apierrors.IsNotFound(err):
			return fmt.Errorf("reading NodePool: %w", err)
		}
		applied, err := pools.Apply(ctx, spotNodePoolName, spotNodePool(spec),
			metav1.ApplyOptions{FieldManager: "kubespin", Force: true})
		if err != nil {
			return fmt.Errorf("applying NodePool: %w", err)
		}
		after = applied.GetGeneration()
		return nil
	})
	if err != nil {
		return fmt.Errorf("applying spot node pool to %s: %w", spec.ID, err)
	}

	// The API server bumps generation only when the pool's spec really
	// changed, so an identical apply is not reported as a change.
	if before != after {
		p.c.logger.Info("Applied Spot Node Pool", "pool", spotNodePoolName)
		record(change, "apply spot node pool "+spotNodePoolName)
	}
	return nil
}

// retryKube retries fn until it succeeds or spotNodePoolTimeout passes. A
// manifest the API server rejects as invalid fails at once: waiting cannot
// fix it.
func (p *ClusterProvisioner) retryKube(ctx context.Context, fn func() error) error {
	deadline := time.Now().Add(spotNodePoolTimeout)
	for {
		err := fn()
		if err == nil || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || time.Now().After(deadline) {
			return err
		}
		p.c.logger.Debug("Waiting For Kubernetes API", "error", err)

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the Kubernetes API: %w", ctx.Err())
		case <-time.After(p.kubeRetryInterval):
		}
	}
}
