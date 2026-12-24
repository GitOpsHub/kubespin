package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/GitOpsHub/kubespin/internal/argocd"
	"github.com/GitOpsHub/kubespin/internal/catalog"
	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
	"github.com/GitOpsHub/kubespin/internal/registry"
	"github.com/GitOpsHub/kubespin/internal/repo"
)

// Cloud bundles the provisioners for one cloud. Assembling them here keeps the
// per-cloud construction in one place, so adding GCP and Azure is a matter of
// building this struct differently rather than changing the orchestrator.
type Cloud struct {
	Cluster provisioner.ClusterProvisioner
	Network provisioner.NetworkProvisioner

	// Wait tunes how cluster creation is polled.
	Wait provisioner.WaitOptions
}

// ProvisioningSteps builds the steps that drive a real cluster from pending to
// ready.
func ProvisioningSteps(
	cloud Cloud, repoProv repo.Provisioner, resolver catalog.Resolver, reg registry.Registry,
	installer argocd.Installer, applier argocd.KubeApplier, health argocd.HealthChecker, logger *slog.Logger,
) map[core.Phase]Step {
	if logger == nil {
		logger = slog.Default()
	}

	steps := DefaultSteps()
	steps[core.PhasePending] = StepFunc{
		Label: "create cluster",
		Fn:    createClusterStep(cloud, logger),
	}
	steps[core.PhaseClusterCreated] = StepFunc{
		Label: "create and seed repository",
		Fn:    seedRepoStep(repoProv, resolver, logger),
	}
	steps[core.PhaseRepoPushed] = StepFunc{
		Label: "install argocd",
		Fn:    installArgoCDStep(cloud, installer, applier, repoProv, resolver, logger),
	}
	steps[core.PhaseArgoCDInstalled] = StepFunc{
		Label: "verify addons healthy",
		Fn:    verifyAddonsStep(cloud, health, resolver, logger),
	}
	return steps
}

// installArgoCDStep installs Argo CD into the cluster, applies the
// self-referential root Application directly (never committed to the repo it
// manages), and commits the per-addon Applications app-of-apps discovers.
//
// It needs a *rest.Config for the cluster, which only exists once the
// cluster is active — provisioner.RESTConfigProvisioner is implemented by
// every cloud's ClusterProvisioner (internal/provisioner/{aws,gcp,azure}),
// so the type assertion here only fails for a hypothetical future provider
// that has not implemented it yet.
// restConfigFor builds the *rest.Config for spec's cluster, the prerequisite
// every direct-to-API-server call (installing/upgrading Argo CD, applying the
// root Application) needs before it can do anything.
func restConfigFor(ctx context.Context, cloud Cloud, spec core.ClusterSpec) (*rest.Config, error) {
	restConfigProv, ok := cloud.Cluster.(provisioner.RESTConfigProvisioner)
	if !ok {
		return nil, fmt.Errorf("provider %s cannot build a cluster REST config", cloud.Cluster.Provider())
	}
	restConfig, err := restConfigProv.RESTConfig(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("building REST config for %s: %w", spec.ID, err)
	}

	// client-go prints every API-server warning header to stderr through
	// klog, bypassing kubespin's own logger entirely: installing Argo CD on
	// GKE Autopilot emits seven "Autopilot updated Deployment ... defaulted
	// unspecified 'cpu' resource" lines mid-run, unprefixed and unleveled.
	// They describe the cluster's own admission behaviour, not anything
	// kubespin did or can act on, so they are dropped rather than reformatted.
	restConfig.WarningHandler = rest.NoWarnings{}

	return restConfig, nil
}

