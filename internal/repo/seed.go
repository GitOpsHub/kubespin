package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"go.yaml.in/yaml/v3"

	"github.com/GitOpsHub/kubespin/internal/core"
)

// state is the .state.yaml contract: the last-applied hashes used for
// idempotent diffing. Not user-authored.
//
// Infra drift is still detected by ClusterProvisioner.Reconcile diffing the
// spec directly against live cloud state (M2) and converged through cloud SDK
// calls, never through git. ClusterHash only keeps cluster.yaml, the
// repository's record of desired infra, current: without it an infra-only
// change (a node pool resize, an access-mode switch) never reached the
// repository at all, since cluster.yaml was only rewritten alongside an
// addons.yaml change.
type state struct {
	AddonsHash  string `yaml:"addonsHash"`
	ClusterHash string `yaml:"clusterHash,omitempty"`
	// AppsHash is the app-of-apps addon Applications' combined hash (M5),
	// separate from AddonsHash because the two are reconciled independently:
	// an addons.yaml change and an Argo CD Application manifest change don't
	// happen on the same schedule, and each function that writes this struct
	// must not clobber the other's field — see loadState.
	AppsHash string `yaml:"appsHash,omitempty"`
}

// loadState reads checkout's current .state.yaml, or a zero state if it has
// none yet (a first apply). Every writer of StateFile reads through this
// first and only overwrites its own field, so ReconcileAddons and
// ReconcileAppOfApps can run independently without erasing each other's hash.
func loadState(checkout *Checkout) (state, error) {
	current, ok := checkout.File(StateFile)
	if !ok {
		return state{}, nil
	}
	var s state
	if err := yaml.Unmarshal(current, &s); err != nil {
		return state{}, fmt.Errorf("parsing %s: %w", StateFile, err)
	}
	return s, nil
}

// Render produces the desired cluster.yaml and addons.yaml content for spec
// and its resolved profile.
func Render(spec core.ClusterSpec, profile core.Profile) (clusterYAML, addonsYAML []byte, err error) {
	clusterYAML, err = yaml.Marshal(spec)
	if err != nil {
		return nil, nil, fmt.Errorf("rendering %s: %w", ClusterFile, err)
	}

	addonsYAML, err = yaml.Marshal(struct {
		Addons []core.AddonRef `yaml:"addons"`
	}{Addons: profile.Addons})
	if err != nil {
		return nil, nil, fmt.Errorf("rendering %s: %w", AddonsFile, err)
	}

	return clusterYAML, addonsYAML, nil
}

func hashAddons(addonsYAML []byte) string {
	sum := sha256.Sum256(addonsYAML)
	return hex.EncodeToString(sum[:])
}

// hashCluster hashes cluster.yaml the same way hashAddons hashes addons.yaml.
func hashCluster(clusterYAML []byte) string {
	return hashAddons(clusterYAML)
}

// Seed creates and seeds a cluster's repository on its first apply: create
// (idempotent) then one initial commit of cluster.yaml, addons.yaml, and
// .state.yaml.
//
// It is itself idempotent — a repository that is already seeded (its
// addons.yaml already matches) is left alone — so a resumed run that reaches
// this step again does not create a second commit.
func Seed(ctx context.Context, rp Provisioner, spec core.ClusterSpec, profile core.Profile) error {
	if err := rp.Create(ctx, spec); err != nil {
		return fmt.Errorf("creating repository for %s: %w", spec.ID, err)
	}

	_, err := reconcile(ctx, rp, spec, profile, "kubespin: seed cluster.yaml and addons.yaml")
	return err
}

// ReconcileAddons brings a cluster's cluster.yaml and addons.yaml in line
// with its spec and resolved profile.
//
// It reports whether it made a commit. `apply` proves it made no git commits
// when nothing differs, which is why this hashes both files against
// .state.yaml rather than relying on the caller to have diffed beforehand.
func ReconcileAddons(ctx context.Context, rp Provisioner, spec core.ClusterSpec, profile core.Profile) (bool, error) {
	return reconcile(ctx, rp, spec, profile, "kubespin: update cluster.yaml and addons.yaml")
}

func reconcile(
	ctx context.Context, rp Provisioner, spec core.ClusterSpec, profile core.Profile, message string,
) (bool, error) {
	checkout, err := rp.Clone(ctx, spec)
	if err != nil {
		return false, fmt.Errorf("reading repository for %s: %w", spec.ID, err)
	}
	return reconcileWithCheckout(ctx, rp, checkout, spec, profile, message)
}

func reconcileWithCheckout(
	ctx context.Context, rp Provisioner, checkout *Checkout, spec core.ClusterSpec, profile core.Profile, message string,
) (bool, error) {
	clusterYAML, addonsYAML, err := Render(spec, profile)
	if err != nil {
		return false, err
	}
	desiredHash := hashAddons(addonsYAML)
	desiredClusterHash := hashCluster(clusterYAML)

	currentState, err := loadState(checkout)
	if err != nil {
		return false, fmt.Errorf("%s: %w", spec.ID, err)
	}
	if currentState.AddonsHash == desiredHash && currentState.ClusterHash == desiredClusterHash {
		return false, nil
	}
	currentState.AddonsHash = desiredHash
	currentState.ClusterHash = desiredClusterHash

	stateYAML, err := yaml.Marshal(currentState)
	if err != nil {
		return false, fmt.Errorf("rendering %s: %w", StateFile, err)
	}

	committed, err := rp.Push(ctx, checkout, map[string][]byte{
		ClusterFile: clusterYAML,
		AddonsFile:  addonsYAML,
		StateFile:   stateYAML,
	}, message)
	if err != nil {
		return false, fmt.Errorf("pushing %s: %w", spec.ID, err)
	}
	return committed, nil
}
