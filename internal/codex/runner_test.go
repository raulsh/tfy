package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/config"
	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/guard"
	"github.com/raulsh/tfy/internal/prompts"
)

func TestGuardedStream(t *testing.T) {
	const command = `{"type":"item.started","item":{"id":"1","type":"command_execution","command":"git status"}}`
	const finished = `{"type":"item.completed","item":{"id":"1","type":"command_execution","command":"git status","aggregated_output":"ok","status":"completed"}}`
	for _, tc := range []struct {
		name, tool, reason string
		lines              []string
		abort              bool
	}{
		{"allowed", "Bash", "", []string{command, finished}, false},
		{"missing guard", "", "", []string{command}, true},
		{"failed command without guard", "", "", []string{strings.Replace(finished, "ok", "failure", 1)}, true},
		{"reusing an answer", "Bash", "", []string{command, finished, strings.Replace(command, "1", "2", 1)}, true},
		{"a denial is not an allowance", "Bash", "denied", []string{command}, true},
		{"push despite hook", "Bash", "", []string{strings.Replace(command, "git status", "git -C app push", 1)}, true},
		{"short command without guard", "", "", []string{`{"type":"item.completed","item":{"id":"2","type":"tool_call","tool":"exec_command"}}`}, true},
		{"out of scope", "apply_patch", "", []string{`{"type":"item.completed","item":{"id":"3","type":"file_change","changes":[{"path":"app/main.go"}]}}`}, true},
		{"docs edit", "apply_patch", "", []string{`{"type":"item.completed","item":{"id":"3","type":"file_change","changes":[{"path":"docs/spec.md"}]}}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decoder{journal: filepath.Join(t.TempDir(), "answers"), spec: &claude.Spec{Cwd: t.TempDir(), PermissionMode: "docs-only"}}
			if _, err := d.decode([]byte(`{"type":"thread.started","thread_id":"session"}`)); err != nil {
				t.Fatal(err)
			}
			if tc.tool != "" {
				if err := (guard.CodexAnswer{Tool: tc.tool, Reason: tc.reason}).Append(d.journal); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			for _, line := range tc.lines {
				if _, err = d.decode([]byte(line)); err != nil {
					break
				}
			}
			if (err != nil) != tc.abort {
				t.Errorf("abort=%v, error=%v", tc.abort, err)
			}
		})
	}
}

func TestCodexOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		exit          string
		status        claude.Status
	}{
		{"missing final answer", `{"type":"item.completed","item":{"type":"agent_message","phase":"commentary","text":"working"}}
{"type":"turn.completed"}`, "0", claude.StatusFailed},
		{"malformed result", `{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"not JSON"}}
{"type":"turn.completed"}`, "0", claude.StatusFailed},
		{"exit after final", `{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"{}"}}
{"type":"turn.completed"}`, "1", claude.StatusFailed},
		{"API failure", `{"type":"turn.failed","error":{"message":"invalid key"}}`, "1", claude.StatusFailed},
		{"limit", `{"type":"turn.failed","error":{"message":"You’ve hit your usage limit."}}`, "1", claude.StatusRateLimited},
		{"disabled workspace host", `{"type":"item.completed","item":{"type":"error","severity":"warning","message":"Code Mode is unavailable because code-mode host is disabled. Code mode will fail closed."}}
{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"{}"}}
{"type":"turn.completed"}`, "0", claude.StatusAborted},
		{"missing workspace host", `{"type":"item.completed","item":{"type":"error","severity":"warning","message":"Code Mode is unavailable because the host executable was not found."}}
{"type":"turn.completed"}`, "0", claude.StatusAborted},
		{"unsafe event", `{"type":"item.started","item":{"type":"mcp_tool_call"}}`, "0", claude.StatusAborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "codex")
			body := "#!/bin/sh\ncat <<'EOF'\n" + `{"type":"thread.started","thread_id":"thread"}` + "\n" + tc.content + "\nEOF\nexit " + tc.exit + "\n"
			if err := os.WriteFile(bin, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_HOME", root)
			r := Runner{Bin: bin, Account: domain.Account{CLI: "codex", Kind: "machine"}, Paths: config.Paths{Root: root}, RunDir: root, Stage: "plan", GuardCommand: "test"}
			out := r.Run(context.Background(), &claude.Spec{Cwd: root, Prompt: "test", JSONSchema: prompts.Schema("plan")}, claude.Callbacks{})
			if out.Status != tc.status || out.Init == nil || out.Init.SessionID != "thread" {
				t.Errorf("unexpected outcome: %+v", out)
			}
		})
	}
}

func TestCodexIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	r := Runner{Bin: "codex", Paths: config.Paths{Root: t.TempDir()}, RunDir: t.TempDir(), Account: domain.Account{CLI: "codex", Kind: "machine"}, Stage: "issue", GuardCommand: "test"}
	if err := os.WriteFile(filepath.Join(home, "hooks.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.environment(nil); err == nil {
		t.Error("should never bypass user hook trust")
	}
	r.Account = domain.Account{ID: "key", CLI: "codex", Kind: "api_key"}
	if _, err := r.environment(nil); err == nil {
		t.Error("missing API key should fail closed")
	}
	args, err := r.args(&claude.Spec{NoSessionPersistence: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--ephemeral", "shell_tool", "view_image", "--ignore-user-config", "--ignore-rules", "--dangerously-bypass-hook-trust", "permissions.tfy.network.enabled=false"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing %s", flag)
		}
	}
}

func TestStrictSchemas(t *testing.T) {
	for _, kind := range domain.RunKinds {
		if kind == "release" {
			continue
		}
		raw, err := strictSchema(prompts.Schema(kind))
		if err != nil {
			t.Fatal(err)
		}
		var schema object
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		var verify func(object)
		verify = func(node object) {
			if node["type"] == "object" {
				props := node["properties"].(object)
				if len(props) != len(node["required"].([]any)) || node["additionalProperties"] != false {
					t.Errorf("%s invalid schema: %v", kind, node)
				}
				for _, p := range props {
					verify(p.(object))
				}
			}
			if node["type"] == "array" {
				verify(node["items"].(object))
			}
		}
		verify(schema)
	}
}
