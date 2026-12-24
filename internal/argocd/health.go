package argocd

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/GitOpsHub/kubespin/internal/core"
)

// RootApplicationName is the app-of-apps Application every other one hangs off.
const RootApplicationName = "root"

// HealthChecker reports which of a profile's Applications are not healthy yet.
type HealthChecker interface {
	// Unhealthy returns one "name (state)" entry per Application that is
	// missing or not healthy, or none when everything is up.
	Unhealthy(ctx context.Context, restConfig *rest.Config, profile core.Profile) ([]string, error)
}

// ApplicationHealth is the real HealthChecker, reading Argo CD's own verdicts.
type ApplicationHealth struct{}

// Unhealthy implements HealthChecker.
func (ApplicationHealth) Unhealthy(
	ctx context.Context, restConfig *rest.Config, profile core.Profile,
) ([]string, error) {
	client, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client: %w", err)
	}
	list, err := client.Resource(schema.GroupVersionResource{
		Group: "argoproj.io", Version: "v1alpha1", Resource: "applications",
	}).Namespace(Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing Argo CD Applications: %w", err)
	}
	return unhealthy(list.Items, profile), nil
}

func unhealthy(apps []unstructured.Unstructured, profile core.Profile) []string {
	byName := make(map[string]unstructured.Unstructured, len(apps))
	for _, app := range apps {
		byName[app.GetName()] = app
	}

	var out []string
	check := func(name string, needsSync bool) {
		app, ok := byName[name]
		if !ok {
			out = append(out, name+" (not created)")
			return
		}
		health, _, _ := unstructured.NestedString(app.Object, "status", "health", "status")
		sync, _, _ := unstructured.NestedString(app.Object, "status", "sync", "status")
		if health == "" {
			health = "Unknown"
		}
		if sync == "" {
			sync = "Unknown"
		}
		if health != "Healthy" || sync == "Unknown" || (needsSync && sync != "Synced") {
			out = append(out, fmt.Sprintf("%s (%s, %s)", name, health, sync))
		}
	}

	// The root must be in sync, or the addon list below it is not current. An
	// addon only has to be healthy: some charts never settle at Synced because
	// their controllers edit their own resources.
	check(RootApplicationName, true)
	for _, addon := range profile.Addons {
		if addon.Name != ReleaseName { // installed by Helm, not an Application
			check(addon.Name, false)
		}
	}
	return out
}
