package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/git"
	"github.com/raulsh/tfy/internal/store"
	"github.com/raulsh/tfy/internal/store/db"
)

// Publish states of a unit's repository.
const (
	PublishPending = "pending"
	PublishPushed  = "pushed"
	PublishPROpen  = "pr_open"
)

// publish pushes each changed target branch and opens its pull request. It
// is idempotent: pushing the same commits again is a no-op, and an existing
// pull request for the branch is reused rather than duplicated.
func (p *Pipeline) publish(ctx context.Context, job db.Job, u db.Unit) error {
	targets, updating, err := p.activeTargets(ctx, u)
	if err != nil {
		return err
	}
	pc, err := p.prContextFor(ctx, u)
	if err != nil {
		return err
	}
	if updating && len(targets) == 0 {
		// The merge run's update is gone from the checkouts: what was
		// approved stands, and merging goes on.
		if u, err = p.transition(ctx, u, domain.StateMerging, "system", "the update left nothing to publish"); err != nil {
			return err
		}
		return p.enqueue(ctx, JobMerge, u, mergePayload{Notes: []string{"Your update left no commit to publish, so nothing changed."}})
	}

	var published []db.ListUnitReposRow
	for _, ur := range targets {
		if ur.Branch == "" {
			return fmt.Errorf("%s has no branch; develop did not run", ur.FullName)
		}
		// The develop run's Stop hook asks Claude to commit everything
		// itself; this only catches what is still left.
		if _, err := p.Git.CommitAll(ctx, ur.CheckoutPath, fmt.Sprintf("chore: include changes left uncommitted in %s", domain.Label(u.Seq))); err != nil {
			return fmt.Errorf("commit leftovers in %s: %w", ur.FullName, err)
		}
		ahead, err := p.Git.Ahead(ctx, ur.CheckoutPath, p.branchBase(ctx, ur), "HEAD")
		if err != nil {
			return err
		}
		if ahead == 0 {
			p.activity(ctx, u.ID, "system", "publish", ur.FullName+": no changes to publish", nil)
			continue
		}
		if err := p.push(ctx, u, ur); err != nil {
			return err
		}
		// After push: it may have merged in commits from GitHub.
		head, err := p.Git.RevParse(ctx, ur.CheckoutPath, "HEAD")
		if err != nil {
			return err
		}
		if err := p.Store.Q.SetUnitRepoPublish(ctx, db.SetUnitRepoPublishParams{
			PublishState: PublishPushed, HeadSha: head, PrNumber: ur.PrNumber, PrUrl: ur.PrUrl, PrState: ur.PrState,
			Now: store.Now(), UnitID: u.ID, RepoID: ur.RepoID,
		}); err != nil {
			return err
		}
		number, url, err := p.ensurePR(ctx, u, ur, pc, nil)
		if err != nil {
			return err
		}
		if err := p.Store.Q.SetUnitRepoPublish(ctx, db.SetUnitRepoPublishParams{
			PublishState: PublishPROpen, HeadSha: head, PrNumber: int64(number), PrUrl: url, PrState: "open",
			Now: store.Now(), UnitID: u.ID, RepoID: ur.RepoID,
		}); err != nil {
			return err
		}
		ur.PrNumber, ur.PrUrl = int64(number), url
		published = append(published, ur)
		p.activity(ctx, u.ID, "system", "pr", fmt.Sprintf("%s: pull request #%d", ur.FullName, number), map[string]string{"url": url})
		p.changed("unit", u.ID)
	}

	// The merge run's updates are not the development run's work, so what
	// that run needed is settled by then.
	var needs []string
	if !updating {
		needs = pc.Report.needs()
	}
	if len(published) == 0 {
		detail := "the development run committed nothing in the target repositories"
		if len(needs) > 0 {
			detail += "; it needs:\n" + bullets(needs)
		}
		p.flag(ctx, u.ID, domain.AttentionNoChanges, detail)
		return &stopError{fmt.Errorf("nothing to publish")}
	}
	if siblings := p.prSiblings(ctx, u); len(siblings) > 1 {
		// Cross-link the pull requests of a multi-repo change, merged ones
		// included.
		for _, ur := range published {
			if _, _, err := p.ensurePR(ctx, u, ur, pc, siblings); err != nil {
				p.Log.Warn("link sibling pull requests", "unit", u.ID, "repo", ur.FullName, "error", err)
			}
		}
	}
	if u, err = p.transition(ctx, u, domain.StateReviewing, "system", fmt.Sprintf("%d pull request(s) open", len(published))); err != nil {
		return err
	}
	if len(needs) > 0 {
		// A review could only send this back for what the run already said
		// it cannot do. The commits are published first: CI on them may
		// hold the answer.
		p.flag(ctx, u.ID, domain.AttentionNeedsInput, "the change is published, but development needs this from you before the review:\n"+bullets(needs))
		return nil
	}
	return p.enqueue(ctx, JobReview, u, nil)
}

