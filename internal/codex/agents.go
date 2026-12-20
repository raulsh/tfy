package codex

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/guard"
)

// exec streams the parent's collaboration calls, but child tools and children
// that finish without an explicit wait are only visible through the hooks.
type collaboration struct {
	Sender    string   `json:"sender_thread_id"`
	Receivers []string `json:"receiver_thread_ids"`
	Prompt    string
	States    map[string]struct{ Status, Message string } `json:"agents_states"`
}

type agents struct {
	children map[string]*child
	// A child can run its start hook before exec prints the spawn result.
	early   map[string][]guard.CodexAnswer
	spawns  int
	failure string
}

type child struct {
	id, call, prompt string
	started, stopped bool
	tools            int
	// A child must never consume an allowance from its parent or a sibling.
	pending map[string]string
}

func newAgents() *agents {
	return &agents{children: make(map[string]*child), early: make(map[string][]guard.CodexAnswer)}
}

func (c *child) start() []claude.Event {
	name := strings.TrimSpace(c.prompt)
	if len(name) > 100 {
		name = name[:100] + "…"
	}
	name = cmp.Or(name, "Codex sub-agent")
	request := object{"type": "tool_use", "id": c.call, "name": claude.AgentTool,
		"input": object{"description": name, "subagent_type": "Codex", "prompt": c.prompt}}
	result := object{"type": "tool_result", "tool_use_id": c.call, "content": "Sub-agent started"}
	return []claude.Event{
		event(object{"type": "assistant", "message": object{"role": "assistant", "content": []object{request}}}),
		event(object{
			"type": "system", "subtype": claude.SubTaskStarted, "task_type": claude.TaskTypeAgent,
			"task_id": c.id, "tool_use_id": c.call, "description": name, "subagent_type": "Codex", "prompt": c.prompt,
		}),
		event(object{"type": "user", "message": object{"role": "user", "content": []object{result}}}),
	}
}

func (c *child) end(status, report string) claude.Event {
	c.stopped = true
	return event(object{
		"type": "system", "subtype": claude.SubTaskNotification, "task_id": c.id,
		"tool_use_id": c.call, "status": status, "summary": report, "parent_tool_use_id": c.call,
	})
}

func (a *agents) hook(h guard.CodexAnswer) ([]claude.Event, error) {
	if a == nil {
		return nil, errors.New("Codex used a disabled sub-agent")
	}
	if h.AgentID == "" {
		switch strings.TrimPrefix(h.Tool, "multi_agent_v1") {
		case "spawn_agent":
			a.spawns++
		case "send_input":
			// The send_input result can repeat the previous turn's completion.
			// Reopen at the request, before the next stop hook can arrive.
			c := a.children[h.Target]
			if c == nil {
				return nil, errors.New("Codex sent work to an unknown sub-agent")
			}
			if c.stopped {
				c.stopped = false
				return []claude.Event{event(object{
					"type": "system", "subtype": claude.SubTaskUpdated, "task_type": claude.TaskTypeAgent,
					"task_id": c.id, "tool_use_id": c.call, "status": "running", "description": "Working on a follow-up",
				})}, nil
			}
		}
		return nil, nil
	}
	c := a.children[h.AgentID]
	if c == nil {
		a.early[h.AgentID] = append(a.early[h.AgentID], h)
		return nil, nil
	}
	return c.hook(h)
}

func (c *child) hook(h guard.CodexAnswer) ([]claude.Event, error) {
	switch h.Event {
	case "SubagentStart":
		c.started = true
	case "SubagentStop":
		if !c.started {
			return nil, errors.New("Codex sub-agent missing start hook")
		}
		return []claude.Event{c.end("completed", h.Report)}, nil
	case "PreToolUse":
		if !c.started || c.stopped {
			return nil, errors.New("Codex sub-agent tool outside active task")
		}
		if h.Tool == "Bash" || h.Tool == "apply_patch" {
			if h.CallID == "" || c.pending[h.CallID] != "" {
				return nil, errors.New("invalid Codex sub-agent tool id")
			}
			c.pending[h.CallID] = h.Tool
		}
		c.tools++
	case "PostToolUse":
		if h.Tool == "Bash" || h.Tool == "apply_patch" {
			if c.pending[h.CallID] != h.Tool {
				return nil, fmt.Errorf("Codex sub-agent %s ran without a matching guard decision", h.Tool)
			}
			delete(c.pending, h.CallID)
		}
		return nil, nil
	default:
		return nil, errors.New("unexpected Codex sub-agent hook")
	}
	return []claude.Event{event(object{
		"type": "system", "subtype": claude.SubTaskProgress, "task_id": c.id, "tool_use_id": c.call,
		"subagent_type": h.AgentType, "model": h.Model, "parent_tool_use_id": c.call,
		"last_tool_name": h.Tool, "description": cmp.Or(h.Tool, "Working"), "usage": object{"tool_uses": c.tools},
	})}, nil
}

func (a *agents) observe(e line, session string) ([]claude.Event, error) {
	i := e.Item
	if a == nil || i.Sender != session || i.ID == "" {
		return nil, errors.New("unexpected Codex collaboration call")
	}
	if e.Type != "item.completed" {
		return nil, nil
	}
	var events []claude.Event
	switch i.Tool {
	case "spawn_agent":
		if a.spawns == 0 {
			return nil, errors.New("Codex spawned a sub-agent without the guard")
		}
		a.spawns--
		if len(i.Receivers) != 1 || i.Receivers[0] == "" || a.children[i.Receivers[0]] != nil {
			return nil, errors.New("invalid Codex sub-agent launch")
		}
		id := i.Receivers[0]
		c := &child{id: id, call: i.ID, prompt: i.Prompt, pending: make(map[string]string)}
		a.children[id] = c
		events = c.start()
		for _, h := range a.early[id] {
			batch, err := c.hook(h)
			if err != nil {
				return events, err
			}
			events = append(events, batch...)
		}
		delete(a.early, id)
	case "wait", "send_input", "close_agent":
		for _, id := range i.Receivers {
			if a.children[id] == nil {
				return nil, errors.New("unknown Codex sub-agent")
			}
		}
	default:
		return nil, fmt.Errorf("unexpected Codex collaboration tool: %s", i.Tool)
	}
	// A wait can time out or return after just one of several children.
	// Only a stop hook confirms a successful child turn. Errors are sticky,
	// even when the parent subsequently returns a valid structured answer.
	for id, state := range i.States {
		c := a.children[id]
		if c == nil {
			return events, errors.New("unknown Codex sub-agent status")
		}
		switch state.Status {
		case "pending_init", "running", "completed":
			continue
		default:
			reason := "Codex sub-agent " + state.Status + ": " + state.Message
			if a.failure == "" || limitMessage.MatchString(state.Message) {
				a.failure = reason
			}
			events = append(events, c.end("failed", reason))
		}
	}
	if i.Status == "failed" && a.failure == "" {
		a.failure = "Codex sub-agent call failed: " + i.Tool
	}
	return events, nil
}

func (a *agents) problem() string {
	if a == nil {
		return ""
	}
	if a.failure != "" {
		return a.failure
	}
	if len(a.early) > 0 || a.spawns != 0 {
		return "Codex did not report every sub-agent launch"
	}
	for _, c := range a.children {
		if !c.stopped || len(c.pending) != 0 {
			return "Codex finished with incomplete sub-agent work"
		}
	}
	return ""
}
