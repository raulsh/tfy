package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "commit.gpgsign", "false")
	writeTestFile(t, filepath.Join(dir, "file.txt"), "base\n")
	runGit(t, dir, "add", "file.txt")
	runGit(t, dir, "commit", "-q", "-m", "initial")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func startConflictingMerge(t *testing.T, dir, branch string) {
	t.Helper()
	runGit(t, dir, "switch", "-q", "-c", branch)
	writeTestFile(t, filepath.Join(dir, "file.txt"), "branch\n")
	writeTestFile(t, filepath.Join(dir, "other.txt"), "branch-other\n")
	runGit(t, dir, "add", "file.txt", "other.txt")
	runGit(t, dir, "commit", "-q", "-m", "branch change")

	runGit(t, dir, "switch", "-q", "main")
	writeTestFile(t, filepath.Join(dir, "file.txt"), "main\n")
	writeTestFile(t, filepath.Join(dir, "other.txt"), "main-other\n")
	runGit(t, dir, "add", "file.txt", "other.txt")
	runGit(t, dir, "commit", "-q", "-m", "main change")

	runGit(t, dir, "switch", "-q", branch)
	cmd := exec.Command("git", "merge", "main")
	cmd.Dir = dir
	if err := cmd.Run(); err == nil {
		t.Fatal("expected merge conflict")
	}
}

// A checkout already on the unit's branch may hold an unfinished merge from a
// rate-limited or interrupted run; SwitchBranch must leave it and any partial
// conflict resolution intact.
func TestSwitchBranchKeepsInProgressMergeOnSameBranch(t *testing.T) {
	ctx := context.Background()
	g := &Git{}
	dir := initTestRepo(t)
	branch := "tfy/u137-add-support-for-redis"
	startConflictingMerge(t, dir, branch)

	// Simulate partial conflict resolution before the run stopped.
	writeTestFile(t, filepath.Join(dir, "other.txt"), "resolved-other\n")
	runGit(t, dir, "add", "other.txt")
	writeTestFile(t, filepath.Join(dir, "file.txt"), "half-resolved\n")

	if err := g.SwitchBranch(ctx, dir, branch, "HEAD"); err != nil {
		t.Fatalf("SwitchBranch on current branch while merging: %v", err)
	}
	cur, err := g.CurrentBranch(ctx, dir)
	if err != nil || cur != branch {
		t.Fatalf("CurrentBranch = %q (%v), want %q", cur, err, branch)
	}
	if !fileExists(filepath.Join(dir, ".git", "MERGE_HEAD")) {
		t.Fatal("MERGE_HEAD was dropped; the resumed run needs the merge state intact")
	}
	got, err := os.ReadFile(filepath.Join(dir, "file.txt"))
	if err != nil || string(got) != "half-resolved\n" {
		t.Fatalf("partial edit lost: got %q (%v)", got, err)
	}
}

// When a checkout is not on the target branch (detached during a rebase, on
// another branch mid-merge, or with unmerged entries after merge --quit),
// SwitchBranch aborts the stuck operation and checks out the target branch.
func TestSwitchBranchAbortsInProgressOperationsOffTargetBranch(t *testing.T) {
	ctx := context.Background()
	g := &Git{}
	const target = "tfy/u137-feature"

	t.Run("merge on another branch", func(t *testing.T) {
		dir := initTestRepo(t)
		runGit(t, dir, "branch", target)
		startConflictingMerge(t, dir, "scratch")

		if err := g.SwitchBranch(ctx, dir, target, "HEAD"); err != nil {
			t.Fatalf("SwitchBranch from merging branch: %v", err)
		}
		if cur, _ := g.CurrentBranch(ctx, dir); cur != target {
			t.Fatalf("CurrentBranch = %q, want %q", cur, target)
		}
		if fileExists(filepath.Join(dir, ".git", "MERGE_HEAD")) {
			t.Error("MERGE_HEAD still present after switching away")
		}
	})

	t.Run("unmerged index after merge --quit", func(t *testing.T) {
		dir := initTestRepo(t)
		runGit(t, dir, "branch", target)
		startConflictingMerge(t, dir, "scratch")
		runGit(t, dir, "merge", "--quit")

		if err := g.SwitchBranch(ctx, dir, target, "HEAD"); err != nil {
			t.Fatalf("SwitchBranch after merge --quit: %v", err)
		}
		if cur, _ := g.CurrentBranch(ctx, dir); cur != target {
			t.Fatalf("CurrentBranch = %q, want %q", cur, target)
		}
	})

	t.Run("rebase in progress", func(t *testing.T) {
		dir := initTestRepo(t)
		runGit(t, dir, "switch", "-q", "-c", target)
		writeTestFile(t, filepath.Join(dir, "file.txt"), "branch\n")
		runGit(t, dir, "add", "file.txt")
		runGit(t, dir, "commit", "-q", "-m", "branch")

		runGit(t, dir, "switch", "-q", "main")
		writeTestFile(t, filepath.Join(dir, "file.txt"), "main\n")
		runGit(t, dir, "add", "file.txt")
		runGit(t, dir, "commit", "-q", "-m", "main")

		runGit(t, dir, "switch", "-q", target)
		cmd := exec.Command("git", "rebase", "main")
		cmd.Dir = dir
		if err := cmd.Run(); err == nil {
			t.Fatal("expected rebase conflict")
		}

		if err := g.SwitchBranch(ctx, dir, target, "HEAD"); err != nil {
			t.Fatalf("SwitchBranch while rebasing: %v", err)
		}
		if cur, _ := g.CurrentBranch(ctx, dir); cur != target {
			t.Fatalf("CurrentBranch = %q, want %q", cur, target)
		}
	})

	t.Run("cherry-pick in progress", func(t *testing.T) {
		dir := initTestRepo(t)
		runGit(t, dir, "switch", "-q", "-c", "other")
		writeTestFile(t, filepath.Join(dir, "file.txt"), "other\n")
		runGit(t, dir, "add", "file.txt")
		runGit(t, dir, "commit", "-q", "-m", "other")
		otherSHA := runGit(t, dir, "rev-parse", "HEAD")

		runGit(t, dir, "switch", "-q", "main")
		writeTestFile(t, filepath.Join(dir, "file.txt"), "main\n")
		runGit(t, dir, "add", "file.txt")
		runGit(t, dir, "commit", "-q", "-m", "main")

		cmd := exec.Command("git", "cherry-pick", otherSHA)
		cmd.Dir = dir
		if err := cmd.Run(); err == nil {
			t.Fatal("expected cherry-pick conflict")
		}

		if err := g.SwitchBranch(ctx, dir, target, "HEAD"); err != nil {
			t.Fatalf("SwitchBranch while cherry-picking: %v", err)
		}
		if cur, _ := g.CurrentBranch(ctx, dir); cur != target {
			t.Fatalf("CurrentBranch = %q, want %q", cur, target)
		}
	})
}

