package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/guard"
	"github.com/raulsh/tfy/internal/store"
	"github.com/raulsh/tfy/internal/store/db"
)

func (h *harness) addCodex(id, key string) {
	h.t.Helper()
	in := AccountInput{ID: id, Name: id, CLI: domain.CLICodex, Kind: domain.AccountMachine}
	if key != "" {
		in.Kind, in.Secret = domain.AccountAPIKey, &key
	}
	if _, err := h.p.CreateAccount(context.Background(), in); err != nil {
		h.t.Fatal(err)
	}
}

func TestMixedCLIStages(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.addCodex("work", "test-key")
	h.commitToRemote("acme/app", map[string]string{"AGENTS.md": "Codex checkout guidance", "CLAUDE.md": "Claude checkout guidance"})
	t.Setenv("ANTHROPIC_API_KEY", "wrong")
	t.Setenv("CODEX_API_KEY", "wrong")
	t.Setenv("GH_TOKEN", "wrong")
	pr := h.project()
	h.useAccounts(pr, domain.RunSettings{Accounts: []string{"work", "machine"}, Stages: domain.RunOverrides{
		"define": {Account: "work", Model: "gpt-6-luna", Effort: "low"},
		"plan":   {Account: "machine"},
	}})
	u, err := h.p.CreateUnit(ctx, CreateUnitInput{ProjectID: pr.ID, Kind: "bugfix", Title: "Report degraded health"})
	if err != nil {
		t.Fatal(err)
	}
	act := func(action string, feedback string, state domain.State) {
		t.Helper()
		if _, err := h.p.Act(ctx, u.ID, action, ActionInput{Actor: "ana", Feedback: feedback}); err != nil {
			t.Fatal(err)
		}
		u = h.waitState(u.ID, state)
	}
	args := func(kind string) []string {
		var list []string
		if err := json.Unmarshal([]byte(h.read(filepath.Join(h.control, "args-"+kind+".json"))), &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	checkPrompt := func(kind string, parts ...string) {
		t.Helper()
		s := h.read(filepath.Join(h.control, "prompt-"+kind+".txt"))
		for _, part := range parts {
			if !strings.Contains(s, part) {
				t.Errorf("%s missing %q in %s", kind, part, s)
			}
		}
	}
	u = h.waitState(u.ID, domain.StateDefinitionReview)
	if d := h.latest(u.ID, DocRequirement); d.Author != "codex" || h.p.editedByUser(ctx, u, DocRequirement) {
		t.Errorf("Codex draft mistaken for a user edit: %+v", d)
	}
	if env := h.runEnv("define"); !slices.Contains(env, "CODEX_API_KEY=test-key") || strings.Contains(strings.Join(env, "\n"), "=wrong") || len(credentials(env)) != 0 {
		t.Error("wrong account environment")
	}
	act(ActionIterate, "mention status page", domain.StateDefinitionReview)
	rs := h.runs(u.ID, "define")
	if len(rs) != 2 || rs[0].Engine != "codex" || rs[0].SessionID == "" || rs[0].SessionID == rs[1].SessionID || rs[1].ParentRunID != rs[0].ID || flagValue(args("define"), "fork") != rs[0].SessionID || rs[1].InputTokens != 50 || rs[1].OutputTokens != 20 || rs[1].Effort != "low" || rs[1].Model != "gpt-6-luna" {
		t.Fatalf("Codex sessions: %+v", rs)
	}
	// A tool call and private reasoning in the same session must not transfer.
	hidden := `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"hidden-1"},{"type":"tool_use","input":{"command":"hidden-2"}}]}}`
	if err := h.st.Q.InsertRunEvent(ctx, db.InsertRunEventParams{RunID: rs[1].ID, Seq: 200, At: store.Now(), Type: "assistant", Payload: hidden}); err != nil {
		t.Fatal(err)
	}
	act(ActionMarkReady, "", domain.StateSpecReview)
	if strings.Contains(h.read(filepath.Join(h.control, "prompt-plan.txt")), "hidden-") {
		t.Error("handoff included tool or thinking blocks")
	}
	checkPrompt("plan", "<run-context>", "I checked the health endpoint.", "mention status page", "Health should say degraded.")
	if h.latest(u.ID, DocSpec).Author != "claude" || flagValue(args("plan"), "--resume") != "" {
		t.Error("expected a fresh Claude plan")
	}
	act(ActionApproveSpec, "", domain.StateAwaitingMerge)
	checkPrompt("develop", "<run-context>", "Return 200 degraded.")
	if memory := h.read(filepath.Join(u.WorkspacePath, "AGENTS.md")); !strings.Contains(memory, "Codex checkout guidance") || strings.Contains(memory, "Claude checkout guidance") {
		t.Error("incorrect Codex instructions", memory)
	}
	if rs := h.runs(u.ID, "develop"); len(rs) != 1 || rs[0].Model != "" || rs[0].PermissionMode != "workspace-write" || rs[0].Engine != "codex" {
		t.Fatalf("unexpected develop run: %+v", rs)
	}
	if h.latest(u.ID, DocReview).Author != "codex" {
		t.Error("wrong reviewer")
	}
	if _, err := h.p.SetRunOverrides(ctx, u.ID, domain.RunOverrides{"develop": {Account: "machine"}}, "ana"); err != nil {
		t.Fatal(err)
	}
	act(ActionIterate, "add a diagnostic", domain.StateAwaitingMerge)
	checkPrompt("develop", "Acceptance criteria:", "add a diagnostic", "<run-context>", "I checked the health endpoint.")
	if rs := h.runs(u.ID, "develop"); len(rs) != 2 || rs[1].Engine != "claude" || rs[1].ParentRunID != "" || flagValue(args("develop"), "--resume") != "" || rs[1].CostUsd != 0.01 {
		t.Errorf("incompatible session carried over: %+v", rs)
	}
	checkPrompt("review", "<run-context>", "add a diagnostic")
	act(ActionMerge, "", domain.StateDone)
	h.waitDoc(u.ID, DocRetrospective, 1)
	for _, kind := range []string{"review", "merge", "release", "learn"} {
		if rs := h.runs(u.ID, kind); len(rs) == 0 || rs[0].Engine != "codex" || rs[0].Status != "succeeded" {
			t.Errorf("%s: %+v", kind, rs)
		}
	}
}

func TestCodexAccountLimitAndSwitch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.addCodex("first", "limited")
	h.addCodex("second", "")
	pr := h.project()
	h.useAccounts(pr, domain.RunSettings{Accounts: []string{"first", "machine", "second"}})
	if err := h.p.checkOverrides(ctx, pr.ID, domain.RunOverrides{"review": {Model: "opus"}}); err == nil {
		t.Error("accepted Claude model on inherited Codex account")
	}
	res, err := h.p.TestAccount(ctx, "second", true)
	if err != nil || !res.LoggedIn || res.Probe == nil || res.Probe.Reply != "ok" {
		t.Fatalf("account test: %+v %v", res, err)
	}
	u, err := h.p.CreateUnit(ctx, CreateUnitInput{ProjectID: pr.ID, Title: "Report degraded health"})
	if err != nil {
		t.Fatal(err)
	}
	u = h.waitState(u.ID, domain.StateDefinitionReview)
	rs := h.runs(u.ID, "define")
	if len(rs) != 2 || rs[0].Status != "rate_limited" || rs[1].AccountID != "second" || rs[1].ParentRunID != "" {
		t.Fatalf("same CLI failover: %+v", rs)
	}
	if env := h.runEnv("define"); !slices.Contains(env, "CODEX_HOME="+os.Getenv("CODEX_HOME")) || strings.Contains(strings.Join(env, "\n"), "CODEX_API_KEY=") {
		t.Error("machine login mixed with API key")
	}
	if _, err := h.p.SetRunOverrides(ctx, u.ID, domain.RunOverrides{"define": {Account: "machine"}}, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.p.Act(ctx, u.ID, ActionIterate, ActionInput{Feedback: "Keep the previous examples."}); err != nil {
		t.Fatal(err)
	}
	h.waitState(u.ID, domain.StateDefinitionReview)
	prompt := h.read(filepath.Join(h.control, "prompt-define.txt"))
	if !strings.Contains(prompt, "Report degraded health") || !strings.Contains(prompt, "Keep the previous examples.") || !strings.Contains(prompt, "<run-context>") {
		t.Errorf("incomplete handoff: %s", prompt)
	}
}

// The demo and the pipeline test exercise the same two event sources as exec.
func fakeCodexAgents(emit func(any), session, dir string, delay time.Duration) {
	log := func(h guard.CodexAnswer) {
		if err := h.Append(filepath.Join(dir, "guard.jsonl")); err != nil {
			panic(err)
		}
	}
	log(guard.CodexAnswer{Event: "PreToolUse", Tool: "spawn_agent"})
	emit(map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "collab_tool_call", "id": "spawn", "tool": "spawn_agent", "sender_thread_id": session,
		"receiver_thread_ids": []string{"worker"}, "prompt": "Check how the health endpoint reports a database outage.", "status": "completed",
	}})
	log(guard.CodexAnswer{AgentID: "worker", Event: "SubagentStart", AgentType: "explorer", Model: "fake-codex"})
	log(guard.CodexAnswer{AgentID: "worker", Event: "PreToolUse", Tool: "Bash", CallID: "inspect"})
	time.Sleep(delay)
	if controlLists("codex-agents", "unfinished") {
		return
	}
	log(guard.CodexAnswer{AgentID: "worker", Event: "PostToolUse", Tool: "Bash", CallID: "inspect"})
	log(guard.CodexAnswer{AgentID: "worker", Event: "SubagentStop", Report: "The health endpoint always returns ok."})
}

