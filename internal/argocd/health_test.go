package argocd

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/GitOpsHub/kubespin/internal/core"
)

func TestUnhealthy(t *testing.T) {
	app := func(name, health, sync string) unstructured.Unstructured {
		status := map[string]any{}
		if health != "" {
			status["health"] = map[string]any{"status": health}
		}
		if sync != "" {
			status["sync"] = map[string]any{"status": sync}
		}
		return unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": name}, "status": status,
		}}
	}
	profile := core.Profile{Addons: []core.AddonRef{{Name: ReleaseName}, {Name: "kyverno"}, {Name: "velero"}}}

	for name, tc := range map[string]struct {
		apps []unstructured.Unstructured
		want []string
	}{
		"all healthy, drift tolerated": {
			[]unstructured.Unstructured{
				app("root", "Healthy", "Synced"), app("kyverno", "Healthy", "OutOfSync"), app("velero", "Healthy", "Synced"),
			}, nil,
		},
		"root not synced, one degraded, one missing": {
			[]unstructured.Unstructured{app("root", "Healthy", "Unknown"), app("kyverno", "Degraded", "Synced")},
			[]string{"root (Healthy, Unknown)", "kyverno (Degraded, Synced)", "velero (not created)"},
		},
		"not reconciled yet": {
			[]unstructured.Unstructured{
				app("root", "Healthy", "Synced"), app("kyverno", "", ""), app("velero", "Healthy", "Synced"),
			}, []string{"kyverno (Unknown, Unknown)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := unhealthy(tc.apps, profile); !slices.Equal(got, tc.want) {
				t.Errorf("unhealthy = %v, want %v", got, tc.want)
			}
		})
	}
}