// bullets lists items one per line.
func bullets(items []string) string { return "- " + strings.Join(items, "\n- ") }

// branchBase is where a branch's own commits start: the default branch as
// the development run last had it (base/<default>), which GitHub compares a
// pull request with too. The commit the checkout started at does not do: a
// run may merge the newer default branch in, and a branch that only caught
// up with it has nothing to publish. A checkout without base/<default> falls
// back to that commit.
func (p *Pipeline) branchBase(ctx context.Context, ur db.ListUnitReposRow) string {
	ref := "refs/remotes/base/" + ur.DefaultBranch
	if _, err := p.Git.RevParse(ctx, ur.CheckoutPath, ref); err == nil {
		return ref
	}
	return ur.BaseSha
}

// prSiblings are all the unit's pull requests, to link to each other.
func (p *Pipeline) prSiblings(ctx context.Context, u db.Unit) []db.ListUnitReposRow {
	urs, _ := p.Store.Q.ListUnitRepos(ctx, u.ID)
	var out []db.ListUnitReposRow
	for _, ur := range targetsOf(urs) {
		if ur.PrUrl != "" {
			out = append(out, ur)
		}
	}
	return out
}

// activeTargets are the target repositories a round works on: those whose
// pull requests are not merged, or, while the merge run drives a merge, the
// open ones it updated. updating tells which.
func (p *Pipeline) activeTargets(ctx context.Context, u db.Unit) ([]db.ListUnitReposRow, bool, error) {
	urs, err := p.Store.Q.ListUnitRepos(ctx, u.ID)
	if err != nil {
		return nil, false, err
	}
	var open []db.ListUnitReposRow
	for _, ur := range targetsOf(urs) {
		if !merged(ur) {
			open = append(open, ur)
		}
	}
	if u.MergeRound > 0 {
		var withPR []db.ListUnitReposRow
		for _, ur := range open {
			if ur.PrNumber > 0 {
				withPR = append(withPR, ur)
			}
		}
		updated, err := p.updatedTargets(ctx, u, withPR)
		return updated, true, err
	}
	return open, false, nil
}

// catchUp brings commits pushed to branch on GitHub, by people or by an
// earlier round, into the checkout: pushes are never forced, so leaving them
// out gets the next push rejected. It fast-forwards when the checkout has
// nothing of its own and merges otherwise. clonePath must be freshly synced.
// It returns how many commits it brought in; a merge that conflicts is
// aborted and returns git.ErrConflict.
func (p *Pipeline) catchUp(ctx context.Context, u db.Unit, dir, clonePath, branch string) (int, error) {
	ref := "refs/remotes/pr/" + branch
	if err := p.Git.FetchInto(ctx, dir, clonePath, "refs/heads/"+branch, ref); err != nil {
		return 0, nil // not on GitHub: never pushed, or deleted after a merge
	}
	missing, err := p.Git.Ahead(ctx, dir, "HEAD", ref)
	if err != nil || missing == 0 {
		return 0, err
	}
	if ok, _ := p.Git.IsAncestor(ctx, dir, "HEAD", ref); ok {
		return missing, p.Git.FastForward(ctx, dir, ref)
	}
	return missing, p.Git.Merge(ctx, dir, ref, fmt.Sprintf("chore: merge commits pushed to the %s branch on GitHub", domain.Label(u.Seq)))
}

