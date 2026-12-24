package repo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v75/github"
	"golang.org/x/sync/errgroup"

	"github.com/GitOpsHub/kubespin/internal/argocd"
	"github.com/GitOpsHub/kubespin/internal/core"
)

// Checkout is a snapshot of a cluster repo's tracked files, read through the
// GitHub Contents API rather than a literal git clone: this package only ever
// needs cluster.yaml, addons.yaml, and .state.yaml, not the repository's full
// history or working tree.
type Checkout struct {
	spec   core.ClusterSpec
	branch string
	// baseCommitSHA is the branch tip Checkout was read from. Push builds its
	// new commit on top of it, and UpdateRef fails (rather than silently
	// discarding a concurrent change) if the branch has moved since.
	baseCommitSHA string
	files         map[string][]byte // path -> content, only for files that exist
}

// File returns a tracked file's content, and whether it exists.
func (c *Checkout) File(path string) ([]byte, bool) {
	content, ok := c.files[path]
	return content, ok
}

// Provisioner manages a cluster's GitHub repository.
type Provisioner interface {
	// Exists reports whether the cluster's repository has been created.
	Exists(ctx context.Context, spec core.ClusterSpec) (bool, error)

	// Create creates the repository, protects its default branch, and seeds a
	// CODEOWNERS file. It is idempotent: creating an existing repo is a no-op.
	// Branch protection is best-effort — an account plan that does not offer
	// it on private repositories leaves the branch unprotected with a warning
	// rather than failing.
	Create(ctx context.Context, spec core.ClusterSpec) error

	// Clone reads the repository's tracked files off its default branch.
	Clone(ctx context.Context, spec core.ClusterSpec) (*Checkout, error)

	// Push commits every file in files that differs from what checkout read,
	// as one atomic commit, and updates the default branch to point at it. It
	// reports whether it made a commit: a files argument that already matches
	// checkout is a no-op, which is what makes a no-change `apply` produce
	// zero commits.
	Push(ctx context.Context, checkout *Checkout, files map[string][]byte, message string) (bool, error)

	// Delete deletes the repository. Used by teardown: a decommissioned
	// cluster leaves nothing behind, so its cluster ID — and the repository
	// name derived from it — can be used again. This destroys the
	// repository's history irrecoverably; GitHub offers no undo beyond its
	// own short restore window.
	//
	// It is idempotent — deleting an absent repository is a no-op — so a
	// retried teardown converges rather than failing.
	Delete(ctx context.Context, spec core.ClusterSpec) error

	// RepoURL returns the repository's clone URL — what the app-of-apps root
	// Application (internal/argocd.RenderRootApplication) points Argo CD's own
	// repo-server at, so it must be a URL Argo CD's repo-server can clone, not
	// merely an identifier.
	RepoURL(ctx context.Context, spec core.ClusterSpec) (string, error)

	// Credentials returns the username/password pair Argo CD's repo-server
	// should authenticate to the cluster's repository with. The repository is
	// always created private (see Create), so without registering these as a
	// repository-credential Secret alongside the root Application, Argo CD's
	// very first reconcile fails with "authentication required" and never
	// discovers a single addon.
	Credentials() (username, password string)
}

// githubProvisioner is the real Provisioner, backed by GitHub's REST and
// Git Data APIs.
type githubProvisioner struct {
	c      *Clients
	logger *slog.Logger
}

// Option configures a Provisioner.
type Option func(*githubProvisioner)

// WithLogger sets the logger. Without it, a provisioner logs to
// slog.Default().
func WithLogger(logger *slog.Logger) Option {
	return func(p *githubProvisioner) {
		if logger != nil {
			p.logger = logger
		}
	}
}