func installArgoCDStep(
	cloud Cloud, installer argocd.Installer, applier argocd.KubeApplier,
	repoProv repo.Provisioner, resolver catalog.Resolver, logger *slog.Logger,
) func(context.Context, core.ClusterSpec, registry.Record) error {
	return func(ctx context.Context, spec core.ClusterSpec, _ registry.Record) error {
		restConfig, err := restConfigFor(ctx, cloud, spec)
		if err != nil {
			return fmt.Errorf("building kubernetes client config for %s: %w", spec.ID, err)
		}

		profile, err := catalog.ResolveForCluster(ctx, resolver, spec)
		if err != nil {
			return fmt.Errorf("resolving profile for %s: %w", spec.ID, err)
		}

		addon, ok := profile.Addon(argocd.ReleaseName)
		if !ok {
			return fmt.Errorf("resolved profile for %s carries no argocd addon", spec.ID)
		}
		// The installer logs its own outcome (installed, upgraded or already up
		// to date), which this step cannot tell apart.
		if err := withHeartbeat(ctx, logger, spec.ID, "Argo CD to become ready", func() error {
			return installer.Install(ctx, restConfig, addon)
		}); err != nil {
			return fmt.Errorf("installing argocd for %s: %w", spec.ID, err)
		}

		repoURL, err := repoProv.RepoURL(ctx, spec)
		if err != nil {
			return fmt.Errorf("resolving repository URL for %s: %w", spec.ID, err)
		}

		// The repository is always private, so without this Secret the root
		// Application below fails its first reconcile with "authentication
		// required" and never discovers a single addon. Applied before the
		// root Application so the credential already exists the moment Argo
		// CD's repo-server first tries to use it.
		username, password := repoProv.Credentials()
		repoCreds, err := argocd.RenderRepoCredentialsSecret(repoURL, username, password)
		if err != nil {
			return fmt.Errorf("rendering repository credentials for %s: %w", spec.ID, err)
		}
		if err := applier.Apply(ctx, restConfig, repoCreds); err != nil {
			return fmt.Errorf("applying repository credentials for %s: %w", spec.ID, err)
		}
		logger.Info("Applied Repository Credentials", "cluster", spec.ID)

		rootApp, err := argocd.RenderRootApplication(repoURL)
		if err != nil {
			return fmt.Errorf("rendering root Application for %s: %w", spec.ID, err)
		}
		if err := applier.Apply(ctx, restConfig, rootApp); err != nil {
			return fmt.Errorf("applying root Application for %s: %w", spec.ID, err)
		}
		logger.Info("Applied Root Application", "cluster", spec.ID)

		// The repository provisioner logs the commit, when there is one.
		if _, err := repo.ReconcileAppOfApps(ctx, repoProv, spec, profile); err != nil {
			return fmt.Errorf("committing app-of-apps for %s: %w", spec.ID, err)
		}
		return nil
	}
}

// addonHealthTimeout and addonHealthInterval bound verifyAddonsStep's wait.
// Variables only so tests need not sleep.
var (
	addonHealthTimeout  = 10 * time.Minute
	addonHealthInterval = 10 * time.Second
)

// verifyAddonsStep waits for Argo CD to report every addon healthy.
//
// Addons still unhealthy at the timeout are named in a warning, and the
// cluster becomes ready anyway. Only a ready cluster's apply pushes addon
// changes, so holding the phase back would block the very apply that carries
// the fix. Not being able to ask at all does fail the step.
func verifyAddonsStep(
	cloud Cloud, health argocd.HealthChecker, resolver catalog.Resolver, logger *slog.Logger,
) func(context.Context, core.ClusterSpec, registry.Record) error {
	return func(ctx context.Context, spec core.ClusterSpec, _ registry.Record) error {
		profile, err := catalog.ResolveForCluster(ctx, resolver, spec)
		if err != nil {
			return fmt.Errorf("resolving profile for %s: %w", spec.ID, err)
		}
		restConfig, err := restConfigFor(ctx, cloud, spec)
		if err != nil {
			return fmt.Errorf("building kubernetes client config for %s: %w", spec.ID, err)
		}

		started := time.Now()
		defer logWhileWaiting(ctx, logger, spec.ID, "addons to become healthy")()
		for {
			unhealthy, err := health.Unhealthy(ctx, restConfig, profile)
			if err == nil && len(unhealthy) == 0 {
				logger.Info("Addons Healthy", "cluster", spec.ID, "took", time.Since(started))
				return nil
			}
			if time.Since(started) >= addonHealthTimeout {
				if err != nil {
					return fmt.Errorf("checking addon health for %s: %w", spec.ID, err)
				}
				logger.Warn("Addons Not Healthy", "cluster", spec.ID, "addons", unhealthy, "waited", addonHealthTimeout,
					"next", "the cluster is usable; see each Application in Argo CD, which keeps retrying")
				return nil
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("waiting for addons of %s: %w", spec.ID, ctx.Err())
			case <-time.After(addonHealthInterval):
			}
		}
	}
}

