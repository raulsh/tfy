package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/git"
	"github.com/raulsh/tfy/internal/prompts"
	"github.com/raulsh/tfy/internal/store"
	"github.com/raulsh/tfy/internal/store/db"
)

type definePayload struct {
	Revision string `json:"revision,omitempty"`
	// Artifact is the file under docs/artifacts the revision is about.
	Artifact string `json:"artifact,omitempty"`
}

type planPayload struct {
	Revision string `json:"revision,omitempty"`
	Artifact string `json:"artifact,omitempty"`
}

type developPayload struct {
	Findings string `json:"findings,omitempty"`
	// RequestedBy names the person who asked for the changes in Findings,
	// when it was not the review run.
	RequestedBy string `json:"requested_by,omitempty"`
	// Needs are what the last run asked a person for, when Findings holds
	// the answer.
	Needs []string `json:"needs,omitempty"`
	Retry bool     `json:"retry,omitempty"`
}

// defineMeta is the define run's structured output.
type defineMeta struct {
	Title         string   `json:"title"`
	Kind          string   `json:"kind"`
	Summary       string   `json:"summary"`
	OpenQuestions []string `json:"open_questions"`
}

// SpecMeta is the plan run's structured output, stored with the spec.
type SpecMeta struct {
	Summary            string              `json:"summary"`
	TargetRepos        []string            `json:"target_repos"`
	AcceptanceCriteria []prompts.Criterion `json:"acceptance_criteria"`
	NewDependencies    []string            `json:"new_dependencies"`
}

func decodePayload[T any](job db.Job) T {
	var v T
	_ = json.Unmarshal([]byte(job.Payload), &v)
	return v
}

// define writes (or revises) the requirement.
func (p *Pipeline) define(ctx context.Context, job db.Job, u db.Unit) error {
	payload := decodePayload[definePayload](job)
	project, err := p.Store.Q.GetProject(ctx, u.ProjectID)
	if err != nil {
		return err
	}
	data := prompts.Define{
		Label:          domain.Label(u.Seq),
		Project:        project.Name,
		About:          project.Description,
		ProductContext: project.ProductContext,
		Kind:           u.Kind,
		Title:          u.Title,
		Description:    u.Description,
		Feedback:       p.unitFeedback(ctx, u),
		Issues:         promptIssues(p.unitIssues(ctx, u, true)),
		Revision:       payload.Revision,
		Artifact:       payload.Artifact,
		EditedByUser:   p.editedByUser(ctx, u, DocRequirement),
	}
	req := runRequest{Unit: u, Kind: "define", Schema: prompts.Schema("define")}
	if payload.Revision != "" {
		if prev, err := p.Store.Q.LastSessionRun(ctx, db.LastSessionRunParams{UnitID: store.NullString(u.ID), Kind: "define"}); err == nil {
			req.Resume = &prev
		}
		initial := data
		initial.Revision = ""
		if req.Background, _, err = prompts.Render("define", initial); err != nil {
			return err
		}
	}
	if req.Prompt, req.PromptVersion, err = prompts.Render("define", data); err != nil {
		return err
	}
	// Define runs have no checkouts; the system prompt names none.
	if req.System, err = systemPrompt(nil); err != nil {
		return err
	}
	run, out, err := p.runAgent(ctx, req)
	if err != nil {
		return err
	}
	if out.Status != "succeeded" {
		return p.runFailed(ctx, u, run, out)
	}
	var meta defineMeta
	_ = json.Unmarshal([]byte(run.Result), &meta)
	if _, err := p.snapshotDoc(ctx, u, DocRequirement, run.Result, run); err != nil {
		return err
	}
	if err := p.snapshotArtifacts(ctx, u, run.Engine, run.ID); err != nil {
		return err
	}
	// A person named a developer's unit, and an issue names its own; only
	// units from Slack take the title and kind the requirement suggests.
	title, kind := u.Title, u.Kind
	named := u.Origin == string(domain.OriginDeveloper) || u.Origin == string(domain.OriginGitHubIssue)
	if !named && strings.TrimSpace(meta.Title) != "" {
		title = meta.Title
	}
	if k, err := domain.ParseKind(meta.Kind); err == nil && meta.Kind != "" && !named {
		kind = string(k)
	}
	summary := strings.TrimSpace(meta.Summary)
	if summary == "" {
		summary = u.Summary
	}
	if err := p.Store.Q.UpdateUnitDetails(ctx, db.UpdateUnitDetailsParams{Title: title, Kind: kind, Summary: summary, Now: store.Now(), ID: u.ID}); err != nil {
		return err
	}
	_, err = p.transition(ctx, u, domain.StateDefinitionReview, run.Engine, "requirement drafted")
	return err
}

