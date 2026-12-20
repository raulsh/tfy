package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/guard"
)

// JSONL from codex exec. Only final answers are eligible as stage results.
type line struct {
	Type     string
	ThreadID string `json:"thread_id"`
	Message  string
	Error    struct{ Message string }
	Usage    claude.Usage
	Item     struct {
		collaboration
		ID, Type, Phase, Text, Command, Status, Tool, Message, Severity string
		Output                                                          string `json:"aggregated_output"`
		Changes                                                         []struct{ Path string }
	}
}

type decoder struct {
	spec                       *claude.Spec
	journal                    string
	offset                     int64
	commands, patches          int
	deniedCommands             int
	session, answer, lastError string
	started                    map[string]bool
	steps                      int
	agents                     *agents
}

type object = map[string]any

func event(data object) claude.Event {
	raw, _ := json.Marshal(data)
	return claude.ParseLine(0, raw)
}

func (d *decoder) message(role string, block object) claude.Event {
	return event(object{"type": role, "message": object{"role": role, "model": d.spec.Model, "content": []object{block}}})
}

// The hook writes and closes its answer before the tool can run. Check at
// item start, not just on successful completion. Parallel tools may arrive
// in another order. A denial never pays for an executed command.
func (d *decoder) decisions() ([]claude.Event, error) {
	f, err := os.Open(d.journal)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err = f.Seek(d.offset, 0); err != nil {
		return nil, err
	}
	var events []claude.Event
	sc := json.NewDecoder(f)
	for sc.More() {
		var a guard.CodexAnswer
		if err := sc.Decode(&a); err != nil {
			return nil, fmt.Errorf("read Codex guard: %w", err)
		}
		if a.Reason != "" {
			if a.Tool == "Bash" && a.AgentID == "" {
				d.deniedCommands++
			}
			denial := object{"type": "system", "subtype": "permission_denied", "tool_name": a.Tool, "message": a.Reason, "agent_id": a.AgentID}
			if d.agents != nil && d.agents.children[a.AgentID] != nil {
				denial["parent_tool_use_id"] = d.agents.children[a.AgentID].call
			}
			events = append(events, event(denial))
			continue
		}
		if a.AgentID != "" || strings.TrimPrefix(a.Tool, "multi_agent_v1") == "spawn_agent" || a.Target != "" {
			batch, err := d.agents.hook(a)
			if err != nil {
				return events, err
			}
			events = append(events, batch...)
			continue
		}
		switch a.Tool {
		case "Bash":
			events = append(events, event(object{
				"type": "system", "subtype": "hook_response", "hook_event": "PreToolUse",
				"hook_name": "PreToolUse:Bash", "exit_code": 0, "stdout": claude.GuardMarker,
			}))
			d.commands++
		case "apply_patch":
			d.patches++
		}
	}
	d.offset += sc.InputOffset()
	return events, nil
}