// seedRepoStep creates the cluster's repository (idempotent) and commits its
// initial cluster.yaml, addons.yaml, and .state.yaml.
func seedRepoStep(
	repoProv repo.Provisioner, resolver catalog.Resolver, logger *slog.Logger,
) func(context.Context, core.ClusterSpec, registry.Record) error {
	return func(ctx context.Context, spec core.ClusterSpec, _ registry.Record) error {
		profile, err := catalog.ResolveForCluster(ctx, resolver, spec)
		if err != nil {
			return fmt.Errorf("resolving profile for %s: %w", spec.ID, err)
		}

		logger.Info("Resolved Addons", "cluster", spec.ID, "size", spec.Size, "count", len(profile.Addons))

		// The repository provisioner logs the repository and commit it creates.
		if err := repo.Seed(ctx, repoProv, spec, profile); err != nil {
			return fmt.Errorf("seeding repository for %s: %w", spec.ID, err)
		}
		return nil
	}
}

// ReadyReconcile builds the ReconcileFunc that keeps a ready cluster
// converged on every subsequent `apply`: an infra diff routes to
// cloud.Cluster.Reconcile, an addon diff routes to repo.ReconcileAddons, and a
// no-change run makes neither call. See WithReadyReconcile.
//
// Argo CD's own release is the one addon app-of-apps cannot converge, since it
// cannot sync itself — installArgoCDStep is the only other caller of
// installer.Install, and that only runs once, on the PhaseRepoPushed->
// PhaseArgoCDInstalled transition. Without re-running it here, a
// cluster.yaml override touching the "argocd" addon (e.g. exposing
// argocd-server) would commit into addons.yaml on every subsequent apply but
// never actually reach the live release. installer.Install is documented
// safe to call on every apply (see the Installer interface): it compares the
// deployed release against the resolved addon and returns without a single
// cluster-mutating Helm call when the two already match, so this genuinely
// costs nothing on the common no-change path.
func ReadyReconcile(
	cloud Cloud, installer argocd.Installer, repoProv repo.Provisioner, resolver catalog.Resolver, logger *slog.Logger,
) ReconcileFunc {
	if logger == nil {
		logger = slog.Default()
	}

	return func(ctx context.Context, spec core.ClusterSpec, _ registry.Record) error {
		stopWaiting := logWhileWaiting(ctx, logger, spec.ID, "cluster infra changes")
		change, err := cloud.Cluster.Reconcile(ctx, spec)
		stopWaiting()
		if err != nil {
			return fmt.Errorf("reconciling infra for %s: %w", spec.ID, err)
		}
		if change.Changed {
			logger.Info("Reconciled Cluster Infra", "cluster", spec.ID, "changes", change.Details)
		}

		profile, err := catalog.ResolveForCluster(ctx, resolver, spec)
		if err != nil {
			return fmt.Errorf("resolving profile for %s: %w", spec.ID, err)
		}

		addon, ok := profile.Addon(argocd.ReleaseName)
		if !ok {
			return fmt.Errorf("resolved profile for %s carries no argocd addon", spec.ID)
		}
		restConfig, err := restConfigFor(ctx, cloud, spec)
		if err != nil {
			return fmt.Errorf("building kubernetes client config for %s: %w", spec.ID, err)
		}
		if err := withHeartbeat(ctx, logger, spec.ID, "Argo CD to become ready", func() error {
			return installer.Install(ctx, restConfig, addon)
		}); err != nil {
			return fmt.Errorf("reconciling argocd release for %s: %w", spec.ID, err)
		}

		// addons.yaml and apps/*.yaml are reconciled together from a single
		// repository Clone so a no-change apply halves its GitHub API calls. The
		// repository provisioner logs each commit it makes.
		if _, _, err := repo.ReconcileReady(ctx, repoProv, spec, profile); err != nil {
			return fmt.Errorf("reconciling repository for %s: %w", spec.ID, err)
		}
		return nil
	}
}