// plan explores the repositories and writes (or revises) the spec.
func (p *Pipeline) plan(ctx context.Context, job db.Job, u db.Unit) error {
	payload := decodePayload[planPayload](job)
	urs, err := p.ensureCheckouts(ctx, u)
	if err != nil {
		return err
	}
	data := prompts.Plan{
		Label:        domain.Label(u.Seq),
		Title:        u.Title,
		Repos:        promptRepos(urs, ""),
		Issues:       promptIssues(p.unitIssues(ctx, u, true)),
		Revision:     payload.Revision,
		Artifact:     payload.Artifact,
		EditedByUser: p.editedByUser(ctx, u, DocSpec),
	}
	req := runRequest{Unit: u, Kind: "plan", Schema: prompts.Schema("plan")}
	if payload.Revision != "" {
		if prev, err := p.Store.Q.LastSessionRun(ctx, db.LastSessionRunParams{UnitID: store.NullString(u.ID), Kind: "plan"}); err == nil {
			req.Resume = &prev
		}
		initial := data
		initial.Revision = ""
		if req.Background, _, err = prompts.Render("plan", initial); err != nil {
			return err
		}
	}
	if req.Prompt, req.PromptVersion, err = prompts.Render("plan", data); err != nil {
		return err
	}
	if req.System, err = systemPrompt(urs); err != nil {
		return err
	}
	run, out, err := p.runAgent(ctx, req)
	if err != nil {
		return err
	}
	if out.Status != "succeeded" {
		return p.runFailed(ctx, u, run, out)
	}
	var meta SpecMeta
	if err := json.Unmarshal([]byte(run.Result), &meta); err != nil {
		return fmt.Errorf("the plan run returned no usable structured output: %w", err)
	}
	if _, err := p.snapshotDoc(ctx, u, DocSpec, run.Result, run); err != nil {
		return err
	}
	if err := p.snapshotArtifacts(ctx, u, run.Engine, run.ID); err != nil {
		return err
	}
	if err := p.markTargets(ctx, u, urs, meta.TargetRepos); err != nil {
		return err
	}
	_, err = p.transition(ctx, u, domain.StateSpecReview, run.Engine, "specification drafted")
	return err
}

// markTargets flags the checkouts the spec says must change. Names may be
// directory names or owner/name.
func (p *Pipeline) markTargets(ctx context.Context, u db.Unit, urs []db.ListUnitReposRow, targets []string) error {
	matched := 0
	for _, ur := range urs {
		is := slices.ContainsFunc(targets, func(t string) bool {
			t = strings.TrimSuffix(strings.TrimSpace(t), "/")
			return strings.EqualFold(t, dirOf(ur)) || strings.EqualFold(t, ur.FullName)
		})
		if is {
			matched++
		}
		if err := p.Store.Q.SetUnitRepoTarget(ctx, db.SetUnitRepoTargetParams{IsTarget: is, Now: store.Now(), UnitID: u.ID, RepoID: ur.RepoID}); err != nil {
			return err
		}
	}
	if matched == 0 && len(urs) == 1 {
		return p.Store.Q.SetUnitRepoTarget(ctx, db.SetUnitRepoTargetParams{IsTarget: true, Now: store.Now(), UnitID: u.ID, RepoID: urs[0].RepoID})
	}
	if matched == 0 {
		return fmt.Errorf("the spec names no known target repository (got %v)", targets)
	}
	return nil
}

func targetsOf(urs []db.ListUnitReposRow) []db.ListUnitReposRow {
	var out []db.ListUnitReposRow
	for _, ur := range urs {
		if ur.IsTarget {
			out = append(out, ur)
		}
	}
	return out
}

