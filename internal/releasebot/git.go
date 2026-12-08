package releasebot

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/osrun"
)

type checkout struct{ config Config }

// withVerificationTree never changes the preparation checkout's HEAD, index or
// files. Only the temporary worktree created here is removed, including outputs
// left by failed verification commands.
func (g checkout) withVerificationTree(ctx context.Context, commit string, verify func(checkout) error) (err error) {
	root, err := os.MkdirTemp(g.config.StateDirectory, "verification-")
	if err != nil {
		return err
	}
	directory := filepath.Join(root, "checkout")
	defer func() {
		// Cancellation must not strand a registered worktree on every retry.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, statErr := os.Stat(filepath.Join(directory, ".git")); statErr == nil {
			if _, cleanupErr := g.git(cleanupCtx, "worktree", "remove", "--force", directory); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove verification tree: %w", cleanupErr))
				return
			}
		}
		err = errors.Join(err, os.RemoveAll(root))
	}()
	if _, err := g.git(ctx, "worktree", "add", "--detach", directory, commit); err != nil {
		return fmt.Errorf("create verification tree: %w", err)
	}
	tree := g
	tree.config.Directory = directory
	if _, err := tree.git(ctx, "submodule", "update", "--init", "--recursive"); err != nil {
		return fmt.Errorf("initialize verification submodules: %w", err)
	}
	return verify(tree)
}

func (g checkout) checkVerificationTree(ctx context.Context, commit string) error {
	head, err := g.resolve(ctx, "HEAD")
	if err != nil {
		return err
	}
	if head != commit {
		return errors.New("verification tree changed from the released commit")
	}
	status, err := g.git(ctx, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("verification tree must remain clean at the released commit")
	}
	return nil
}

func (g checkout) git(ctx context.Context, args ...string) (string, error) {
	return osrun.Run(ctx, g.config.Directory, map[string]string{"GIT_TERMINAL_PROMPT": "0"}, append([]string{"git"}, args...)...)
}
func (g checkout) branchRef() string { return "refs/remotes/origin/" + g.config.Branch }
func (g checkout) repositoryDirectory() string {
	return filepath.Join(g.config.StateDirectory, "repository.git")
}

// New worktrees belong to a private repository, never the checkout from which
// brb was invoked. Branches, fetches, tags and Git configuration stay isolated.
func (g checkout) create(ctx context.Context) error {
	repository := g.repositoryDirectory()
	if err := os.MkdirAll(g.config.StateDirectory, 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.config.Directory), 0700); err != nil {
		return err
	}
	if _, err := os.Stat(repository); errors.Is(err, os.ErrNotExist) {
		if _, err := osrun.Run(ctx, "", map[string]string{"GIT_TERMINAL_PROMPT": "0"}, "git", "clone", "--bare", "--no-hardlinks", "--branch", g.config.Branch, "--origin", "origin", "--", g.config.Remote, repository); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	git := func(args ...string) (string, error) {
		return osrun.Run(ctx, "", map[string]string{"GIT_TERMINAL_PROMPT": "0"}, append([]string{"git", "--git-dir", repository}, args...)...)
	}
	bare, err := git("rev-parse", "--is-bare-repository")
	if err != nil {
		return err
	}
	remote, err := git("remote", "get-url", "origin")
	if err != nil {
		return err
	}
	if bare != "true" || remote != g.config.Remote {
		return errors.New("private worktree repository does not match the configured remote")
	}
	// Bare clones have no default fetch mapping. Keep ordinary agent fetches
	// useful for PR branches too, without updating any local branch.
	if _, err := git("config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return err
	}
	if _, err := git("fetch", "--tags", "origin", "+refs/heads/"+g.config.Branch+":"+g.branchRef()); err != nil {
		return err
	}
	_, err = git("worktree", "add", "--detach", g.config.Directory, g.branchRef())
	return err
}

