package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/store"
	"github.com/raulsh/tfy/internal/store/db"
)

// pushToBranch commits file to branch on the fake GitHub, as a person would,
// and returns the new head.
func (h *harness) pushToBranch(branch, file, content string) string {
	h.t.Helper()
	clone := filepath.Join(h.t.TempDir(), "human")
	run(h.t, "", "git", "clone", "-q", "-b", branch, filepath.Join(h.remotes, "acme", "app.git"), clone)
	writeAppend(h.t, filepath.Join(clone, file), content)
	run(h.t, clone, "git", "add", "-A")
	run(h.t, clone, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-q", "-m", "tweak by a human")
	run(h.t, clone, "git", "push", "-q", "origin", branch)
	return remoteHead("acme/app", branch)
}

// commitLocally adds a commit to a checkout that was never pushed, as a
// development run whose publish failed leaves behind.
func (h *harness) commitLocally(dir, file, content string) {
	h.t.Helper()
	writeAppend(h.t, filepath.Join(dir, file), content)
	run(h.t, dir, "git", "add", "-A")
	run(h.t, dir, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "unpublished work")
}

func writeAppend(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

// publishAgain puts an awaiting-merge unit back through publishing, as a
// development round that just committed would.
func (h *harness) publishAgain(u db.Unit) {
	h.t.Helper()
	ctx := context.Background()
	var err error
	if u, err = h.p.transition(ctx, u, domain.StateDeveloping, "user", "test"); err != nil {
		h.t.Fatal(err)
	}
	if u, err = h.p.transition(ctx, u, domain.StatePublishing, "claude", "test"); err != nil {
		h.t.Fatal(err)
	}
	if err := h.p.enqueue(ctx, JobPublish, u, nil); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) waitFailed(id string) db.Unit {
	h.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		u, err := h.st.Q.GetUnit(context.Background(), id)
		if err != nil {
			h.t.Fatal(err)
		}
		if u.Attention == string(domain.AttentionFailed) && !h.p.Busy(context.Background(), id) {
			return u
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("unit is %s (attention %q), want failed", u.State, u.Attention)
		}
	}
}

func (h *harness) sawActivity(id, text string) bool {
	h.t.Helper()
	acts, _ := h.st.Q.ListUnitActivity(context.Background(), db.ListUnitActivityParams{UnitID: store.NullString(id), Lim: 200})
	for _, a := range acts {
		if strings.Contains(a.Message, text) {
			return true
		}
	}
	return false
}

// isAncestor reports whether a is in b's history on the fake GitHub.
func isAncestor(t *testing.T, a, b string) bool {
	t.Helper()
	return exec.Command("git", "-C", filepath.Join(os.Getenv("FAKE_REMOTES"), "acme", "app.git"), "merge-base", "--is-ancestor", a, b).Run() == nil
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// Changes requested on a pull request someone pushed to: the round builds on
// their commit instead of having its push rejected.
func TestDevelopBuildsOnCommitsPushedToTheBranch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u := h.approvedUnit("Report degraded health")
	u = h.waitState(u.ID, domain.StateAwaitingMerge)
	urs, _ := h.st.Q.ListUnitRepos(ctx, u.ID)
	branch := urs[0].Branch

	human := h.pushToBranch(branch, "human.txt", "by hand\n")
	if _, err := h.p.Act(ctx, u.ID, ActionIterate, ActionInput{Feedback: "also log it"}); err != nil {
		t.Fatal(err)
	}
	u = h.waitState(u.ID, domain.StateAwaitingMerge)

	head := remoteHead("acme/app", branch)
	if head == human || !isAncestor(t, human, head) {
		t.Fatalf("the round must build on the pushed commit %s, branch is at %s", human, head)
	}
	if !h.sawActivity(u.ID, "brought in 1 commit(s) pushed to the branch on GitHub") {
		t.Error("bringing in the pushed commit must be in the activity")
	}
}

// A commit pushed while the round ran, U-152's case: the checkout and GitHub
// diverged, and publish merges instead of failing on a rejected push.
func TestPublishMergesCommitsPushedDuringTheRound(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u := h.approvedUnit("Report degraded health")
	u = h.waitState(u.ID, domain.StateAwaitingMerge)
	urs, _ := h.st.Q.ListUnitRepos(ctx, u.ID)
	ur := urs[0]

	human := h.pushToBranch(ur.Branch, "human.txt", "by hand\n")
	h.commitLocally(ur.CheckoutPath, "round.txt", "this round\n")
	local := strings.TrimSpace(gitOut(t, ur.CheckoutPath, "rev-parse", "HEAD"))
	h.publishAgain(u)
	u = h.waitState(u.ID, domain.StateAwaitingMerge)

	head := remoteHead("acme/app", ur.Branch)
	if !isAncestor(t, human, head) || !isAncestor(t, local, head) {
		t.Fatalf("the branch (%s) must hold both the pushed commit and the round's", head)
	}
	if msg := strings.TrimSpace(gitOut(t, ur.CheckoutPath, "log", "-1", "--format=%s", head)); msg != "chore: merge commits pushed to the U-1 branch on GitHub" {
		t.Errorf("merge commit = %q", msg)
	}
	urs, _ = h.st.Q.ListUnitRepos(ctx, u.ID)
	if urs[0].HeadSha != head {
		t.Errorf("recorded head %s, pushed %s", urs[0].HeadSha, head)
	}
	if !h.sawActivity(u.ID, "merged 1 commit(s) pushed to the branch on GitHub") {
		t.Error("the merge must be in the activity")
	}
}

// When the pushed commit conflicts with the round's, publish says so, and
// leaves both the checkout and GitHub as they were.
func TestPublishStopsOnConflictingPushedCommits(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u := h.approvedUnit("Report degraded health")
	u = h.waitState(u.ID, domain.StateAwaitingMerge)
	urs, _ := h.st.Q.ListUnitRepos(ctx, u.ID)
	ur := urs[0]

	human := h.pushToBranch(ur.Branch, "health.txt", "by hand\n")
	h.commitLocally(ur.CheckoutPath, "health.txt", "this round\n")
	local := strings.TrimSpace(gitOut(t, ur.CheckoutPath, "rev-parse", "HEAD"))
	h.publishAgain(u)
	u = h.waitFailed(u.ID)

	if !strings.Contains(u.AttentionDetail, "merging them conflicts") || !strings.Contains(u.AttentionDetail, "refs/remotes/pr/"+ur.Branch) {
		t.Fatalf("attention detail = %q", u.AttentionDetail)
	}
	if got := remoteHead("acme/app", ur.Branch); got != human {
		t.Errorf("GitHub moved to %s", got)
	}
	if got := strings.TrimSpace(gitOut(t, ur.CheckoutPath, "rev-parse", "HEAD")); got != local {
		t.Errorf("the checkout moved to %s", got)
	}
	if st := gitOut(t, ur.CheckoutPath, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("the aborted merge left changes:\n%s", st)
	}
}

// A conflict found before a development round is the run's to resolve: its
// prompt says where the pushed commits are.
func TestDevelopIsToldToMergeConflictingPushedCommits(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u := h.approvedUnit("Report degraded health")
	u = h.waitState(u.ID, domain.StateAwaitingMerge)
	urs, _ := h.st.Q.ListUnitRepos(ctx, u.ID)
	ur := urs[0]

	h.pushToBranch(ur.Branch, "health.txt", "by hand\n")
	h.commitLocally(ur.CheckoutPath, "health.txt", "unpublished\n")
	if _, err := h.p.Act(ctx, u.ID, ActionIterate, ActionInput{Feedback: "also log it"}); err != nil {
		t.Fatal(err)
	}
	// The fake run does not merge, so publish stops on the conflict.
	h.waitFailed(u.ID)
	dev := h.read(filepath.Join(h.control, "prompt-develop.txt"))
	if !strings.Contains(dev, "merging them conflicts: app") || !strings.Contains(dev, "merge pr/"+ur.Branch) {
		t.Fatalf("the develop prompt must ask for the merge:\n%s", dev)
	}
	if !h.sawActivity(u.ID, "conflict with the checkout; the run merges them") {
		t.Error("the conflict must be in the activity")
	}
}