// Teardown builds the TeardownFunc that performs the reverse teardown: drain
// load balancers, delete the cluster, delete the network, delete the repo —
// deliberately in that order, opposite of Apply, so nothing is deleted while
// another step might still need it.
//
// Every step here is idempotent (a Delete on something already gone converges
// rather than errors), which is what lets Delete retry this whole function
// after a partial failure instead of needing to track which sub-step it
// reached — and what lets orchestrator.Delete re-run it over an
// already-decommissioned cluster to clean up whatever a previous run left.
func Teardown(cloud Cloud, repoProv repo.Provisioner, logger *slog.Logger, opts ...TeardownOption) TeardownFunc {
	if logger == nil {
		logger = slog.Default()
	}
	var o teardownOptions
	for _, opt := range opts {
		opt(&o)
	}

	return func(ctx context.Context, spec core.ClusterSpec, _ registry.Record) error {
		// Must happen before the cluster itself goes: a Kubernetes Service of
		// type LoadBalancer (Argo CD's own exposure, or an addon's) owns a real
		// cloud load balancer that deleting the cluster does not clean up on its
		// own, left orphaned — billing indefinitely — and blocking the VPC/
		// network teardown below with a dependency violation.
		if o.skipDrain {
			logger.Warn("Skipped Load Balancer Drain", "cluster", spec.ID, "reason", "asked to", "next", checkLeftoversNext)
		} else if err := drainLoadBalancers(ctx, cloud, spec, logger); err != nil {
			return fmt.Errorf("draining load balancers for %s (pass --skip-lb-drain to delete anyway, "+
				"which can leave load balancers behind that keep billing): %w", spec.ID, err)
		}

		// Node pools drain before the control plane goes, so this call blocks
		// for minutes; say so rather than looking hung.
		logger.Info("Deleting Cluster",
			"cluster", spec.ID, "note", "node pools drain first; takes several minutes")
		started := time.Now()
		if err := withHeartbeat(ctx, logger, spec.ID, "node pools to drain", func() error {
			return cloud.Cluster.Delete(ctx, spec)
		}); err != nil {
			return fmt.Errorf("deleting cluster %s: %w", spec.ID, err)
		}

		// Delete only requests the teardown. Waiting for the cloud to report the
		// cluster gone is what makes the decommissioned phase honest: the caller
		// records it only after this returns.
		if err := withHeartbeat(ctx, logger, spec.ID, "cluster deletion", func() error {
			return provisioner.WaitUntilGone(ctx, cloud.Cluster, spec, waitOptions(cloud, logger))
		}); err != nil {
			return fmt.Errorf("waiting for cluster %s to be deleted: %w", spec.ID, err)
		}
		logger.Info("Deleted Cluster", "cluster", spec.ID, "took", time.Since(started))

		// Reverses EnsureNetwork, symmetric with createClusterStep calling it on
		// the way up. Identified by deterministic name rather than spec.Subnets,
		// so this is safe even when delete was not given the same --subnets an
		// earlier apply was.
		if cloud.Network != nil {
			started := time.Now()
			if err := withHeartbeat(ctx, logger, spec.ID, "network deletion", func() error {
				return cloud.Network.DeleteNetwork(ctx, spec)
			}); err != nil {
				return fmt.Errorf("deleting network for %s: %w", spec.ID, err)
			}
			// Not "Deleted Network": DeleteNetwork is a no-op for a network the
			// operator supplied, and the provisioners log what they delete.
			logger.Info("Network Teardown Complete", "cluster", spec.ID, "took", time.Since(started))
		}

		// Last, and deliberately after every cloud resource is gone: the
		// repository is the only record of what this cluster was, so it
		// outlives the infrastructure right up until there is nothing left to
		// describe. Deleting it — rather than archiving it — is what frees
		// the name for a future apply of the same cluster ID.
		if err := repoProv.Delete(ctx, spec); err != nil {
			return fmt.Errorf("deleting repository for %s: %w", spec.ID, err)
		}
		return nil
	}
}