func TestCodexSubagentsFollowUnit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.addCodex("work", "test-key")
	pr := h.project()
	h.useAccounts(pr, domain.RunSettings{Accounts: []string{"work"}})
	h.setControl("codex-agents", "on")
	u, err := h.p.CreateUnit(ctx, CreateUnitInput{ProjectID: pr.ID, Title: "Check degraded health"})
	if err != nil {
		t.Fatal(err)
	}
	u = h.waitState(u.ID, domain.StateDefinitionReview)
	check := func(kind string, on bool) {
		t.Helper()
		args := h.read(filepath.Join(h.control, "args-"+kind+".json"))
		if strings.Contains(args, "agents.enabled=true") != on || strings.Contains(args, "agents.enabled=false") == on {
			t.Errorf("%s: wrong sub-agent setting", kind)
		}
		run := h.runs(u.ID, kind)[0]
		events, err := h.st.Q.ListRunEvents(ctx, db.ListRunEventsParams{RunID: run.ID, Lim: 100})
		if err != nil {
			t.Fatal(err)
		}
		var board agentBoard
		board.start(AgentRun{RunID: run.ID, Subagents: on}, u.WorkspacePath)
		waiting := false
		for _, e := range events {
			board.observe(run.ID, claude.ParseLine(int(e.Seq), []byte(e.Payload)), time.Now())
			waiting = waiting || board.snapshot(1).Runs[0].Main.Status == AgentWaiting
		}
		agents := board.snapshot(1).Runs[0].Agents
		if waiting != on || !on && len(agents) > 0 || on && len(agents) != 1 {
			t.Fatalf("%s: waiting=%t agents=%+v", kind, waiting, agents)
		}
		if on && (agents[0].Status != "completed" || agents[0].Type != "explorer" || agents[0].Model != "fake-codex" || agents[0].Report == "" || agents[0].ToolUses != 1) {
			t.Errorf("%s: waiting=%t agents=%+v", kind, waiting, agents)
		}
	}
	check("define", true)
	if _, err = h.p.SetSubagents(ctx, u.ID, false, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err = h.p.Act(ctx, u.ID, ActionMarkReady, ActionInput{}); err != nil {
		t.Fatal(err)
	}
	u = h.waitState(u.ID, domain.StateSpecReview)
	check("plan", false)
	if _, err = h.p.SetSubagents(ctx, u.ID, true, "dev"); err != nil {
		t.Fatal(err)
	}
	h.setControl("codex-agents", "on unfinished")
	if _, err = h.p.Act(ctx, u.ID, ActionApproveSpec, ActionInput{}); err != nil {
		t.Fatal(err)
	}
	h.waitIdle("unfinished development", func() bool { return !h.p.Busy(ctx, u.ID) })
	rs := h.runs(u.ID, "develop")
	if len(rs) != 1 || rs[0].Status != "failed" || !strings.Contains(rs[0].Reason, "incomplete sub-agent") || len(h.runs(u.ID, "review")) != 0 {
		t.Fatalf("incomplete development passed: %+v", rs)
	}
}