func (d *decoder) decode(raw []byte) ([]claude.Event, error) {
	var e line
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fmt.Errorf("invalid Codex stream: %w", err)
	}
	events, err := d.decisions()
	if err != nil {
		return nil, err
	}
	emit := func(v claude.Event) { events = append(events, v) }
	switch e.Type {
	case "thread.started":
		d.session = e.ThreadID
		d.started = map[string]bool{}
		emit(event(object{"type": "system", "subtype": "init", "session_id": e.ThreadID, "cwd": d.spec.Cwd, "model": d.spec.Model, "permissionMode": d.spec.PermissionMode}))
	case "item.started", "item.completed":
		if d.session == "" {
			return nil, errors.New("Codex item outside a thread")
		}
		i := e.Item
		done := e.Type == "item.completed"
		switch i.Type {
		case "agent_message":
			if done {
				if i.Phase == "final_answer" || i.Phase == "" {
					d.answer = i.Text
				}
				emit(d.message("assistant", object{"type": "text", "text": i.Text}))
			}
		case "command_execution", "file_change":
			tool, input, output := "Bash", object{"command": i.Command}, i.Output
			if i.Type == "file_change" {
				tool = "Edit"
				var paths []string
				for _, change := range i.Changes {
					if d.spec.PermissionMode == "read-only" || (d.spec.PermissionMode == "docs-only" && !guard.DocsPath(d.spec.Cwd, change.Path)) {
						return events, fmt.Errorf("Codex changed a protected file: %s", change.Path)
					}
					paths = append(paths, change.Path)
				}
				output = strings.Join(paths, ", ")
				input = object{"file_path": output}
			} else if decision := guard.CheckCommand(i.Command); !decision.Allow {
				return events, fmt.Errorf("Codex executed a prohibited command: %s", decision.Reason)
			}
			if i.ID == "" {
				return events, errors.New("Codex action without an item id")
			}
			if !d.started[i.ID] {
				if tool == "Bash" {
					d.commands--
				} else {
					d.patches--
				}
				if d.commands < 0 || d.patches < 0 || d.spec.NoSessionPersistence {
					return events, fmt.Errorf("Codex %s ran without the guard hook responding", tool)
				}
				d.started[i.ID] = true
				d.steps++
				emit(d.message("assistant", object{"type": "tool_use", "id": i.ID, "name": tool, "input": input}))
			}
			if done {
				emit(d.message("user", object{"type": "tool_result", "tool_use_id": i.ID, "content": output, "is_error": i.Status == "failed"}))
			}
		case "tool_call":
			// Short commands and denied requests can have just this one item.
			// The outer code-mode "exec" item groups zero or more inner commands.
			if done && i.Tool == "exec_command" {
				if d.deniedCommands > 0 {
					d.deniedCommands--
					break
				}
				if d.commands == 0 || d.spec.NoSessionPersistence {
					return events, errors.New("Codex command without a guard decision")
				}
				d.commands--
				d.steps++
				emit(d.message("assistant", object{"type": "tool_use", "id": i.ID, "name": "Bash", "input": object{"description": "Shell command"}}))
				emit(d.message("user", object{"type": "tool_result", "tool_use_id": i.ID, "content": "Output unavailable"}))
			}
		case "collab_tool_call":
			batch, err := d.agents.observe(e, d.session)
			if done {
				d.steps++
			}
			return append(events, batch...), err
		case "mcp_tool_call", "web_search":
			return events, fmt.Errorf("unexpected Codex tool: %s", i.Type)
		case "error":
			// The CLI can report a disabled execution host as a warning, then
			// return a successful turn with a fabricated plan or review verdict.
			if !d.spec.NoSessionPersistence && unavailableHost.MatchString(i.Message) {
				return events, fmt.Errorf("Codex workspace execution unavailable: %s", i.Message)
			}
			if i.Severity != "warning" {
				d.lastError = i.Message
			}
			emit(event(object{"type": "log", "text": i.Message}))
		}
	case "error":
		d.lastError = e.Message
		emit(event(object{"type": "log", "text": e.Message}))
	case "turn.completed", "turn.failed":
		res := object{"type": "result", "session_id": d.session, "num_turns": d.steps + 1, "usage": e.Usage, "result": d.answer, "subtype": "success"}
		reason := d.agents.problem()
		switch {
		case limitMessage.MatchString(reason):
		case e.Type == "turn.failed":
			reason = e.Error.Message
			if reason == "" {
				reason = d.lastError
			}
			if reason == "" {
				reason = "Codex turn failed"
			}
		case reason != "":
		case d.session == "" || strings.TrimSpace(d.answer) == "":
			reason = "Codex returned no final answer"
		case len(d.spec.JSONSchema) > 0:
			data := bytes.TrimSpace([]byte(d.answer))
			if !json.Valid(data) || data[0] != '{' {
				reason = "Codex returned no structured output"
			} else {
				res["structured_output"] = json.RawMessage(data)
			}
		}
		if reason != "" {
			if limitMessage.MatchString(reason) {
				res["api_error_status"] = 429
				emit(event(object{"type": "rate_limit_event", "rate_limit_info": object{"status": "rejected"}}))
			}
			res["is_error"] = true
			res["subtype"] = "error"
			res["result"] = reason
		}
		emit(event(res))
	}
	return events, nil
}

var unavailableHost = regexp.MustCompile(`(?i)code[ -]mode (?:is unavailable|host is (?:disabled|unavailable))`)

var limitMessage = regexp.MustCompile(`(?i)\b429\b|usage[ _-]limit|rate[ _-]limit|too many requests|insufficient_quota`)