// push publishes the checkout's HEAD with the user's credentials: through
// gh's credential helper for HTTPS remotes, the user's SSH setup otherwise.
// Commits pushed to the branch on GitHub since the last round are merged in
// first.
func (p *Pipeline) push(ctx context.Context, u db.Unit, ur db.ListUnitReposRow) error {
	repo, err := p.Store.Q.GetRepo(ctx, ur.RepoID)
	if err != nil {
		return err
	}
	if repo, err = p.syncManagedClone(ctx, repo); err != nil {
		return err
	}
	n, err := p.catchUp(ctx, u, ur.CheckoutPath, repo.ClonePath, ur.Branch)
	if errors.Is(err, git.ErrConflict) {
		return fmt.Errorf("%s: %s on GitHub has %d commit(s) this round does not, and merging them conflicts: merge refs/remotes/pr/%s in %s, then retry", repo.FullName, ur.Branch, n, ur.Branch, ur.CheckoutPath)
	}
	if err != nil {
		return fmt.Errorf("bring in the commits pushed to %s on GitHub: %w", ur.Branch, err)
	}
	if n > 0 {
		p.activity(ctx, u.ID, "system", "publish", fmt.Sprintf("%s: merged %d commit(s) pushed to the branch on GitHub", repo.FullName, n), nil)
	}
	if err := p.Git.PushBranchWith(ctx, ur.CheckoutPath, repo.CloneUrl, ur.Branch, p.credentialArgs(repo.CloneUrl)); err != nil {
		return fmt.Errorf("push %s to %s: %w", ur.Branch, repo.FullName, err)
	}
	return nil
}

func (p *Pipeline) credentialArgs(url string) []string {
	if !strings.HasPrefix(url, "https://") {
		return nil
	}
	gh := p.Config.GHBin
	if gh == "" {
		gh = "gh"
	}
	return []string{"-c", "credential.helper=", "-c", "credential.helper=!" + gh + " auth git-credential"}
}

// prText is a pull request's title and description as the development run
// wrote them, following the repository's conventions.
type prText struct {
	Title string
	Body  string
}

// prContext is what all the pull requests of a unit are written from.
type prContext struct {
	Spec   SpecMeta
	Report developOutput
	Draft  bool
	Issues []db.UnitIssue
}

func (p *Pipeline) prContextFor(ctx context.Context, u db.Unit) (prContext, error) {
	project, err := p.Store.Q.GetProject(ctx, u.ProjectID)
	if err != nil {
		return prContext{}, err
	}
	pc := prContext{Report: p.developReport(ctx, u), Draft: domain.ParseProjectSettings(project.Settings).DraftPRs}
	if doc, err := p.Store.Q.LatestDocument(ctx, db.LatestDocumentParams{UnitID: u.ID, Kind: DocSpec}); err == nil {
		_ = json.Unmarshal([]byte(doc.Meta), &pc.Spec)
	}
	pc.Issues, _ = p.Store.Q.ListUnitIssues(ctx, u.ID)
	return pc, nil
}

// ensurePR returns the branch's pull request, opening it if there is none,
// and otherwise brings its title and description up to date. With siblings
// set, the description links them.
func (p *Pipeline) ensurePR(ctx context.Context, u db.Unit, ur db.ListUnitReposRow, pc prContext, siblings []db.ListUnitReposRow) (int, string, error) {
	text := pc.Report.pullRequest(ur)
	body, err := os.CreateTemp("", "tfy-pr-*.md")
	if err != nil {
		return 0, "", err
	}
	defer os.Remove(body.Name())
	if _, err := body.WriteString(prBody(u, ur, pc, text.Body, siblings)); err != nil {
		return 0, "", err
	}
	body.Close()
	title := strings.TrimSpace(text.Title)
	if title == "" {
		title = u.Title
	}

	existing, err := p.GH.PRForBranch(ctx, ur.FullName, ur.Branch)
	if err != nil {
		return 0, "", err
	}
	if existing != nil {
		if siblings != nil || existing.State == "OPEN" {
			if title == existing.Title || strings.TrimSpace(text.Title) == "" {
				title = ""
			}
			if err := p.GH.PREdit(ctx, ur.FullName, existing.Number, title, body.Name()); err != nil {
				return 0, "", err
			}
		}
		return existing.Number, existing.URL, nil
	}
	url, err := p.GH.PRCreate(ctx, ur.FullName, ur.DefaultBranch, ur.Branch, title, body.Name(), pc.Draft)
	if err != nil {
		return 0, "", err
	}
	return prNumber(url), url, nil
}

