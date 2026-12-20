package codex

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/guard"
)

func TestAgentSettings(t *testing.T) {
	for stage, p := range claude.Profiles {
		for _, on := range []bool{true, false} {
			s := &claude.Spec{}
			p.Apply(s)
			if on {
				s.Tools = append(s.Tools, claude.AgentTool)
			}
			r := Runner{Stage: stage, RunDir: t.TempDir(), GuardCommand: "guard"}
			args, err := r.args(s)
			if err != nil {
				t.Fatal(err)
			}
			want := p.Subagents && on
			if slices.Contains(args, "agents.enabled=true") != want || slices.Contains(args, "agents.enabled=false") == want {
				t.Errorf("stage %s, enabled=%t: %v", stage, on, args)
			}
			for _, flag := range []string{"hooks.SubagentStart=", "hooks.SubagentStop=", "hooks.PostToolUse=", "--codex-subagents", "wait for every sub-agent"} {
				if strings.Contains(strings.Join(args, " "), flag) != want {
					t.Errorf("%s on %s, enabled=%t", flag, stage, on)
				}
			}
		}
	}
}

type agentRun struct {
	*testing.T
	decoder
	events []claude.Event
}

func newAgentRun(t *testing.T) *agentRun {
	t.Helper()
	r := &agentRun{T: t, decoder: decoder{spec: &claude.Spec{}, agents: newAgents(), journal: filepath.Join(t.TempDir(), "guard.jsonl")}}
	r.read(`{"type":"thread.started","thread_id":"main"}`)
	return r
}

func (r *agentRun) write(h guard.CodexAnswer) {
	r.Helper()
	if err := h.Append(r.journal); err != nil {
		r.Fatal(err)
	}
}

func (r *agentRun) read(line string) {
	r.Helper()
	events, err := r.decode([]byte(line))
	if err != nil {
		r.Fatal(err)
	}
	r.events = append(r.events, events...)
}

func (r *agentRun) spawn(id string) {
	r.Helper()
	r.write(guard.CodexAnswer{Tool: "spawn_agent", Event: "PreToolUse"})
	r.write(guard.CodexAnswer{AgentID: id, Event: "SubagentStart", AgentType: "worker", Model: "test-model"})
	r.read(`{"type":"item.completed","item":{"id":"spawn-` + id + `","type":"collab_tool_call","sender_thread_id":"main","tool":"spawn_agent","receiver_thread_ids":["` + id + `"],"prompt":"Check tests","status":"completed"}}`)
}

func (r *agentRun) finish() *claude.Result {
	r.Helper()
	r.read(`{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"parent answer"}}`)
	r.read(`{"type":"turn.completed"}`)
	res, ok := r.events[len(r.events)-1].Result()
	if !ok {
		r.Fatal("missing result")
	}
	return res
}

func TestParallelAgents(t *testing.T) {
	r := newAgentRun(t)
	for _, id := range []string{"a", "b"} {
		r.spawn(id)
		r.write(guard.CodexAnswer{AgentID: id, Tool: "Bash", Event: "PreToolUse", CallID: "one"})
	}
	for _, id := range []string{"b", "a"} {
		r.write(guard.CodexAnswer{AgentID: id, Tool: "Bash", Event: "PostToolUse", CallID: "one"})
		r.write(guard.CodexAnswer{AgentID: id, Event: "SubagentStop", Report: "result " + id})
	}
	res := r.finish()
	if res.IsError || res.Result != "parent answer" {
		t.Fatalf("%+v", res)
	}
	var started, finished []string
	for _, e := range r.events {
		if task, ok := e.Task(); ok {
			switch e.Subtype {
			case claude.SubTaskStarted:
				started = append(started, task.TaskID)
			case claude.SubTaskNotification:
				finished = append(finished, task.Summary)
			}
		}
	}
	if !slices.Equal(started, []string{"a", "b"}) || !slices.Equal(finished, []string{"result b", "result a"}) {
		t.Errorf("start=%v finish=%v", started, finished)
	}
}

func TestAgentFailureBeatsParentSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		limit       bool
	}{
		{"still running", "running", false},
		{"missing stop hook", "completed", false},
		{"failed", "errored", false},
		{"limit", "errored", true},
		{"stopped", "shutdown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRun(t)
			r.spawn("a")
			msg := "error"
			if tc.limit {
				msg = "You’ve hit your usage limit."
			}
			r.read(`{"type":"item.completed","item":{"type":"collab_tool_call","id":"wait","tool":"wait","sender_thread_id":"main","receiver_thread_ids":["a"],"agents_states":{"a":{"status":"` + tc.state + `","message":"` + msg + `"}}}}`)
			if res := r.finish(); !res.IsError || (res.APIErrorStatus == 429) != tc.limit {
				t.Errorf("%+v", res)
			}
		})
	}
}

func TestAgentFollowup(t *testing.T) {
	r := newAgentRun(t)
	r.spawn("a")
	r.write(guard.CodexAnswer{AgentID: "a", Event: "SubagentStop", Report: "old answer"})
	r.write(guard.CodexAnswer{Tool: "multi_agent_v1send_input", Target: "a", CallID: "second", Event: "PreToolUse"})
	r.read(`{"type":"item.completed","item":{"type":"collab_tool_call","id":"send","tool":"send_input","sender_thread_id":"main","receiver_thread_ids":["a"],"agents_states":{"a":{"status":"completed","message":"old answer"}}}}`)
	if r.agents.problem() == "" {
		t.Error("stale completion counted for follow-up")
	}
	r.write(guard.CodexAnswer{AgentID: "a", Event: "SubagentStop", Report: "new answer"})
	if res := r.finish(); res.IsError {
		t.Errorf("%+v", res)
	}
	started, resumed := 0, 0
	for _, ev := range r.events {
		if ev.Subtype == claude.SubTaskStarted {
			started++
		}
		if task, ok := ev.Task(); ok && task.Status == "running" && task.TaskID == "a" {
			resumed++
		}
	}
	if started != 1 || resumed != 1 {
		t.Errorf("started %d, resumed %d", started, resumed)
	}
}

func TestChildGuardIsolation(t *testing.T) {
	for _, which := range []string{"parent", "sibling", "denied", "missing", "disabled"} {
		t.Run(which, func(t *testing.T) {
			r := newAgentRun(t)
			r.spawn("a")
			r.spawn("b")
			line := `{"type":"item.started","item":{"id":"x","type":"command_execution","command":"echo hello"}}`
			h := guard.CodexAnswer{AgentID: "a", Tool: "Bash", Event: "PreToolUse", CallID: "same"}
			if which == "denied" {
				h.Reason = "blocked"
			}
			r.write(h)
			switch which {
			case "sibling", "denied", "missing":
				h.Event = "PostToolUse"
				h.Reason = ""
				if which == "sibling" {
					h.AgentID = "b"
				}
				if which == "missing" {
					h.CallID = "other"
				}
				r.write(h)
				line = `{"type":"turn.completed"}`
			case "disabled":
				r.agents = nil
				line = `{"type":"item.started","item":{"type":"collab_tool_call","tool":"spawn_agent","id":"x","sender_thread_id":"main"}}`
			}
			if _, err := r.decode([]byte(line)); err == nil {
				t.Fatal("expected abort")
			}
		})
	}
}