func TestCommitAllRefusesUnresolvedConflicts(t *testing.T) {
	ctx := context.Background()
	g := &Git{}
	dir := initTestRepo(t)
	startConflictingMerge(t, dir, "tfy/u1-conflict")

	if _, err := g.CommitAll(ctx, dir, "chore: leftovers"); err == nil {
		t.Fatal("CommitAll succeeded with unresolved merge conflicts")
	}

	// Once the conflicts are resolved and staged, CommitAll concludes the merge.
	writeTestFile(t, filepath.Join(dir, "file.txt"), "merged\n")
	writeTestFile(t, filepath.Join(dir, "other.txt"), "merged-other\n")
	runGit(t, dir, "add", "file.txt", "other.txt")

	committed, err := g.CommitAll(ctx, dir, "chore: conclude merge")
	if err != nil || !committed {
		t.Fatalf("CommitAll after resolving conflicts = %v, %v; want true, nil", committed, err)
	}
	if fileExists(filepath.Join(dir, ".git", "MERGE_HEAD")) {
		t.Error("MERGE_HEAD still present after merge commit")
	}
}

func TestDirtyDetectsNoCommitMergeWithCleanTree(t *testing.T) {
	ctx := context.Background()
	g := &Git{}
	dir := initTestRepo(t)

	runGit(t, dir, "switch", "-q", "-c", "side")
	writeTestFile(t, filepath.Join(dir, "file.txt"), "side\n")
	runGit(t, dir, "add", "file.txt")
	runGit(t, dir, "commit", "-q", "-m", "side")

	runGit(t, dir, "switch", "-q", "main")
	runGit(t, dir, "merge", "-q", "--no-commit", "-s", "ours", "side")

	dirty, err := g.Dirty(ctx, dir)
	if err != nil || !dirty {
		t.Fatalf("Dirty = %v, %v; want true, nil while MERGE_HEAD exists", dirty, err)
	}
}

func TestMergeCommitsOrAbortsOnConflict(t *testing.T) {
	ctx := context.Background()
	g := &Git{}
	dir := initTestRepo(t)

	// Diverged without overlap: one merge commit.
	runGit(t, dir, "switch", "-q", "-c", "theirs")
	writeTestFile(t, filepath.Join(dir, "theirs.txt"), "theirs\n")
	runGit(t, dir, "add", "theirs.txt")
	runGit(t, dir, "commit", "-q", "-m", "theirs")
	runGit(t, dir, "switch", "-q", "main")
	writeTestFile(t, filepath.Join(dir, "ours.txt"), "ours\n")
	runGit(t, dir, "add", "ours.txt")
	runGit(t, dir, "commit", "-q", "-m", "ours")
	if err := g.Merge(ctx, dir, "theirs", "chore: merge theirs"); err != nil {
		t.Fatalf("clean merge: %v", err)
	}
	if msg := runGit(t, dir, "log", "-1", "--format=%s"); msg != "chore: merge theirs" {
		t.Fatalf("merge commit message = %q", msg)
	}
	if ok, _ := g.IsAncestor(ctx, dir, "theirs", "HEAD"); !ok {
		t.Fatal("the merged branch must be in HEAD")
	}

	// Overlapping: aborted, nothing left behind.
	startConflictingMerge(t, dir, "conflicting")
	runGit(t, dir, "merge", "--abort")
	head := runGit(t, dir, "rev-parse", "HEAD")
	err := g.Merge(ctx, dir, "main", "chore: merge main")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting merge = %v, want ErrConflict", err)
	}
	if got := runGit(t, dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved to %s", got)
	}
	if dirty, err := g.Dirty(ctx, dir); err != nil || dirty {
		t.Fatalf("the aborted merge must leave a clean checkout (dirty=%v, %v)", dirty, err)
	}
}