// TeardownOption configures Teardown.
type TeardownOption func(*teardownOptions)

type teardownOptions struct{ skipDrain bool }

// SkipLoadBalancerDrain deletes the cluster without draining its load
// balancers first: the way out when its API server is gone for good.
func SkipLoadBalancerDrain() TeardownOption {
	return func(o *teardownOptions) { o.skipDrain = true }
}

const checkLeftoversNext = "after the delete, check the cloud console for load balancers this cluster left behind"

// drainLoadBalancersTimeout/drainLoadBalancersPollInterval bound how long
// Teardown waits for a deleted Service's cloud load balancer to actually tear
// down before the teardown fails. SkipLoadBalancerDrain is what keeps a stuck
// drain from wedging delete forever.
const (
	drainLoadBalancersTimeout      = 3 * time.Minute
	drainLoadBalancersPollInterval = 5 * time.Second
)

// drainLoadBalancers deletes every Service of type LoadBalancer across all
// namespaces and waits for each to actually disappear from the API before
// returning.
//
// A cluster that is gone, going, or never came up has nothing to drain, which
// is what lets a resumed delete converge. A live one that cannot be reached is
// an error: deleting it anyway would orphan load balancers that keep billing.
func drainLoadBalancers(ctx context.Context, cloud Cloud, spec core.ClusterSpec, logger *slog.Logger) error {
	state, err := cloud.Cluster.Describe(ctx, spec)
	if err != nil {
		return fmt.Errorf("checking whether %s is running: %w", spec.ID, err)
	}
	switch state.Status {
	case provisioner.StatusActive, provisioner.StatusUpdating:
	case provisioner.StatusFailed:
		// Either it never came up, or a running cluster's last update failed.
		// Try, but do not demand a flag to clean up a failed create.
		if err := drainRunningCluster(ctx, cloud, spec, logger); err != nil {
			if ctx.Err() != nil {
				return err
			}
			logger.Warn("Load Balancers Not Drained", "cluster", spec.ID,
				"reason", "cluster is failed", "next", checkLeftoversNext, "error", err)
		}
		return nil
	case provisioner.StatusAbsent, provisioner.StatusCreating, provisioner.StatusDeleting:
		logger.Info("Skipped Load Balancer Drain", "cluster", spec.ID, "reason", "cluster is "+string(state.Status))
		return nil
	}
	return drainRunningCluster(ctx, cloud, spec, logger)
}

func drainRunningCluster(ctx context.Context, cloud Cloud, spec core.ClusterSpec, logger *slog.Logger) error {
	restConfig, err := restConfigFor(ctx, cloud, spec)
	if err != nil {
		return err
	}

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("building Kubernetes client for %s: %w", spec.ID, err)
	}
	return drainLoadBalancersWith(ctx, clientset, spec, logger)
}