// develop puts each target checkout on the unit's branch and lets the agent
// implement the spec. It commits locally; publish pushes.
func (p *Pipeline) develop(ctx context.Context, job db.Job, u db.Unit) error {
	payload := decodePayload[developPayload](job)
	urs, err := p.ensureCheckouts(ctx, u)
	if err != nil {
		return err
	}
	targets := targetsOf(urs)
	if len(targets) == 0 {
		return fmt.Errorf("the spec marks no repository to change")
	}
	// A repository whose pull request merged is done: later rounds leave it
	// alone.
	if targets = slices.DeleteFunc(targets, merged); len(targets) == 0 {
		return fmt.Errorf("every pull request of this unit is merged; open a follow-up for further changes")
	}
	spec, err := p.Store.Q.LatestDocument(ctx, db.LatestDocumentParams{UnitID: u.ID, Kind: DocSpec})
	if err != nil {
		return fmt.Errorf("there is no approved spec")
	}
	var meta SpecMeta
	_ = json.Unmarshal([]byte(spec.Meta), &meta)
	// The spec file is what the agent reads; keep it in step with the
	// approved version.
	if err := writeDoc(u, DocSpec, spec.Content); err != nil {
		return err
	}

	existingBranch := slices.ContainsFunc(targets, func(ur db.ListUnitReposRow) bool { return ur.Branch != "" })
	branch, err := p.unitBranch(ctx, u, targets)
	if err != nil {
		return err
	}
	var unmerged []string
	for _, ur := range targets {
		if err := p.prepareBranch(ctx, u, ur, branch); err != nil {
			return err
		}
		conflict, err := p.catchUpBeforeRun(ctx, u, ur, branch)
		if err != nil {
			return err
		}
		if conflict {
			unmerged = append(unmerged, dirOf(ur))
		}
	}
	// The other checkouts serve as dependencies: bring their default
	// branches and tags up to date.
	p.refreshDependencies(ctx, urs, targets)

	data := prompts.Develop{
		Label:           domain.Label(u.Seq),
		Title:           u.Title,
		Branch:          branch,
		Targets:         promptRepos(targets, branch),
		Criteria:        meta.AcceptanceCriteria,
		NewDependencies: meta.NewDependencies,
		Issues:          promptIssues(p.unitIssues(ctx, u, false)),
		Findings:        payload.Findings,
		RequestedBy:     payload.RequestedBy,
		Needs:           payload.Needs,
	}
	req := runRequest{Unit: u, Kind: "develop", Schema: prompts.Schema("develop")}
	for _, ur := range targets {
		req.Trusted = append(req.Trusted, dirOf(ur))
	}
	if payload.Findings != "" {
		if prev, err := p.Store.Q.LastSessionRun(ctx, db.LastSessionRunParams{UnitID: store.NullString(u.ID), Kind: "develop"}); err == nil {
			req.Resume = &prev
		}
		initial := data
		initial.Findings, initial.Needs = "", nil
		if req.Background, _, err = prompts.Render("develop", initial); err != nil {
			return err
		}
	}
	if req.Prompt, req.PromptVersion, err = prompts.Render("develop", data); err != nil {
		return err
	}
	if payload.Retry {
		req.Prompt += "\nAn earlier attempt was interrupted, so the branch may already hold part of the work. Check `git -C <dir> log base/<branch>..HEAD` and `git -C <dir> status` first, and continue from there.\n"
	} else if existingBranch && payload.Findings == "" {
		req.Prompt += "\nThis branch already exists from an earlier attempt, so it may hold previous work. Check `git -C <dir> log base/<branch>..HEAD` and `git -C <dir> status` first, and update it to match the current docs/spec.md.\n"
	}
	req.Prompt += unmergedNote(unmerged, branch)
	if req.System, err = systemPrompt(urs); err != nil {
		return err
	}
	run, out, err := p.runAgent(ctx, req)
	if err != nil {
		return err
	}
	if out.Status != "succeeded" {
		return p.runFailed(ctx, u, run, out)
	}
	if u, err = p.transition(ctx, u, domain.StatePublishing, run.Engine, "implementation committed"); err != nil {
		return err
	}
	return p.enqueue(ctx, JobPublish, u, nil)
}

// refreshDependencies updates the base branch and tags of every checkout
// that is not about to be changed, from GitHub, so a development round can
// depend on what was merged. Failures only cost freshness.
func (p *Pipeline) refreshDependencies(ctx context.Context, urs, targets []db.ListUnitReposRow) {
	for _, ur := range urs {
		if slices.ContainsFunc(targets, func(t db.ListUnitReposRow) bool { return t.RepoID == ur.RepoID }) || ur.CheckoutPath == "" {
			continue
		}
		repo, err := p.Store.Q.GetRepo(ctx, ur.RepoID)
		if err == nil {
			repo, err = p.syncManagedClone(ctx, repo)
		}
		if err == nil {
			err = p.Git.FetchInto(ctx, ur.CheckoutPath, repo.ClonePath, "refs/heads/"+repo.DefaultBranch, "refs/remotes/base/"+repo.DefaultBranch)
		}
		if err == nil {
			err = p.Git.FetchTags(ctx, ur.CheckoutPath, repo.ClonePath)
		}
		if err != nil {
			p.Log.Warn("refresh a dependency checkout", "repo", ur.FullName, "error", err)
		}
	}
}