// refreshPullRequests rewrites the descriptions of the unit's open pull
// requests, after the issues linked to it changed.
func (p *Pipeline) refreshPullRequests(ctx context.Context, u db.Unit) {
	urs, err := p.Store.Q.ListUnitRepos(ctx, u.ID)
	if err != nil {
		return
	}
	var open []db.ListUnitReposRow
	for _, ur := range targetsOf(urs) {
		if ur.PrNumber > 0 && ur.PrState == "open" && ur.Branch != "" {
			open = append(open, ur)
		}
	}
	if len(open) == 0 {
		return
	}
	pc, err := p.prContextFor(ctx, u)
	if err != nil {
		return
	}
	var siblings []db.ListUnitReposRow
	if all := p.prSiblings(ctx, u); len(all) > 1 {
		siblings = all
	}
	for _, ur := range open {
		if _, _, err := p.ensurePR(ctx, u, ur, pc, siblings); err != nil {
			p.activity(ctx, u.ID, "system", "pr", fmt.Sprintf("could not update the description of %s#%d: %v", ur.FullName, ur.PrNumber, err), nil)
		}
	}
}

func prNumber(url string) int {
	i := strings.LastIndex(url, "/")
	n, _ := strconv.Atoi(url[i+1:])
	return n
}

// prBody is the description Claude wrote, or, when it wrote none, a summary
// with the acceptance criteria. The references to the linked issues follow,
// then links to the other pull requests of a change across repositories,
// and an invisible marker that ties the pull request to its unit.
func prBody(u db.Unit, ur db.ListUnitReposRow, pc prContext, written string, siblings []db.ListUnitReposRow) string {
	var desc strings.Builder
	if written = strings.TrimSpace(written); written != "" {
		desc.WriteString(written)
	} else {
		summary := pc.Spec.Summary
		if summary == "" {
			summary = u.Summary
		}
		if summary != "" {
			desc.WriteString(summary + "\n\n")
		}
		if len(pc.Spec.AcceptanceCriteria) > 0 {
			desc.WriteString("### Acceptance criteria\n\n")
			for _, c := range pc.Spec.AcceptanceCriteria {
				fmt.Fprintf(&desc, "- [ ] **%s** %s\n", c.ID, c.Text)
			}
		}
	}
	text, refs := issueReferences(strings.TrimSpace(desc.String()), ur.FullName, pc.Issues)
	var b strings.Builder
	if text != "" {
		b.WriteString(text + "\n\n")
	}
	if len(refs) > 0 {
		b.WriteString(strings.Join(refs, "\n") + "\n\n")
	}
	var others []string
	for _, s := range siblings {
		if s.RepoID != ur.RepoID && s.PrUrl != "" {
			others = append(others, fmt.Sprintf("- %s: %s", s.FullName, s.PrUrl))
		}
	}
	if len(others) > 0 {
		b.WriteString("### Part of a change across repositories\n\n" + strings.Join(others, "\n") + "\n\n")
	}
	fmt.Fprintf(&b, "<!-- tfy:%s -->\n", domain.Label(u.Seq))
	return b.String()
}

// developOutput is the development run's structured output.
type developOutput struct {
	Summary string `json:"summary"`
	// Needs is what the run could not get itself and a person must give.
	Needs []string `json:"needs"`
	Repos []struct {
		Repo        string `json:"repo"`
		Changed     bool   `json:"changed"`
		TestsRun    bool   `json:"tests_run"`
		TestsPassed bool   `json:"tests_passed"`
		Notes       string `json:"notes"`
		PRTitle     string `json:"pr_title"`
		PRBody      string `json:"pr_body"`
	} `json:"repos"`
}

// developReport is what the unit's last development run returned.
func (p *Pipeline) developReport(ctx context.Context, u db.Unit) developOutput {
	var out developOutput
	if run, err := p.Store.Q.LastSessionRun(ctx, db.LastSessionRunParams{UnitID: store.NullString(u.ID), Kind: "develop"}); err == nil {
		_ = json.Unmarshal([]byte(run.Result), &out)
	}
	return out
}

// needs are the items the run needs from a person, without blank ones.
func (o developOutput) needs() []string {
	var out []string
	for _, n := range o.Needs {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// pullRequest is the title and description the run wrote for a repository,
// named by directory or by owner/name.
func (o developOutput) pullRequest(ur db.ListUnitReposRow) prText {
	for _, r := range o.Repos {
		name := strings.TrimSuffix(strings.TrimSpace(r.Repo), "/")
		if strings.EqualFold(name, dirOf(ur)) || strings.EqualFold(name, ur.FullName) {
			return prText{Title: r.PRTitle, Body: r.PRBody}
		}
	}
	return prText{}
}