// drainLoadBalancersWith is drainLoadBalancers against an already-built
// client, split out so it can run against a fake clientset.
func drainLoadBalancersWith(ctx context.Context, clientset kubernetes.Interface, spec core.ClusterSpec, logger *slog.Logger) error {
	// Argo CD first: every addon Application self-heals, so a LoadBalancer
	// Service deleted out from under a running application controller is
	// recreated within seconds — and the cloud provisions a fresh load
	// balancer for it, which the cluster's deletion then orphans.
	stopArgoCDSync(ctx, clientset, spec, logger)

	services, err := clientset.CoreV1().Services("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing services in %s: %w", spec.ID, err)
	}

	var toDelete []corev1.Service
	for _, svc := range services.Items {
		if svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
			toDelete = append(toDelete, svc)
		}
	}
	if len(toDelete) == 0 {
		return nil
	}

	started := time.Now()
	logger.Info("Draining Load Balancers",
		"cluster", spec.ID, "services", serviceNames(toDelete), "timeout", drainLoadBalancersTimeout)
	defer logWhileWaiting(ctx, logger, spec.ID, "load balancers to drain")()
	for _, svc := range toDelete {
		err := clientset.CoreV1().Services(svc.Namespace).Delete(ctx, svc.Name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting service %s/%s: %w", svc.Namespace, svc.Name, err)
		}
	}

	deadline := time.Now().Add(drainLoadBalancersTimeout)
	for {
		var remaining []corev1.Service
		for _, svc := range toDelete {
			_, err := clientset.CoreV1().Services(svc.Namespace).Get(ctx, svc.Name, metav1.GetOptions{})
			switch {
			case err == nil:
				remaining = append(remaining, svc)
			case apierrors.IsNotFound(err):
			default:
				return fmt.Errorf("checking service %s/%s: %w", svc.Namespace, svc.Name, err)
			}
		}
		if len(remaining) == 0 {
			logger.Info("Drained Load Balancers", "cluster", spec.ID, "took", time.Since(started))
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("load balancers still present after %s: %s",
				drainLoadBalancersTimeout, strings.Join(serviceNames(remaining), ", "))
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("draining load balancers: %w", ctx.Err())
		case <-time.After(drainLoadBalancersPollInterval):
		}
	}
}

// serviceNames renders services as namespace/name for a log attribute.
func serviceNames(services []corev1.Service) []string {
	names := make([]string, len(services))
	for i, svc := range services {
		names[i] = svc.Namespace + "/" + svc.Name
	}
	return names
}

// argoCDControllerSelector matches the argo-cd chart's application
// controller, whatever the release's fullname works out to.
const argoCDControllerSelector = "app.kubernetes.io/component=application-controller"

// stopArgoCDSync scales Argo CD's application controller to zero, so nothing
// recreates the Services drainLoadBalancers is about to delete. A cluster
// without Argo CD (never installed, or already gone) has nothing to stop.
func stopArgoCDSync(ctx context.Context, clientset kubernetes.Interface, spec core.ClusterSpec, logger *slog.Logger) {
	statefulSets := clientset.AppsV1().StatefulSets(argocd.Namespace)
	list, err := statefulSets.List(ctx, metav1.ListOptions{LabelSelector: argoCDControllerSelector})
	if err != nil {
		// Not fatal here: if the API server is unreachable, listing Services
		// fails next and stops the teardown.
		logger.Debug("Skipped Stopping Argo CD Sync",
			"cluster", spec.ID, "reason", "could not list application controllers", "error", err)
		return
	}

	for i := range list.Items {
		sts := &list.Items[i]
		if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 0 {
			continue
		}
		sts.Spec.Replicas = new(int32)
		if _, err := statefulSets.Update(ctx, sts, metav1.UpdateOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			// Draining anyway beats wedging delete: at worst a recreated
			// load balancer outlives the drain, as it did before this existed.
			logger.Warn("Could Not Stop Argo CD Sync",
				"cluster", spec.ID, "controller", sts.Name, "error", err)
			continue
		}
		logger.Info("Stopped Argo CD Sync", "cluster", spec.ID, "controller", sts.Name)
	}
}