// NewProvisioner builds a Provisioner over the given clients.
func NewProvisioner(c *Clients, opts ...Option) Provisioner {
	p := &githubProvisioner{c: c, logger: slog.Default()}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

var (
	_ Provisioner = (*githubProvisioner)(nil)
	_ Provisioner = (*Memory)(nil)
)

// Exists reports whether the cluster's repository has been created.
func (p *githubProvisioner) Exists(ctx context.Context, spec core.ClusterSpec) (bool, error) {
	n := names{spec}

	_, resp, err := p.c.repo.Get(ctx, p.c.org, n.repoName())
	if err != nil {
		if notFound(resp) {
			return false, nil
		}
		return false, fmt.Errorf("checking whether %s exists: %w", n.repoName(), err)
	}
	return true, nil
}

// Create creates the repository, protects its default branch (requiring
// CODEOWNERS review), and seeds CODEOWNERS. It is idempotent: an existing
// repository or an already-seeded CODEOWNERS file is left alone. Branch
// protection is best-effort: see protectBranch.
//
// AutoInit is deliberate: it gives the new repository an initial commit on
// its default branch, so Clone/Push have a ref to build on rather than
// needing a special case for a completely empty repository.
func (p *githubProvisioner) Create(ctx context.Context, spec core.ClusterSpec) error {
	n := names{spec}

	var branch string
	repository, resp, err := p.c.repo.Get(ctx, p.c.org, n.repoName())
	switch {
	case err == nil:
		branch = repository.GetDefaultBranch()
		p.logger.Info("Repository Already Exists",
			"cluster", spec.ID, "repo", n.repoName(), "branch", branch)
	case notFound(resp):
		created, _, err := p.c.repo.Create(ctx, p.c.org, &github.Repository{
			Name:     github.Ptr(n.repoName()),
			Private:  github.Ptr(true),
			AutoInit: github.Ptr(true),
			Description: github.Ptr(fmt.Sprintf(
				"kubespin-managed cluster repository for %s", spec.ID)),
		})
		if err != nil {
			return fmt.Errorf("creating repository %s: %w", n.repoName(), err)
		}
		branch = created.GetDefaultBranch()
		p.logger.Info("Created Repository",
			"cluster", spec.ID, "repo", n.repoName(), "branch", branch)
	default:
		return fmt.Errorf("reading repository %s: %w", n.repoName(), err)
	}

	if err := p.protectBranch(ctx, n, branch); err != nil {
		return err
	}
	return p.seedCodeowners(ctx, spec, branch)
}

// protectBranch requires a CODEOWNERS-reviewed pull request for every change
// to branch, except from admins. kubespin itself commits straight to branch
// (seed, addon and app-of-apps reconciles all go through Push → UpdateRef)
// with the operator's org-admin token, so enforcing the rule on admins too
// made GitHub refuse every one of those pushes ("Protected branch update
// failed") on any plan that offers protection at all.
func (p *githubProvisioner) protectBranch(ctx context.Context, n names, branch string) error {
	_, _, err := p.c.repo.UpdateBranchProtection(ctx, p.c.org, n.repoName(), branch, &github.ProtectionRequest{
		RequiredPullRequestReviews: &github.PullRequestReviewsEnforcementRequest{
			RequireCodeOwnerReviews:      true,
			RequiredApprovingReviewCount: 1,
		},
		EnforceAdmins: false,
	})
	switch {
	case err == nil:
		return nil
	case planLacksBranchProtection(err):
		// The account's plan does not offer branch protection on a private
		// repository. That is an account fact, not a kubespin misconfiguration
		// or a transient failure, and retrying or failing the whole apply over
		// it would leave the cluster half-provisioned for something no retry
		// can fix. Converge without protection and say so loudly instead.
		p.logger.Warn("Branch Protection Unavailable",
			"cluster", n.spec.ID, "repo", n.repoName(), "branch", branch, "reason", "not supported on this GitHub plan; repository left unprotected", "error", err)
		return nil
	default:
		return fmt.Errorf("protecting %s branch %s: %w", n.repoName(), branch, err)
	}
}

// planLacksBranchProtection reports whether GitHub refused branch protection
// because of the account's plan rather than the request. github.com answers
// 403 "Upgrade to GitHub Pro or make this repository public to enable this
// feature." for a private repo on a free plan. The message match is
// deliberate: a 403 from a token missing admin scope is a real
// misconfiguration and must still fail.
func planLacksBranchProtection(err error) bool {
	var errResp *github.ErrorResponse
	if !errors.As(err, &errResp) {
		return false
	}
	if errResp.Response == nil || errResp.Response.StatusCode != http.StatusForbidden {
		return false
	}
	return strings.Contains(errResp.Message, "Upgrade to GitHub")
}

// pushRetryBackoff is the base delay between Push's retry attempts on a
// non-fast-forward ref update; see pushRetries.
const pushRetryBackoff = 300 * time.Millisecond

// notFastForward reports whether err is GitHub's 422 for a ref update whose
// parent no longer matches the branch tip — the signature of the read-after-
// write race pushRetries exists to absorb, as distinct from any other 422
// (a genuinely malformed request, which retrying would just repeat).
func notFastForward(err error) bool {
	var errResp *github.ErrorResponse
	if !errors.As(err, &errResp) {
		return false
	}
	if errResp.Response == nil || errResp.Response.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	return strings.Contains(errResp.Message, "not a fast forward")
}

// seedCodeowners writes CODEOWNERS directly through the Contents-backed
// Checkout/Push path rather than a special-cased call, so it goes through the
// same atomic-commit machinery as every other file this package writes.
func (p *githubProvisioner) seedCodeowners(ctx context.Context, spec core.ClusterSpec, branch string) error {
	checkout, err := p.cloneBranch(ctx, spec, branch)
	if err != nil {
		return err
	}
	if _, ok := checkout.File("CODEOWNERS"); ok {
		return nil
	}

	_, err = p.Push(ctx, checkout,
		map[string][]byte{"CODEOWNERS": []byte("* " + codeownersTeam + "\n")},
		"kubespin: seed CODEOWNERS")
	return err
}

// Clone reads cluster.yaml, addons.yaml, and .state.yaml off the repository's
// default branch.
func (p *githubProvisioner) Clone(ctx context.Context, spec core.ClusterSpec) (*Checkout, error) {
	n := names{spec}

	repository, _, err := p.c.repo.Get(ctx, p.c.org, n.repoName())
	if err != nil {
		return nil, fmt.Errorf("reading repository %s: %w", n.repoName(), err)
	}
	return p.cloneBranch(ctx, spec, repository.GetDefaultBranch())
}

// RepoURL returns the repository's HTTPS clone URL.
func (p *githubProvisioner) RepoURL(ctx context.Context, spec core.ClusterSpec) (string, error) {
	n := names{spec}

	repository, _, err := p.c.repo.Get(ctx, p.c.org, n.repoName())
	if err != nil {
		return "", fmt.Errorf("reading repository %s: %w", n.repoName(), err)
	}
	return repository.GetCloneURL(), nil
}

// Credentials returns the token this provisioner already authenticates to
// GitHub's API with. GitHub accepts any non-empty username alongside a token
// over HTTPS git auth, so "x-access-token" (matching what a GitHub App
// installation token would use) is as good as any other placeholder.
func (p *githubProvisioner) Credentials() (username, password string) {
	return "x-access-token", p.c.token
}

func (p *githubProvisioner) cloneBranch(ctx context.Context, spec core.ClusterSpec, branch string) (*Checkout, error) {
	n := names{spec}

	ref, _, err := p.c.git.GetRef(ctx, p.c.org, n.repoName(), "heads/"+branch)
	if err != nil {
		return nil, fmt.Errorf("reading %s branch %s: %w", n.repoName(), branch, err)
	}

	checkout := &Checkout{
		spec: spec, branch: branch,
		baseCommitSHA: ref.GetObject().GetSHA(),
		files:         map[string][]byte{},
	}

	var (
		mu       sync.Mutex
		appPaths []string
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)

	fetchInto := func(group *errgroup.Group, groupCtx context.Context, path string) {
		group.Go(func() error {
			data, ok, err := p.fetchFileContent(groupCtx, n, branch, path)
			if err != nil || !ok {
				return err
			}
			mu.Lock()
			checkout.files[path] = data
			mu.Unlock()
			return nil
		})
	}

	for _, path := range []string{ClusterFile, AddonsFile, StateFile, RootApplicationFile, "CODEOWNERS"} {
		fetchInto(g, gctx, path)
	}
	g.Go(func() error {
		paths, err := p.listAppsDir(gctx, n, branch)
		if err != nil {
			return err
		}
		appPaths = paths
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("cloning %s: %w", n.repoName(), err)
	}

	if len(appPaths) > 0 {
		g2, gctx2 := errgroup.WithContext(ctx)
		g2.SetLimit(8)
		for _, path := range appPaths {
			fetchInto(g2, gctx2, path)
		}
		if err := g2.Wait(); err != nil {
			return nil, fmt.Errorf("cloning %s apps: %w", n.repoName(), err)
		}
	}

	return checkout, nil
}

func (p *githubProvisioner) fetchFileContent(ctx context.Context, n names, branch, path string) ([]byte, bool, error) {
	content, _, resp, err := p.c.repo.GetContents(ctx, p.c.org, n.repoName(), path,
		&github.RepositoryContentGetOptions{Ref: branch})
	if err != nil {
		if notFound(resp) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading %s from %s: %w", path, n.repoName(), err)
	}
	decoded, err := content.GetContent()
	if err != nil {
		return nil, false, fmt.Errorf("decoding %s from %s: %w", path, n.repoName(), err)
	}
	return []byte(decoded), true, nil
}

// listAppsDir lists the app-of-apps directory's current files, so cloneBranch
// can track them in Checkout the same way it tracks the three fixed files
// above. Without this, every addon Application under argocd.AppsDir would
// look "new" on every Push — checkout would never have seen it — and a
// no-change apply would recommit the whole directory instead of making no
// commit at all.
func (p *githubProvisioner) listAppsDir(ctx context.Context, n names, branch string) ([]string, error) {
	_, dirContents, resp, err := p.c.repo.GetContents(ctx, p.c.org, n.repoName(), argocd.AppsDir,
		&github.RepositoryContentGetOptions{Ref: branch})
	if err != nil {
		if notFound(resp) {
			// No apps/ directory yet — the first apply that installs Argo CD
			// creates it.
			return nil, nil
		}
		return nil, fmt.Errorf("listing %s in %s: %w", argocd.AppsDir, n.repoName(), err)
	}

	paths := make([]string, 0, len(dirContents))
	for _, entry := range dirContents {
		if entry.GetType() == "file" {
			paths = append(paths, entry.GetPath())
		}
	}
	return paths, nil
}

// pushRetries bounds how many times Push retries a non-fast-forward ref
// update before giving up. GitHub's Contents/Git Data APIs are eventually
// consistent: a ref read immediately after a write can still return the
// pre-write SHA, so a Push that follows hot on another Push's heels (e.g.
// seeding CODEOWNERS then cluster.yaml/addons.yaml in the same apply run)
// can compute a commit against an already-stale parent. Re-reading the ref
// and rebuilding the commit on top of it is the fix; a fixed cap keeps a
// genuinely concurrent writer (a human pushing to the same branch) from
// retrying forever.
const pushRetries = 4

// Push commits every file in files that differs from checkout, as one atomic
// commit, and advances the default branch to point at it.
//
// A files argument that already matches checkout makes no API calls beyond
// the diff itself: that is what makes a no-change `apply` produce zero
// commits, the invariant Milestone 3's acceptance criteria is built on.
func (p *githubProvisioner) Push(
	ctx context.Context, checkout *Checkout, files map[string][]byte, message string,
) (bool, error) {
	n := names{checkout.spec}

	entries := changedEntries(checkout, files)
	if len(entries) == 0 {
		return false, nil
	}

	var commitSHA string
	for attempt := 1; ; attempt++ {
		baseCommit, _, err := p.c.git.GetCommit(ctx, p.c.org, n.repoName(), checkout.baseCommitSHA)
		if err != nil {
			return false, fmt.Errorf("reading base commit for %s: %w", n.repoName(), err)
		}

		tree, _, err := p.c.git.CreateTree(ctx, p.c.org, n.repoName(), baseCommit.GetTree().GetSHA(), entries)
		if err != nil {
			return false, fmt.Errorf("building tree for %s: %w", n.repoName(), err)
		}

		commit, _, err := p.c.git.CreateCommit(ctx, p.c.org, n.repoName(), github.Commit{
			Message: github.Ptr(message),
			Tree:    tree,
			Parents: []*github.Commit{{SHA: github.Ptr(checkout.baseCommitSHA)}},
		}, nil)
		if err != nil {
			return false, fmt.Errorf("committing to %s: %w", n.repoName(), err)
		}

		_, _, err = p.c.git.UpdateRef(ctx, p.c.org, n.repoName(), "heads/"+checkout.branch,
			github.UpdateRef{SHA: commit.GetSHA()})
		if err == nil {
			commitSHA = commit.GetSHA()
			break
		}
		if !notFastForward(err) || attempt >= pushRetries {
			return false, fmt.Errorf("advancing %s branch %s: %w", n.repoName(), checkout.branch, err)
		}

		p.logger.Warn("Branch Advanced, Retrying Push",
			"cluster", checkout.spec.ID, "repo", n.repoName(), "branch", checkout.branch, "attempt", attempt)
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("waiting to retry push to %s: %w", n.repoName(), ctx.Err())
		case <-time.After(pushRetryBackoff * time.Duration(attempt)):
		}

		ref, _, err := p.c.git.GetRef(ctx, p.c.org, n.repoName(), "heads/"+checkout.branch)
		if err != nil {
			return false, fmt.Errorf("re-reading %s branch %s: %w", n.repoName(), checkout.branch, err)
		}
		checkout.baseCommitSHA = ref.GetObject().GetSHA()
	}

	p.logger.Info("Pushed Commit",
		"cluster", checkout.spec.ID, "repo", n.repoName(), "branch", checkout.branch,
		"commit", commitSHA, "files", len(entries), "message", message)

	checkout.baseCommitSHA = commitSHA
	for path, content := range files {
		if content == nil {
			delete(checkout.files, path)
		} else {
			checkout.files[path] = content
		}
	}
	return true, nil
}

// Delete deletes the repository, or converges silently if it was never
// created — the same "already gone" tolerance every other Create/Delete-shaped
// method in this codebase gives a retried run.
//
// Deliberately destructive: teardown removes the cluster's repository outright
// so that nothing is left holding the name, and the cluster ID can be applied
// again. The token this runs with therefore needs delete_repo scope; without
// it GitHub answers 403 and this reports that rather than pretending to have
// converged.
func (p *githubProvisioner) Delete(ctx context.Context, spec core.ClusterSpec) error {
	n := names{spec}

	resp, err := p.c.repo.Delete(ctx, p.c.org, n.repoName())
	if err != nil {
		if notFound(resp) {
			return nil
		}
		return fmt.Errorf("deleting repository %s: %w", n.repoName(), err)
	}

	p.logger.Info("Deleted Repository", "cluster", spec.ID, "repo", n.repoName())
	return nil
}

// changedEntries returns tree entries for exactly the files that differ from
// checkout, so an unchanged file is never rewritten into the commit. A nil
// content indicates the file should be deleted from the Git tree.
func changedEntries(checkout *Checkout, files map[string][]byte) []*github.TreeEntry {
	var entries []*github.TreeEntry
	for path, content := range files {
		if content == nil {
			if _, ok := checkout.File(path); ok {
				entries = append(entries, &github.TreeEntry{
					Path: github.Ptr(path),
					Mode: github.Ptr("100644"),
					Type: github.Ptr("blob"),
					SHA:  nil,
				})
			}
			continue
		}
		if existing, ok := checkout.File(path); ok && string(existing) == string(content) {
			continue
		}
		entries = append(entries, &github.TreeEntry{
			Path:    github.Ptr(path),
			Mode:    github.Ptr("100644"),
			Type:    github.Ptr("blob"),
			Content: github.Ptr(string(content)),
		})
	}
	return entries
}