// unitBranch is the branch of the unit's change: the one earlier rounds
// used, or a new name from the project's branch template.
func (p *Pipeline) unitBranch(ctx context.Context, u db.Unit, targets []db.ListUnitReposRow) (string, error) {
	for _, ur := range targets {
		if ur.Branch != "" {
			return ur.Branch, nil
		}
	}
	project, err := p.Store.Q.GetProject(ctx, u.ProjectID)
	if err != nil {
		return "", err
	}
	return domain.BranchName(domain.ParseProjectSettings(project.Settings).BranchTemplate, u.Seq, u.Kind, u.Title), nil
}

// unmergedNote tells a run which checkouts must still merge the commits
// pushed to the branch on GitHub, which catchUpBeforeRun could not.
func unmergedNote(dirs []string, branch string) string {
	if len(dirs) == 0 {
		return ""
	}
	return fmt.Sprintf("\nThe branch on GitHub has commits these checkouts do not, and merging them conflicts: %s. Merge them first with `git -C <dir> merge pr/%s` and resolve the conflicts, keeping their intent, so the push includes them.\n", strings.Join(dirs, ", "), branch)
}

// prepareBranch refreshes base/<default> from the managed clone and checks
// out the unit's branch, creating it at the current commit the first time.
func (p *Pipeline) prepareBranch(ctx context.Context, u db.Unit, ur db.ListUnitReposRow, branch string) error {
	repo, err := p.Store.Q.GetRepo(ctx, ur.RepoID)
	if err != nil {
		return err
	}
	if repo, err = p.syncManagedClone(ctx, repo); err != nil {
		return err
	}
	if err := p.Git.FetchInto(ctx, ur.CheckoutPath, repo.ClonePath, "refs/heads/"+repo.DefaultBranch, "refs/remotes/base/"+repo.DefaultBranch); err != nil {
		return fmt.Errorf("refresh base of %s: %w", repo.FullName, err)
	}
	if err := p.Git.FetchTags(ctx, ur.CheckoutPath, repo.ClonePath); err != nil {
		return fmt.Errorf("refresh the tags of %s: %w", repo.FullName, err)
	}
	if err := p.Git.SwitchBranch(ctx, ur.CheckoutPath, branch, "HEAD"); err != nil {
		return fmt.Errorf("check out %s in %s: %w", branch, repo.FullName, err)
	}
	return p.Store.Q.SetUnitRepoBranch(ctx, db.SetUnitRepoBranchParams{Branch: branch, Now: store.Now(), UnitID: u.ID, RepoID: ur.RepoID})
}

// catchUpBeforeRun brings commits pushed to the branch on GitHub into a
// prepared checkout, so the round builds on them. conflict reports that they
// are left at pr/<branch> for the run to merge. A checkout with work in
// progress (a retried run) is left alone: publish catches up before it
// pushes.
func (p *Pipeline) catchUpBeforeRun(ctx context.Context, u db.Unit, ur db.ListUnitReposRow, branch string) (conflict bool, err error) {
	if dirty, err := p.Git.Dirty(ctx, ur.CheckoutPath); err != nil || dirty {
		return false, err
	}
	repo, err := p.Store.Q.GetRepo(ctx, ur.RepoID)
	if err != nil {
		return false, err
	}
	n, err := p.catchUp(ctx, u, ur.CheckoutPath, repo.ClonePath, branch)
	if errors.Is(err, git.ErrConflict) {
		p.activity(ctx, u.ID, "system", "publish", fmt.Sprintf("%s: %d commit(s) pushed to the branch on GitHub conflict with the checkout; the run merges them", repo.FullName, n), nil)
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("bring in the commits pushed to %s in %s: %w", branch, repo.FullName, err)
	}
	if n > 0 {
		p.activity(ctx, u.ID, "system", "publish", fmt.Sprintf("%s: brought in %d commit(s) pushed to the branch on GitHub", repo.FullName, n), nil)
	}
	return false, nil
}