// recreate discards the worktree and creates a fresh one at the fetched
// branch. A job checkout is disposable: the durable record is the saved job
// (target, work branch, phase, plan) and the branch pushed to the remote, not
// uncommitted files in this directory. A restart therefore never resumes
// another process's half-edited tree.
func (g checkout) recreate(ctx context.Context) error {
	return g.recreateAt(ctx, "", "")
}

// recreateAt discards any existing worktree completely and creates a brand-new,
// spotless detached worktree at ref (or the configured branch when ref is
// empty). If fetchBranch is non-empty, it best-effort fetches that branch from
// origin into refs/remotes/origin/<fetchBranch> first so an already-pushed
// release branch commit is available locally. Zero local edits ever survive.
func (g checkout) recreateAt(ctx context.Context, fetchBranch, ref string) error {
	repository := g.repositoryDirectory()
	if _, err := os.Stat(g.config.Directory); err == nil {
		removed := false
		if _, err := os.Stat(repository); err == nil {
			if _, err := osrun.Run(ctx, "", map[string]string{"GIT_TERMINAL_PROMPT": "0"}, "git", "--git-dir", repository, "worktree", "remove", "--force", g.config.Directory); err == nil {
				removed = true
			}
		}
		if !removed {
			if err := os.RemoveAll(g.config.Directory); err != nil {
				return err
			}
			if _, err := os.Stat(repository); err == nil {
				_, _ = osrun.Run(ctx, "", map[string]string{"GIT_TERMINAL_PROMPT": "0"}, "git", "--git-dir", repository, "worktree", "prune")
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := g.create(ctx); err != nil {
		return err
	}
	if fetchBranch != "" {
		// Best-effort: the branch may only exist locally (not pushed yet).
		_, _ = g.git(ctx, "fetch", "--no-tags", "origin", "+refs/heads/"+fetchBranch+":refs/remotes/origin/"+fetchBranch)
	}
	if ref != "" {
		if resolved, err := g.resolve(ctx, ref); err == nil {
			if _, err := g.git(ctx, "switch", "--detach", resolved); err != nil {
				return err
			}
		}
	}
	return nil
}

// workBranchTip returns the immutable tip commit of workBranch, checking local
// refs/heads/<workBranch> and refs/remotes/origin/<workBranch>. Returns "" when
// the branch has not been created or pushed yet.
func (g checkout) workBranchTip(ctx context.Context, workBranch string) string {
	if workBranch == "" {
		return ""
	}
	_, _ = g.git(ctx, "fetch", "--no-tags", "origin", "+refs/heads/"+workBranch+":refs/remotes/origin/"+workBranch)
	localSHA, localErr := g.resolve(ctx, "refs/heads/"+workBranch)
	remoteSHA, remoteErr := g.resolve(ctx, "refs/remotes/origin/"+workBranch)
	switch {
	case localErr == nil && remoteErr == nil:
		// If remote is ahead of local (e.g. pushed before a crash), use remote;
		// otherwise keep local.
		if localSHA != remoteSHA && g.contains(ctx, remoteSHA, localSHA) == nil {
			return remoteSHA
		}
		return localSHA
	case remoteErr == nil:
		return remoteSHA
	case localErr == nil:
		return localSHA
	default:
		return ""
	}
}

func (g checkout) open(ctx context.Context) error {
	if _, err := os.Stat(g.config.Directory); errors.Is(err, os.ErrNotExist) {
		if err := g.create(ctx); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	root, err := g.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root, err = canonical(root)
	if err != nil {
		return err
	}
	directory, err := canonical(g.config.Directory)
	if err != nil {
		return err
	}
	if root != directory {
		return fmt.Errorf("directory must be the root of its own checkout: %s", root)
	}
	common, err := g.git(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	common, err = canonical(common)
	if err != nil {
		return err
	}
	repository, err := canonical(g.repositoryDirectory())
	if err != nil {
		return err
	}
	// Keep existing standalone clones, including pending jobs, in place. Reject
	// linked worktrees that would let the agent mutate another bot's Git state.
	if common != filepath.Join(directory, ".git") && common != repository {
		return errors.New("checkout shares Git metadata outside this bot's workspace; use a separate managed directory")
	}
	remote, err := g.git(ctx, "remote", "get-url", "origin")
	if err != nil {
		return err
	}
	if remote != g.config.Remote {
		return errors.New("checkout origin differs from configured remote")
	}
	if _, err := g.git(ctx, "check-ref-format", "refs/heads/"+g.config.Branch); err != nil {
		return err
	}
	return g.fetch(ctx)
}
func (g checkout) fetch(ctx context.Context) error {
	_, err := g.git(ctx, "fetch", "--tags", "--prune", "origin", "+refs/heads/"+g.config.Branch+":"+g.branchRef())
	return err
}
func (g checkout) resolve(ctx context.Context, ref string) (string, error) {
	return g.git(ctx, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
}
func (g checkout) contains(ctx context.Context, descendant, ancestor string) error {
	_, err := g.git(ctx, "merge-base", "--is-ancestor", ancestor, descendant)
	if err != nil {
		return fmt.Errorf("commit %s is not included in %s: %w", ancestor, descendant, err)
	}
	return nil
}

// tagRefs lists the remote's tags as name -> commit. It asks the remote instead
// of the local refs, so a tag published by another release process cannot hide
// behind a stale local fetch.
func (g checkout) tagRefs(ctx context.Context) (map[string]string, error) {
	out, err := g.git(ctx, "ls-remote", "--tags", "origin")
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[1], "refs/tags/") {
			continue
		}
		name := strings.TrimPrefix(fields[1], "refs/tags/")
		// An annotated tag lists both the tag object and its peeled commit;
		// the peeled line is the one an ancestry test can use.
		if strings.HasSuffix(name, "^{}") {
			tags[strings.TrimSuffix(name, "^{}")] = fields[0]
			continue
		}
		if _, seen := tags[name]; !seen {
			tags[name] = fields[0]
		}
	}
	return tags, nil
}

// releaseHead includes committed work left in the bot's checkout. Counting only
// origin would hide those commits forever when the remote is already released.
// A topic branch or detached HEAD is valid. Preparation reconciles divergence
// through its PR, rather than resetting local work or blocking before the agent.
func (g checkout) releaseHead(ctx context.Context) (string, error) {
	head, err := g.resolve(ctx, "HEAD")
	if err != nil {
		return "", err
	}
	remote, err := g.resolve(ctx, g.branchRef())
	if err != nil {
		return "", err
	}
	if g.contains(ctx, remote, head) == nil {
		return remote, nil
	}
	return head, nil
}

func (g checkout) advance(ctx context.Context) error {
	head, err := g.releaseHead(ctx)
	if err != nil {
		return err
	}
	return g.advanceTo(ctx, head)
}

// discardWork drops uncommitted edits left by a job the engine no longer
// owes. Commits are preserved: local work is still part of the next release,
// but a preparation the engine abandoned must not block starting it.
func (g checkout) discardWork(ctx context.Context) error {
	if _, err := g.git(ctx, "reset", "--hard", "HEAD"); err != nil {
		return err
	}
	_, err := g.git(ctx, "clean", "-fd")
	return err
}

// advanceTo detaches this worktree at rev without touching a branch another
// worktree may be using. A release starts here, at the commit whose checks
// were green, not at a branch head that kept moving.
func (g checkout) advanceTo(ctx context.Context, rev string) error {
	status, err := g.git(ctx, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("checkout has unfinished edits; refusing to overwrite them")
	}
	// Move only this worktree's HEAD/index. Never reset or advance a local
	// master/topic branch that another worktree might be using.
	_, err = g.git(ctx, "switch", "--detach", rev)
	return err
}

func (g checkout) startBranch(ctx context.Context) (string, error) {
	branch := "brb/release-" + strings.ToLower(rand.Text())
	_, err := g.git(ctx, "switch", "--no-track", "-c", branch)
	return branch, err
}

func (g checkout) changes(ctx context.Context, base, head string, since time.Time) (int, int, error) {
	// Count the union: concurrent remote commits must remain visible even
	// when a local preparation branch has diverged from the watched branch.
	revisions := []string{head, g.branchRef()}
	if base != "" {
		if err := g.contains(ctx, g.branchRef(), base); err != nil {
			return 0, 0, err
		}
		revisions = append(revisions, "^"+base)
	}
	a, err := g.git(ctx, append([]string{"rev-list", "--count"}, revisions...)...)
	if err != nil {
		return 0, 0, err
	}
	b, err := g.git(ctx, append([]string{"rev-list", "--count", "--since=" + since.Format(time.RFC3339)}, revisions...)...)
	if err != nil {
		return 0, 0, err
	}
	total, err := strconv.Atoi(a)
	if err != nil {
		return 0, 0, err
	}
	recent, err := strconv.Atoi(b)
	return total, recent, err
}

// changedPaths lists every path whose content differs between base and tip.
// Renames are split into their deleted and added paths, so a move across a
// directory boundary reports both sides. NUL-separated status records keep
// unusual file names exact. Submodule bumps are reported as the submodule's
// path whatever diff.ignoreSubmodules says.
func (g checkout) changedPaths(ctx context.Context, base, tip string) ([]string, error) {
	out, err := g.git(ctx, "diff", "--no-ext-diff", "--no-renames", "--ignore-submodules=none", "--name-status", "-z", base, tip, "--")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if out == "" {
		fields = nil
	}
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("unexpected git diff output between %s and %s", base, tip)
	}
	var paths []string
	for i := 0; i < len(fields); i += 2 {
		paths = append(paths, fields[i+1])
	}
	return paths, nil
}

var fullHash = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)

func (g checkout) verify(ctx context.Context, target string, r Result) error {
	return g.verifyBranch(ctx, target, r, "")
}

// verifyBranch verifies that a published result belongs to this release. The
// released commit lives on the job's release branch; it is merged back to the
// configured branch only after publication. An empty work branch keeps the
// historical configured-branch check for callers without a job.
func (g checkout) verifyBranch(ctx context.Context, target string, r Result, workBranch string) error {
	if !fullHash.MatchString(r.Commit) {
		return errors.New("result requires a full Git commit hash")
	}
	if r.Tag == "" {
		return errors.New("result is missing a release tag")
	}
	if _, err := g.git(ctx, "check-ref-format", "refs/tags/"+r.Tag); err != nil {
		return err
	}
	if err := g.fetch(ctx); err != nil {
		return err
	}
	// Use a separate ref so an unpublished local tag cannot satisfy verification.
	if _, err := g.git(ctx, "fetch", "--no-tags", "origin", "+refs/tags/"+r.Tag+":refs/release-bot/publication"); err != nil {
		return err
	}
	sha, err := g.resolve(ctx, "refs/release-bot/publication")
	if err != nil {
		return err
	}
	if sha != r.Commit {
		return fmt.Errorf("remote tag is at %s, result claims %s", sha, r.Commit)
	}
	if err := g.contains(ctx, r.Commit, target); err != nil {
		return err
	}
	if workBranch != "" {
		if err := g.contains(ctx, "refs/heads/"+workBranch, r.Commit); err == nil {
			return nil
		}
		_, _ = g.git(ctx, "fetch", "--no-tags", "origin", "+refs/heads/"+workBranch+":refs/remotes/origin/"+workBranch)
		return g.contains(ctx, "refs/remotes/origin/"+workBranch, r.Commit)
	}
	return g.contains(ctx, g.branchRef(), r.Commit)
}
