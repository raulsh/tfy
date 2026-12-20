// Package git runs the git operations the orchestrator owns: managed clones,
// per-unit checkouts, and publishing. Agents never run these; their runs have
// no remotes and no credentials.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/raulsh/tfy/internal/proc"
)

// Git runs the git binary with the user's own environment (so pushes use the
// user's credentials), minus anything that could block on a terminal.
type Git struct {
	Bin string
}

// Error carries git's stderr.
type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = e.Err.Error()
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *Error) Unwrap() error { return e.Err }

func (g *Git) bin() string {
	if g.Bin != "" {
		return g.Bin
	}
	return "git"
}

func (g *Git) run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, g.bin(), args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := proc.Run(cmd); err != nil {
		return "", &Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Fetch updates a bare managed clone's branches and tags from origin.
func (g *Git) Fetch(ctx context.Context, bare string) error {
	_, err := g.run(ctx, bare, "fetch", "--prune", "--quiet", "origin", "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	return err
}

// FetchTags copies every tag of another repository (by path or URL).
func (g *Git) FetchTags(ctx context.Context, dir, src string) error {
	_, err := g.run(ctx, dir, "fetch", "--quiet", "--no-tags", src, "+refs/tags/*:refs/tags/*")
	return err
}

// SetConfig sets a key in a repository's own config.
func (g *Git) SetConfig(ctx context.Context, dir, key, value string) error {
	_, err := g.run(ctx, dir, "config", key, value)
	return err
}

// TagsContaining lists the tags whose history includes commit.
func (g *Git) TagsContaining(ctx context.Context, dir, commit string) ([]string, error) {
	out, err := g.run(ctx, dir, "tag", "--contains", commit)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// RemoteURL returns the URL of a remote.
func (g *Git) RemoteURL(ctx context.Context, dir, remote string) (string, error) {
	return g.run(ctx, dir, "remote", "get-url", remote)
}

// CheckoutLocal creates an isolated checkout of src at dst, detached at ref,
// with no remote left behind: `clone --local` hardlinks objects, so it is
// cheap, and it shares no config or locks with other checkouts. Returns the
// checked-out commit.
func (g *Git) CheckoutLocal(ctx context.Context, src, dst, ref string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if _, err := g.run(ctx, "", "clone", "--quiet", "--local", "--no-checkout", src, dst); err != nil {
		return "", err
	}
	if _, err := g.run(ctx, dst, "checkout", "--quiet", "--detach", "origin/"+ref); err != nil {
		return "", err
	}
	if _, err := g.run(ctx, dst, "remote", "remove", "origin"); err != nil {
		return "", err
	}
	return g.RevParse(ctx, dst, "HEAD")
}

// RevParse resolves a ref to a commit.
func (g *Git) RevParse(ctx context.Context, dir, ref string) (string, error) {
	return g.run(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

// CurrentBranch returns the checked-out branch, or "" when detached.
func (g *Git) CurrentBranch(ctx context.Context, dir string) (string, error) {
	out, err := g.run(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		var ge *Error
		if asError(err, &ge) {
			return "", nil
		}
		return "", err
	}
	return out, nil
}

// inProgressMarkers are the files and directories under .git that mark a
// multi-step operation not yet committed or aborted.
var inProgressMarkers = []string{
	"MERGE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"rebase-merge",
	"rebase-apply",
}

// SwitchBranch checks out branch, creating it at start if it does not exist.
// When branch is already checked out, it leaves the working tree and any
// operation in progress untouched so a resumed or retried run can carry on.
// Otherwise, any unfinished merge, rebase, cherry-pick or revert is aborted
// first so git switch can move onto branch.
func (g *Git) SwitchBranch(ctx context.Context, dir, branch, start string) error {
	if g.onBranch(ctx, dir, branch) {
		return nil
	}
	g.abortInProgress(ctx, dir)
	if g.onBranch(ctx, dir, branch) {
		return nil
	}
	if _, err := g.RevParse(ctx, dir, "refs/heads/"+branch); err == nil {
		_, err := g.run(ctx, dir, "switch", "--quiet", branch)
		return err
	}
	_, err := g.run(ctx, dir, "switch", "--quiet", "-c", branch, start)
	return err
}

func (g *Git) onBranch(ctx context.Context, dir, branch string) bool {
	cur, err := g.CurrentBranch(ctx, dir)
	if err != nil || cur != branch {
		return false
	}
	_, err = g.RevParse(ctx, dir, "refs/heads/"+branch)
	return err == nil
}

func (g *Git) gitDir(ctx context.Context, dir string) (string, error) {
	dot := filepath.Join(dir, ".git")
	if fi, err := os.Stat(dot); err == nil && fi.IsDir() {
		return dot, nil
	}
	out, err := g.run(ctx, dir, "rev-parse", "--git-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	return out, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func rebasing(gitDir string) bool {
	return fileExists(filepath.Join(gitDir, "rebase-merge")) || fileExists(filepath.Join(gitDir, "rebase-apply"))
}

func (g *Git) inProgress(ctx context.Context, dir string) bool {
	gd, err := g.gitDir(ctx, dir)
	if err != nil {
		return false
	}
	for _, m := range inProgressMarkers {
		if fileExists(filepath.Join(gd, m)) {
			return true
		}
	}
	return false
}

// abortInProgress aborts any unfinished merge, rebase, cherry-pick or revert
// in dir, and clears unmerged index entries left behind by --quit, so branch
// switches are not refused.
func (g *Git) abortInProgress(ctx context.Context, dir string) {
	gd, err := g.gitDir(ctx, dir)
	if err != nil {
		return
	}
	if rebasing(gd) {
		if _, err := g.run(ctx, dir, "rebase", "--abort"); err != nil {
			_, _ = g.run(ctx, dir, "am", "--abort")
			_, _ = g.run(ctx, dir, "rebase", "--quit")
			_, _ = g.run(ctx, dir, "reset", "--merge")
		}
	}
	for _, op := range []struct {
		marker string
		subcmd string
	}{
		{marker: "MERGE_HEAD", subcmd: "merge"},
		{marker: "CHERRY_PICK_HEAD", subcmd: "cherry-pick"},
		{marker: "REVERT_HEAD", subcmd: "revert"},
	} {
		if fileExists(filepath.Join(gd, op.marker)) {
			if _, err := g.run(ctx, dir, op.subcmd, "--abort"); err != nil {
				_, _ = g.run(ctx, dir, "reset", "--merge")
			}
		}
	}
	if unmerged, err := g.run(ctx, dir, "ls-files", "--unmerged"); err == nil && unmerged != "" {
		_, _ = g.run(ctx, dir, "reset", "--merge")
	}
}

// FetchInto copies srcRef from another repository (by path or URL) into
// dstRef, e.g. the latest default branch into refs/remotes/base/main.
func (g *Git) FetchInto(ctx context.Context, dir, src, srcRef, dstRef string) error {
	_, err := g.run(ctx, dir, "fetch", "--quiet", "--no-tags", src, "+"+srcRef+":"+dstRef)
	return err
}

// Dirty reports whether the working tree has uncommitted changes or an
// unfinished git operation.
func (g *Git) Dirty(ctx context.Context, dir string) (bool, error) {
	out, err := g.run(ctx, dir, "status", "--porcelain")
	if err != nil || out != "" {
		return out != "", err
	}
	return g.inProgress(ctx, dir), nil
}

// CommitAll stages everything and commits it; it reports whether there was
// anything to commit. Commits are never signed: signing would need an agent.
// Unresolved conflicts or an unfinished rebase are refused rather than staged
// with conflict markers.
func (g *Git) CommitAll(ctx context.Context, dir, message string) (bool, error) {
	dirty, err := g.Dirty(ctx, dir)
	if err != nil || !dirty {
		return false, err
	}
	unmerged, err := g.run(ctx, dir, "ls-files", "--unmerged")
	if err != nil {
		return false, err
	}
	if unmerged != "" {
		return false, errors.New("unresolved merge conflicts remain in the working tree")
	}
	if gd, err := g.gitDir(ctx, dir); err == nil && rebasing(gd) {
		return false, errors.New("an unfinished rebase remains in the working tree")
	}
	if _, err := g.run(ctx, dir, "add", "-A"); err != nil {
		return false, err
	}
	if _, err := g.run(ctx, dir, "-c", "commit.gpgsign=false", "commit", "--quiet", "--no-verify", "-m", message); err != nil {
		return false, err
	}
	return true, nil
}

// Ahead counts commits reachable from head but not from base.
func (g *Git) Ahead(ctx context.Context, dir, base, head string) (int, error) {
	out, err := g.run(ctx, dir, "rev-list", "--count", base+".."+head)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// PushBranchWith pushes HEAD to branch on url, with extra leading git
// options (e.g. a credential helper). It is never forced: iterations add
// commits on top of what was reviewed.
func (g *Git) PushBranchWith(ctx context.Context, dir, url, branch string, opts []string) error {
	args := append(append([]string{}, opts...), "push", "--quiet", "--no-verify", url, "HEAD:refs/heads/"+branch)
	_, err := g.run(ctx, dir, args...)
	return err
}

// Log returns one-line summaries of the commits in base..head.
func (g *Git) Log(ctx context.Context, dir, base, head string) (string, error) {
	return g.run(ctx, dir, "log", "--no-decorate", "--format=%h %s", base+".."+head)
}

// Diff returns the change from base to head, with a stat header.
func (g *Git) Diff(ctx context.Context, dir, base, head string) (string, error) {
	return g.run(ctx, dir, "diff", "--stat", "--patch", base+"..."+head)
}

func asError(err error, target **Error) bool {
	ge, ok := err.(*Error)
	if ok {
		*target = ge
	}
	return ok
}

// IsAncestor reports whether a is an ancestor of (or equal to) b.
func (g *Git) IsAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	_, err := g.run(ctx, dir, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var ge *Error
	if asError(err, &ge) {
		if ee, ok := ge.Err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return false, nil
		}
	}
	return false, err
}

// FastForward moves the checked-out branch to target, refusing anything but
// a fast-forward.
func (g *Git) FastForward(ctx context.Context, dir, target string) error {
	_, err := g.run(ctx, dir, "merge", "--ff-only", "--quiet", target)
	return err
}

// ErrConflict means a merge stopped on conflicts and was aborted.
var ErrConflict = errors.New("the merge conflicts")

// Merge merges ref into HEAD as one unsigned commit with message. A merge
// that conflicts is aborted, leaving the checkout as it was, and returns
// ErrConflict.
func (g *Git) Merge(ctx context.Context, dir, ref, message string) error {
	_, err := g.run(ctx, dir, "-c", "commit.gpgsign=false", "merge", "--quiet", "--no-verify", "-m", message, ref)
	if err == nil {
		return nil
	}
	if gd, gerr := g.gitDir(ctx, dir); gerr == nil && fileExists(filepath.Join(gd, "MERGE_HEAD")) {
		_, _ = g.run(ctx, dir, "merge", "--abort")
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return err
}

// TreeEntry is a file in a commit's tree.
type TreeEntry struct {
	Mode string
	Blob string
	Path string
}

// ListFiles lists the files under paths (files or directories) in rev's tree.
// It works in bare repositories.
func (g *Git) ListFiles(ctx context.Context, dir, rev string, paths ...string) ([]TreeEntry, error) {
	out, err := g.run(ctx, dir, append([]string{"ls-tree", "-r", "--full-tree", rev, "--"}, paths...)...)
	if err != nil || out == "" {
		return nil, err
	}
	var entries []TreeEntry
	for _, line := range strings.Split(out, "\n") {
		meta, path, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || f[1] != "blob" {
			continue
		}
		entries = append(entries, TreeEntry{Mode: f[0], Blob: f[2], Path: path})
	}
	return entries, nil
}

// ReadBlob returns a blob's content.
func (g *Git) ReadBlob(ctx context.Context, dir, blob string) (string, error) {
	cmd := exec.CommandContext(ctx, g.bin(), "cat-file", "blob", blob)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := proc.Run(cmd); err != nil {
		return "", &Error{Args: []string{"cat-file", "blob", blob}, Stderr: stderr.String(), Err: err}
	}
	return stdout.String(), nil
}

// HashFiles returns the blob id git would store for each file (paths
// relative to dir), in order.
func (g *Git) HashFiles(ctx context.Context, dir string, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	out, err := g.run(ctx, dir, append([]string{"hash-object", "--"}, files...)...)
	if err != nil {
		return nil, err
	}
	ids := strings.Split(out, "\n")
	if len(ids) != len(files) {
		return nil, fmt.Errorf("git hash-object returned %d ids for %d files", len(ids), len(files))
	}
	return ids, nil
}