func TestCodexWorkspaceFailures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.addCodex("work", "test-key")
	pr := h.project()
	h.useAccounts(pr, domain.RunSettings{Accounts: []string{"work", "machine"}, Stages: domain.RunOverrides{"define": {Account: "machine"}}})
	u, err := h.p.CreateUnit(ctx, CreateUnitInput{ProjectID: pr.ID, Title: "Test workspace access"})
	if err != nil {
		t.Fatal(err)
	}
	u = h.waitState(u.ID, domain.StateDefinitionReview)
	act := func(action string) {
		t.Helper()
		if _, err := h.p.Act(ctx, u.ID, action, ActionInput{}); err != nil {
			t.Fatal(err)
		}
		h.waitIdle(action, func() bool { return !h.p.Busy(ctx, u.ID) })
	}
	h.setControl("no-document", "plan")
	act(ActionMarkReady)
	if runs := h.runs(u.ID, "plan"); len(runs) != 1 || runs[0].Status != "failed" || !strings.Contains(runs[0].Reason, "docs/spec.md") {
		t.Fatalf("missing spec: %+v", runs)
	}
	h.setControl("no-document", "")
	act(ActionRetry)
	u = h.waitState(u.ID, domain.StateSpecReview)
	h.setControl("disabled-code-mode", "review")
	act(ActionApproveSpec)
	u, err = h.st.Q.GetUnit(ctx, u.ID)
	if err != nil || u.State != string(domain.StateReviewing) || u.Attention != string(domain.AttentionFailed) || !strings.Contains(u.AttentionDetail, "workspace execution unavailable") {
		t.Fatalf("blocked review: %v %s %s", err, u.State, u.AttentionDetail)
	}
	if rs := h.runs(u.ID, "review"); len(rs) != 1 || rs[0].Status != "aborted" || len(h.runs(u.ID, "develop")) != 1 {
		t.Errorf("unexpected runs: %+v", rs)
	}
	if _, err = h.st.Q.LatestDocument(ctx, db.LatestDocumentParams{UnitID: u.ID, Kind: DocReview}); !store.IsNotFound(err) {
		t.Errorf("blocked review should not have been recorded: %v", err)
	}
}
