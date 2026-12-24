/*
Copyright 2024 Nokia.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/henderiw/logger/log"
	sdcerrors "github.com/sdcio/config-server/pkg/errors"
	"github.com/sdcio/config-server/pkg/git/auth"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

type GoGit struct {
	gitRepo            GitRepo
	r                  *gogit.Repository
	credentialResolver auth.CredentialResolver
	secret             types.NamespacedName
	// credential contains the information needed to authenticate against
	// a git repository.
	credential auth.Credential
	ProxyURL   *url.URL
}

// make sure GoGit satisfies the Git interface.
var _ Git = (*GoGit)(nil)

func NewGoGit(gitRepo GitRepo, secret types.NamespacedName, credentialResolver auth.CredentialResolver) *GoGit {
	return &GoGit{
		gitRepo:            gitRepo,
		credentialResolver: credentialResolver,
		secret:             secret,
	}
}

func (g *GoGit) SetProxy(p string) error {
	var err error
	g.ProxyURL, err = url.Parse(p)
	if err != nil {
		return err
	}
	return nil
}

// installProxy installs a proxying http(s) transport when ProxyURL is set,
// as per https://github.com/go-git/go-git/blob/master/_examples/custom_http/main.go
func (g *GoGit) installProxy() {
	if g.ProxyURL == nil {
		return
	}
	customClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(g.ProxyURL),
		},
	}
	client.InstallProtocol("https", githttp.NewClient(customClient))
	client.InstallProtocol("http", githttp.NewClient(customClient))
}

// RemoteReference returns the commit hash the configured branch or tag
// currently points to on the remote, without cloning or fetching
// (the equivalent of git ls-remote). For an annotated tag the peeled
// commit is returned, so the result is comparable with CurrentReference
// after a checkout.
func (g *GoGit) RemoteReference(ctx context.Context) (string, error) {
	var want plumbing.ReferenceName
	switch {
	case g.gitRepo.GetBranch() != "":
		want = plumbing.NewBranchReferenceName(g.gitRepo.GetBranch())
	case g.gitRepo.GetTag() != "":
		want = plumbing.NewTagReferenceName(g.gitRepo.GetTag())
	default:
		return "", fmt.Errorf("cannot resolve remote reference for %q: no branch or tag set", g.gitRepo.GetName())
	}

	g.installProxy()
	rem := gogit.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "origin",
		URLs: []string{g.gitRepo.GetCloneURL().String()},
	})

	var refs []*plumbing.Reference
	if err := g.doGitWithAuth(ctx, func(auth transport.AuthMethod) error {
		var err error
		refs, err = rem.ListContext(ctx, &gogit.ListOptions{
			Auth:          auth,
			PeelingOption: gogit.AppendPeeled,
		})
		return err
	}); err != nil {
		return "", err
	}

	peeled := plumbing.ReferenceName(want.String() + "^{}")
	var direct, commit string
	for _, ref := range refs {
		switch ref.Name() {
		case want:
			direct = ref.Hash().String()
		case peeled:
			commit = ref.Hash().String()
		}
	}
	if commit != "" {
		return commit, nil
	}
	if direct != "" {
		return direct, nil
	}
	return "", &sdcerrors.UnrecoverableError{Message: fmt.Sprintf("remote reference %q not found in %q", want, g.gitRepo.GetCloneURL().String())}
}

// Clone takes the given GitRepo reference and clones the repo
// with its internal implementation.
func (g *GoGit) Clone(ctx context.Context) error {
	log := log.FromContext(ctx)
	// if the directory is not present
	if s, err := os.Stat(g.gitRepo.GetLocalPath()); errors.Is(err, fs.ErrNotExist) {
		log.Info("cloning a new local repository")
		return g.cloneNonExisting(ctx)
	} else if s.IsDir() {
		log.Info("updating an existing local repository")
		return g.cloneExistingRepo(ctx)
	}
	return &sdcerrors.UnrecoverableError{Message: fmt.Sprintf("repo %q exists, but is a file", g.gitRepo.GetName())}
}

func (g *GoGit) getDefaultBranch(ctx context.Context) (string, error) {
	rem := gogit.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "origin",
		URLs: []string{g.gitRepo.GetCloneURL().String()},
	})

	// We can then use every Remote functions to retrieve wanted information
	var refs []*plumbing.Reference
	if err := g.doGitWithAuth(ctx, func(auth transport.AuthMethod) error {
		var err error
		refs, err = rem.List(&gogit.ListOptions{
			Auth: auth,
		})
		return err
	}); err != nil {
		return "", gitOpError("cannot get default branch", err)
	}

	for _, ref := range refs {
		if ref.Type() == plumbing.SymbolicReference && ref.Name() == plumbing.HEAD {
			return ref.Target().Short(), nil
		}
	}

	return "", &sdcerrors.UnrecoverableError{Message: fmt.Sprintf("unable to determine default branch for %q", g.gitRepo.GetCloneURL().String())}
}

func (g *GoGit) openRepo(_ context.Context) error {
	var err error

	// load the git repository
	g.r, err = gogit.PlainOpen(g.gitRepo.GetLocalPath())
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot open repo", WrappedError: err}
	}
	return nil
}

func (g *GoGit) cloneExistingRepo(ctx context.Context) error {
	var err error

	log := log.FromContext(ctx)
	log.Info("loading git", "repo", g.gitRepo.GetLocalPath())

	g.installProxy()

	// open the existing repo
	err = g.openRepo(ctx)
	if err != nil {
		return err
	}

	// loading remote
	remote, err := g.r.Remote("origin")
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot get remote from repo", WrappedError: err}
	}

	// checking that the configured remote equals the provided remote
	if remote.Config().URLs[0] != g.gitRepo.GetCloneURL().String() {
		return &sdcerrors.UnrecoverableError{Message: fmt.Sprintf("repository url of %q differs (%q) from the provided url (%q). stopping",
			g.gitRepo.GetName(), remote.Config().URLs[0], g.gitRepo.GetCloneURL().String())}
	}

	// We have a shallow clone - we cannot simply pull new changes. See:
	// https://stackoverflow.com/a/41081908 for a detailed explanation of how this works
	// We need to fetch and then reset && clean to update the repo contents - otherwise can be left with
	// 'object not found' error, presumably because there is no link between the two commits (due to shallow clone)

	// get the branch or tag or figure out the default branch main / master / sth. else.
	var refRemoteName plumbing.ReferenceName
	var refName plumbing.ReferenceName
	branch := g.gitRepo.GetBranch()
	tag := g.gitRepo.GetTag()
	if branch != "" {
		refName = plumbing.NewBranchReferenceName(branch)
		refRemoteName = plumbing.NewRemoteReferenceName("origin", branch)
	} else if tag != "" {
		refRemoteName = plumbing.NewTagReferenceName(tag)
		refName = plumbing.NewTagReferenceName(tag)
	} else {
		log.Debug("default branch not set. determining it")
		branch, err = g.getDefaultBranch(ctx)
		if err != nil {
			return err
		}
		refRemoteName = plumbing.NewRemoteReferenceName("origin", branch)
		refName = plumbing.NewBranchReferenceName(branch)
		log.Debug("default", "branch", branch)
	}
	refSpec := config.RefSpec(fmt.Sprintf("+%s:%s", refName, refRemoteName))

	log.Debug("fetching latest repo data")
	// execute the fetch
	err = g.doGitWithAuth(ctx, func(auth transport.AuthMethod) error {
		return g.r.FetchContext(ctx, &gogit.FetchOptions{
			Depth: 1,
			Auth:  auth,
			Force: true,
			Prune: true,
			RefSpecs: []config.RefSpec{
				refSpec,
			},
		})
	})
	switch {
	case errors.Is(err, gogit.NoErrAlreadyUpToDate):
		err = nil
	}
	if err != nil {
		return gitOpError("cannot perform fetch", err)
	}

	// get the worktree reference
	tree, err := g.r.Worktree()
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot get worktree", WrappedError: err}
	}

	revisionHash, err := g.r.ResolveRevision(plumbing.Revision(refRemoteName))
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: fmt.Sprintf("unable to resolve revision '%s'", refName), WrappedError: err}
	}
	err = tree.Reset(&gogit.ResetOptions{
		Mode:   gogit.HardReset,
		Commit: *revisionHash,
	})
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot perform hard reset on repository", WrappedError: err}
	}

	err = tree.Clean(&gogit.CleanOptions{Dir: true})
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot perform clean", WrappedError: err}
	}

	return nil
}

func (g *GoGit) FetchNonExistingBranch(ctx context.Context, branch string) error {
	// init the remote
	remote, err := g.r.Remote("origin")
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot get remote from repo", WrappedError: err}
	}

	// build the RefSpec, that wires the remote to the local branch
	localRef := plumbing.NewBranchReferenceName(branch)
	remoteRef := plumbing.NewRemoteReferenceName("origin", branch)
	refSpec := config.RefSpec(fmt.Sprintf("+%s:%s", localRef, remoteRef))

	// execute the fetch
	err = g.doGitWithAuth(ctx, func(auth transport.AuthMethod) error {
		return remote.Fetch(&gogit.FetchOptions{
			Depth:    1,
			RefSpecs: []config.RefSpec{refSpec},
			Auth:     auth,
		})
	})
	switch {
	case err == nil, errors.Is(err, gogit.NoErrAlreadyUpToDate):
	default:
		return gitOpError("cannot fetch repo for branch that does not exist", err)
	}

	// make sure the branch is also showing up in .git/config
	if err := g.r.CreateBranch(&config.Branch{
		Name:   branch,
		Remote: "origin",
		Merge:  localRef,
	}); err != nil {
		return &sdcerrors.UnrecoverableError{Message: "cannot create branch", WrappedError: err}
	}
	return nil
}

func (g *GoGit) cloneNonExisting(ctx context.Context) error {
	var err error
	g.installProxy()
	// init clone options
	co := &gogit.CloneOptions{
		Depth:        1,
		URL:          g.gitRepo.GetCloneURL().String(),
		SingleBranch: true,
	}

	// set branch reference if set
	if g.gitRepo.GetBranch() != "" {
		co.ReferenceName = plumbing.NewBranchReferenceName(g.gitRepo.GetBranch())
	} else if g.gitRepo.GetTag() != "" {
		co.ReferenceName = plumbing.NewTagReferenceName(g.gitRepo.GetTag())
	} else {
		branchName, err := g.getDefaultBranch(ctx)
		if err != nil {
			return err
		}
		co.ReferenceName = plumbing.NewBranchReferenceName(branchName)
	}

	// perform clone
	return g.doGitWithAuth(ctx, func(auth transport.AuthMethod) error {
		co.Auth = auth
		g.r, err = gogit.PlainClone(g.gitRepo.GetLocalPath(), false, co)
		return err
	})
}

type Git interface {
	// Clone takes the given GitRepo reference and clones the repo
	// with its internal implementation.
	Clone(ctx context.Context) error
}

// doGitWithAuth fetches auth information for git and provides it
// to the provided function which performs the operation against a git repo.
func (g *GoGit) doGitWithAuth(ctx context.Context, op func(transport.AuthMethod) error) error {
	log := log.FromContext(ctx)
	auth, err := g.getAuthMethod(ctx, false)
	if err != nil {
		return err
	}
	err = op(auth)
	if err == nil || !isAuthError(err) {
		// success, or a non-auth failure (network, server unavailable, ...)
		// that classifyGitError keeps retryable unless it is permanent.
		return classifyGitError(err)
	}

	log.Info("authentication failed, refreshing credentials and retrying")
	auth, err = g.getAuthMethod(ctx, true)
	if err != nil {
		return err
	}
	err = op(auth)
	if err != nil && isAuthError(err) {
		// The credentials in the secret are wrong. Retrying won't help until
		// the secret changes, and the secret watch requeues the owner then.
		return &sdcerrors.UnrecoverableError{Message: "authentication failed", WrappedError: err}
	}
	return classifyGitError(err)
}

// isAuthError reports whether err means the git server rejected the credentials.
func isAuthError(err error) bool {
	return errors.Is(err, transport.ErrAuthenticationRequired) ||
		errors.Is(err, transport.ErrAuthorizationFailed)
}

// classifyGitError marks git failures that cannot heal by retrying as
// unrecoverable and returns every other error unchanged, so the caller's
// reconciler retries it (e.g. git server unreachable while it is redeployed).
//
// What clears each unrecoverable case:
//   - ErrRepositoryNotFound: some servers (e.g. GitHub) answer this for a
//     private repo when the credentials are wrong, so a secret change heals it
//     through the secret watch.
//   - ErrEmptyRemoteRepository, ErrReferenceNotFound: nothing on our side. The
//     Schema spec (repo URL and ref) is immutable, so the Schema must be deleted
//     and recreated with a valid ref. Pushing the missing tag/branch later is
//     only picked up after a pod restart or an unrelated secret change.
func classifyGitError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, transport.ErrRepositoryNotFound),
		errors.Is(err, transport.ErrEmptyRemoteRepository),
		errors.Is(err, plumbing.ErrReferenceNotFound):
		return &sdcerrors.UnrecoverableError{Message: "git operation failed", WrappedError: err}
	default:
		return err
	}
}

// gitOpError adds context to an error returned by doGitWithAuth without
// changing its classification: unrecoverable stays unrecoverable and anything
// else stays retryable. Callers must not wrap these in UnrecoverableError
// themselves, otherwise transient failures park the owning resource.
func gitOpError(msg string, err error) error {
	var unrecoverable *sdcerrors.UnrecoverableError
	if errors.As(err, &unrecoverable) {
		return &sdcerrors.UnrecoverableError{Message: msg, WrappedError: err}
	}
	return fmt.Errorf("%s: %w", msg, err)
}

// getAuthMethod fetches the credentials for authenticating to git. It caches the
// credentials between calls and refresh credentials when the tokens have expired.
func (g *GoGit) getAuthMethod(ctx context.Context, forceRefresh bool) (transport.AuthMethod, error) {
	// If no secret is provided, we try without any auth.
	log := log.FromContext(ctx)
	// never log g.credential: it holds the username/password from the secret
	log.Debug("getAuthMethod", "secret", g.secret.String())
	if g.secret.Name == "" {
		return nil, nil
	}

	if g.credential == nil || !g.credential.Valid() || forceRefresh {
		cred, err := g.credentialResolver.ResolveCredential(ctx, g.secret)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				// The secret is not there (yet), e.g. it is synced by another
				// operator after the Schema was applied. Keep this retryable so
				// the owner recovers even if the secret watch event is missed.
				return nil, fmt.Errorf("credential secret %s not found: %w", g.secret.String(), err)
			}
			return nil, &sdcerrors.UnrecoverableError{Message: "cannot obtain credentials", WrappedError: err}
		}
		g.credential = cred
	}

	return g.credential.ToAuthMethod(), nil
}

func (g *GoGit) EnsureCommit(ctx context.Context, commitHash string) (string, error) {
	log := log.FromContext(ctx)

	// Clone repo if not present
	if err := g.Clone(ctx); err != nil {
		return "", err
	}

	// Check if commit exists
	if !g.commitExists(ctx, commitHash) {
		log.Info("Commit not found locally, fetching from remote")
		if err := g.fetchCommit(ctx, commitHash); err != nil {
			return "", err
		}
	}

	// Find the branch that contains the commit
	branch, err := g.checkCommitStatus(ctx, commitHash)
	if err != nil {
		return "", err
	}

	return branch, nil
}

func (g *GoGit) commitExists(_ context.Context, commitHash string) bool {
	_, err := g.r.CommitObject(plumbing.NewHash(commitHash))
	return err == nil
}

func (g *GoGit) fetchCommit(ctx context.Context, commitHash string) error {
	log := log.FromContext(ctx)
	log.Info("Fetching commit", "commit", commitHash)

	err := g.doGitWithAuth(ctx, func(auth transport.AuthMethod) error {
		return g.r.FetchContext(ctx, &gogit.FetchOptions{
			RefSpecs: []config.RefSpec{config.RefSpec("+refs/*:refs/*")}, // Fetch all refs
			Depth:    0,
			Auth:     auth,
			Force:    true,
			Prune:    true,
		})
	})
	if err != nil && !errors.Is(err, gogit.NoErrAlreadyUpToDate) {
		return gitOpError("failed to fetch commit", err)
	}

	if err := resetToRemoteHead(ctx, g.r, MainBranch.BranchInRemote()); err != nil {
		return fmt.Errorf("failed to reset to remote head: %v", err)
	}
	return nil
}

func (g *GoGit) checkCommitStatus(ctx context.Context, commitHash string) (string, error) {
	log := log.FromContext(ctx)

	log.Info("Searching for commit in branches", "commit", commitHash)

	// Convert commit hash to a plumbing.Hash
	commitObj, err := g.r.CommitObject(plumbing.NewHash(commitHash))
	if err != nil {
		return "", &sdcerrors.UnrecoverableError{Message: "Commit not found", WrappedError: err}
	}

	// Step 1: Get the main branch (default is "main")
	mainBranchName := "main"
	if detectedBranch, err := g.getDefaultBranch(ctx); err == nil {
		mainBranchName = detectedBranch
		log.Info("Detected main branch", "branch", mainBranchName)
	}

	// Step 2: Check if the commit is an ancestor of main
	mainRef := plumbing.NewBranchReferenceName(mainBranchName)
	mainHash, err := g.r.ResolveRevision(plumbing.Revision(mainRef))
	if err != nil {
		return "", fmt.Errorf("failed to resolve main branch: %w", err)
	}

	mainCommitObj, err := g.r.CommitObject(*mainHash) // Convert hash to commit
	if err != nil {
		return "", fmt.Errorf("failed to get commit object for main branch: %w", err)
	}

	// Check if the commit is already merged into main
	if isAncestor(commitObj, mainCommitObj) {
		log.Info("Commit is already merged into main", "commit", commitHash)
		return "merged", nil
	}

	// Step 3: Check if the commit exists in another branch (feature branch)
	iter, err := g.r.References()
	if err != nil {
		return "", fmt.Errorf("failed to list branches: %w", err)
	}
	defer iter.Close()

	var featureBranch string
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() == plumbing.HashReference && ref.Name().IsBranch() {
			branchName := ref.Name().Short()
			branchCommit, err := g.r.CommitObject(ref.Hash())
			if err != nil {
				return nil // Skip if the branch has issues
			}

			if isAncestor(commitObj, branchCommit) {
				featureBranch = branchName
				log.Info("Commit is in a feature branch", "commit", commitHash, "branch", branchName)
				return nil // Stop iteration once found
			}
		}
		return nil
	})
	if err != nil {
		log.Error("error", "err", err)
	}

	if featureBranch != "" {
		return fmt.Sprintf("pending merge in %s", featureBranch), nil
	}

	// If commit is not found in any branch
	log.Warn("Commit is not found in main or any feature branch", "commit", commitHash)
	return "detached", nil
}

func isAncestor(commit, branchCommit *object.Commit) bool {
	queue := []*object.Commit{branchCommit}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:] // Pop first element

		if current.Hash == commit.Hash {
			return true // Commit is found in branch history
		}

		// Add parents (ancestors) to the queue
		parentIter := current.Parents()
		_ = parentIter.ForEach(func(parent *object.Commit) error {
			queue = append(queue, parent)
			return nil
		})
	}

	return false
}

func (g *GoGit) CheckoutCommit(ctx context.Context, commitHash string) error {
	log := log.FromContext(ctx)

	if err := g.openRepo(ctx); err != nil {
		return err
	}

	// Ensure the commit exists
	if !g.commitExists(ctx, commitHash) {
		log.Info("Commit not found locally, fetching...")
		if err := g.fetchCommit(ctx, commitHash); err != nil {
			return err
		}
	}

	// Checkout the commit
	worktree, err := g.r.Worktree()
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "Failed to get worktree", WrappedError: err}
	}

	log.Info("Checking out commit", "hash", commitHash)
	err = worktree.Checkout(&gogit.CheckoutOptions{
		Hash: plumbing.NewHash(commitHash),
	})
	if err != nil {
		return &sdcerrors.UnrecoverableError{Message: "Failed to checkout commit", WrappedError: err}
	}

	return nil
}

func resetToRemoteHead(ctx context.Context, repo *gogit.Repository, branch plumbing.ReferenceName) error {
	log := log.FromContext(ctx)
	ref, err := repo.Reference(branch, true)
	if err != nil {
		log.Error("Failed to get reference", "branch", branch, "error", err)
		return fmt.Errorf("failed to get reference for branch %s: %v", branch, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		log.Error("Failed to get worktree", "error", err)
		return fmt.Errorf("cannot get worktree: %v", err)
	}
	err = wt.Reset(&gogit.ResetOptions{
		Mode:   gogit.HardReset,
		Commit: ref.Hash(),
	})
	if err != nil {
		log.Error("Failed to reset worktree", "ref", ref.Hash(), "error", err)
		return fmt.Errorf("cannot reset worktree: %v", err)
	}
	return nil
}

func (g *GoGit) CurrentReference() (string, error) {
	if g.r == nil {
		return "", fmt.Errorf("git repo instance is nil")
	}
	h, err := g.r.Head()
	if err != nil {
		return "", fmt.Errorf("could not get git HEAD: %w", err)
	}
	return h.Hash().String(), nil
}