// createClusterStep resolves the cluster's network, requests the cluster,
// waits for it to become active, then reconciles node pools.
//
// Waiting here rather than returning early is deliberate: the phase is only
// recorded once the cluster is genuinely usable, so a resumed run never
// believes a still-creating cluster is finished.
func createClusterStep(
	cloud Cloud, logger *slog.Logger,
) func(context.Context, core.ClusterSpec, registry.Record) error {
	return func(ctx context.Context, spec core.ClusterSpec, _ registry.Record) error {
		if cloud.Network != nil {
			stopWaiting := logWhileWaiting(ctx, logger, spec.ID, "network")
			result, err := cloud.Network.EnsureNetwork(ctx, spec)
			stopWaiting()
			if err != nil {
				return fmt.Errorf("ensuring network for %s: %w", spec.ID, err)
			}
			// spec is this closure's own local copy, safe to mutate: everything
			// below, including Cluster.Create, must see the resolved subnets.
			spec.Subnets = result.SubnetIDs
			if result.Change.Changed {
				logger.Info("Provisioned Network", "cluster", spec.ID, "changes", result.Change.Details)
			}
		}

		if spec.Access == core.AccessPublic && len(spec.AuthorizedCIDRs) == 0 {
			logger.Warn("API Server Open To The Internet", "cluster", spec.ID,
				"reason", "no authorized CIDRs given", "next", "rerun with --authorized-cidrs to restrict it")
		}
		if err := withHeartbeat(ctx, logger, spec.ID, "cluster request", func() error {
			return cloud.Cluster.Create(ctx, spec)
		}); err != nil {
			return fmt.Errorf("requesting cluster %s: %w", spec.ID, err)
		}

		logger.Info("Waiting For Control Plane", "cluster", spec.ID, "note", "usually takes 10-20 minutes")
		started := time.Now()
		stopWaiting := logWhileWaiting(ctx, logger, spec.ID, "control plane")
		_, err := provisioner.WaitUntilActive(ctx, cloud.Cluster, spec, waitOptions(cloud, logger))
		stopWaiting()
		if err != nil {
			return fmt.Errorf("waiting for cluster %s: %w", spec.ID, err)
		}
		logger.Info("Control Plane Active", "cluster", spec.ID, "took", time.Since(started))

		// Node pools are attached after the control plane is active, so this
		// reconcile is what actually creates them on a first run.
		stopWaiting = logWhileWaiting(ctx, logger, spec.ID, "node pools and cluster add-ons")
		change, err := cloud.Cluster.Reconcile(ctx, spec)
		stopWaiting()
		if err != nil {
			return fmt.Errorf("reconciling cluster %s: %w", spec.ID, err)
		}
		if change.Changed {
			logger.Info("Reconciled Cluster", "cluster", spec.ID, "changes", change.Details)
		}

		return nil
	}
}

// waitOptions is cloud.Wait logging through logger. Unset, the poll failures
// it rides out would go to slog.Default(), outside --log-format and --log-level.
func waitOptions(cloud Cloud, logger *slog.Logger) provisioner.WaitOptions {
	opts := cloud.Wait
	if opts.Logger == nil {
		opts.Logger = logger
	}
	return opts
}

// withHeartbeat runs fn, which may block for minutes, under logWhileWaiting.
// A call that returns within waitingLogInterval logs nothing.
func withHeartbeat(
	ctx context.Context, logger *slog.Logger, cluster core.ClusterID, what string, fn func() error,
) error {
	defer logWhileWaiting(ctx, logger, cluster, what)()
	return fn()
}

// waitingLogInterval is how often a long wait says it is still going. A
// control plane takes 10-20 minutes; without this the log sits on one
// "Waiting" line for all of it, indistinguishable from a hang.
var waitingLogInterval = time.Minute

// logWhileWaiting logs "Still Waiting" every waitingLogInterval, with the
// time elapsed, until the returned stop is called or ctx ends. stop waits for
// the logging goroutine to exit, so no line lands after the wait's own
// outcome.
func logWhileWaiting(ctx context.Context, logger *slog.Logger, cluster core.ClusterID, what string) (stop func()) {
	started := time.Now()
	done := make(chan struct{})
	exited := make(chan struct{})

	go func() {
		defer close(exited)
		ticker := time.NewTicker(waitingLogInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				logger.Info("Still Waiting", "cluster", cluster, "for", what,
					"elapsed", time.Since(started).Round(time.Second))
			}
		}
	}()

	return func() {
		close(done)
		<-exited
	}
}
