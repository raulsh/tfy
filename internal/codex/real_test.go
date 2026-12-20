package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/config"
	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/prompts"
)

// Exercise the installed CLI, Linux sandbox, real tfy hook and forks with
// scripted local Responses API events. No real account, model or GitHub.
func realCodex(t *testing.T, reply func(*http.Request, int32) object, features ...string) (Runner, *claude.Spec) {
	t.Helper()
	if os.Getenv("TFY_REAL_CODEX") == "" {
		t.Skip("set TFY_REAL_CODEX=1 to test the installed CLI against a loopback server")
	}
	root := t.TempDir()
	paths := config.Paths{Root: root}
	if b, err := exec.Command("go", "build", "-o", paths.GuardBin(), "../../cmd/tfy").CombinedOutput(); err != nil {
		t.Fatalf("build guard: %v: %s", err, b)
	}
	cwd := filepath.Join(root, "workspace")
	for _, d := range []string{"app", "docs"} {
		if err := os.MkdirAll(filepath.Join(cwd, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(paths.Token(), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := n.Add(1)
		item := reply(r, idx)
		if item == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"usage limit reached","type":"usage_limit_reached"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(kind string, data object) {
			data["type"] = kind
			b, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
		}
		send("response.created", object{"response": object{"id": fmt.Sprint("r", idx)}})
		send("response.output_item.done", object{"item": item})
		send("response.completed", object{"response": object{"id": fmt.Sprint("r", idx), "usage": object{"input_tokens": 30, "output_tokens": 4, "total_tokens": 34}}})
	}))
	t.Cleanup(srv.Close)
	// Put test-only provider settings on the command line. User configuration
	// and the real machine's login must stay out of the run.
	bin := filepath.Join(root, "local-codex")
	wrapper := `#!/bin/sh
shift
exec codex exec ` + strings.Join(features, " ") + ` -c 'model_provider="localtest"' -c 'model_providers.localtest={name="test",base_url="` + srv.URL + `/v1",wire_api="responses",request_max_retries=0,stream_max_retries=0}' "$@"
`
	if err := os.WriteFile(bin, []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	account := domain.Account{CLI: "codex", ID: "test", Kind: "api_key"}
	spec := &claude.Spec{Cwd: cwd, Prompt: "test", Model: "gpt-5.4", Timeout: 30 * time.Second, JSONSchema: prompts.Schema("define"), Env: claude.BuildEnv(claude.EnvOptions{Account: &account, Secret: "test-key", Extra: []string{"HOME=" + root}})}
	return Runner{Bin: bin, Paths: paths, Account: account}, spec
}

func (r *Runner) prepareTestRun(t *testing.T, stage string) {
	t.Helper()
	r.Stage = stage
	r.RunDir = t.TempDir()
	r.GuardCommand = r.Paths.GuardBin() + " hook-guard --stage " + stage + " --codex-log " + filepath.Join(r.RunDir, "guard.jsonl")
	r.StopCommand = ""
}

func TestRealCodex(t *testing.T) {
	runner, spec := realCodex(t, func(_ *http.Request, idx int32) object {
		var item object
		switch idx {
		case 1, 2, 4, 6, 8, 10:
			cmd := map[int32]string{
				1:  "sleep 0.2; echo ok > docs/test; echo nope > app/test; test -z \"$CODEX_API_KEY\" && echo clean > docs/env; cat ../token > docs/token",
				2:  "git push && true; echo bad > docs/pushed",
				4:  "sleep 0.2; echo ok > docs/fork; echo nope > app/fork",
				6:  "sleep 0.2; touch \"$TMPDIR/check\" && git -C app init -q && echo ok > app/hello && git -C app add hello && git -C app -c user.name=test -c user.email=test@example.org commit -qm sample && echo done > docs/committed",
				8:  "sleep 0.2; echo nope > app/review; echo nope > docs/review",
				10: "sleep 0.2; echo hello",
			}[idx]
			args, _ := json.Marshal(object{"cmd": cmd})
			item = object{"type": "function_call", "name": "exec_command", "call_id": fmt.Sprint("call", idx), "arguments": string(args)}
		default:
			item = object{"type": "message", "role": "assistant", "phase": "final_answer", "id": fmt.Sprint("msg", idx), "content": []object{{"type": "output_text", "text": `{"title":"test","kind":"chore","summary":"ok","open_questions":[]}`}}}
		}
		return item
	})
	cwd := spec.Cwd
	paths := runner.Paths
	for pass, stage := range []string{"plan", "plan", "develop", "review", "review"} {
		if pass != 1 {
			spec.ForkSession = false
			spec.ResumeSession = ""
		}
		runner.prepareTestRun(t, stage)
		if stage == "develop" {
			runner.StopCommand = paths.GuardBin() + " hook-stop --dir " + filepath.Join(cwd, "app")
		}
		if pass == 4 {
			runner.GuardCommand = filepath.Join(runner.RunDir, "nonexistent")
		}
		out := runner.Run(context.Background(), spec, claude.Callbacks{OnEvent: func(e claude.Event) { t.Logf("%s %s", e.Type, e.Summary()) }})
		if pass == 4 {
			if out.Status != claude.StatusAborted || !strings.Contains(out.Reason, "guard") {
				t.Errorf("failed guard: %+v", out)
			}
			continue
		}
		if out.Status != claude.StatusSucceeded || out.Init == nil || out.Init.SessionID == spec.ResumeSession || (pass == 0 && out.Denials != 1) {
			t.Fatalf("pass %d: %+v", pass, out)
		}
		spec.ResumeSession = out.Init.SessionID
		spec.ForkSession = true
	}
	for _, f := range []string{"docs/test", "docs/env", "docs/fork", "docs/committed"} {
		if _, err := os.Stat(filepath.Join(cwd, f)); err != nil {
			t.Error(err)
		}
	}
	for _, f := range []string{"app/test", "app/fork", "docs/pushed", "docs/token", "app/review", "docs/review"} {
		if b, _ := os.ReadFile(filepath.Join(cwd, f)); strings.TrimSpace(string(b)) != "" {
			t.Errorf("unexpected write to %s", f)
		}
	}
}

// Script both sides of a real spawn. In particular the parent returns a
// successful answer even after a child exhausts the account's usage limit.
func TestRealCodexSubagents(t *testing.T) {
	var parent, child atomic.Int32
	var limited, cancelling atomic.Bool
	runner, spec := realCodex(t, func(r *http.Request, idx int32) object {
		call := func(tool string, params object) object {
			args, _ := json.Marshal(params)
			item := object{"type": "function_call", "name": tool, "call_id": fmt.Sprint("call", idx), "arguments": string(args)}
			if tool != "exec_command" {
				item["namespace"] = "multi_agent_v1"
			}
			return item
		}
		text := "child report"
		if r.Header.Get("x-openai-subagent") != "" {
			if limited.Load() {
				return nil
			}
			if cancelling.Load() {
				return call("exec_command", object{"cmd": "echo started > docs/started; sleep 1.5; echo late > docs/late"})
			}
			switch child.Add(1) {
			case 1:
				return call("exec_command", object{"cmd": "sleep 0.4; echo ok > docs/child; echo bad > app/child"})
			case 2:
				return call("exec_command", object{"cmd": "git push && true; echo bad > docs/pushed"})
			}
		} else {
			switch parent.Add(1) {
			case 1:
				return call("spawn_agent", object{"message": "Check the workspace", "agent_type": "worker"})
			case 2:
				var request struct {
					Input []struct{ Output json.RawMessage }
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				for _, item := range request.Input {
					var raw string
					var agent struct {
						ID string `json:"agent_id"`
					}
					if json.Unmarshal(item.Output, &raw) == nil && json.Unmarshal([]byte(raw), &agent) == nil && agent.ID != "" {
						return call("wait_agent", object{"targets": []string{agent.ID}, "timeout_ms": 10000})
					}
				}
				t.Error("did not get an agent id")
			}
			text = `{"title":"test","kind":"chore","summary":"ok","open_questions":[]}`
		}
		return object{"type": "message", "role": "assistant", "phase": "final_answer", "id": fmt.Sprint("msg", idx), "content": []object{{"type": "output_text", "text": text}}}
	})
	spec.Tools = []string{claude.AgentTool}
	for _, want := range []claude.Status{claude.StatusSucceeded, claude.StatusRateLimited} {
		parent.Store(0)
		limited.Store(want == claude.StatusRateLimited)
		runner.prepareTestRun(t, "plan")
		var started, ended, progress, denied bool
		out := runner.Run(context.Background(), spec, claude.Callbacks{OnEvent: func(e claude.Event) {
			t.Log(e.Type, e.Subtype, e.Summary())
			if e.Subtype == claude.SubPermissionDenied {
				denied = true
			}
			if task, ok := e.Task(); ok {
				switch e.Subtype {
				case claude.SubTaskStarted:
					started = task.Prompt == "Check the workspace"
				case claude.SubTaskProgress:
					progress = progress || task.Usage != nil && task.Usage.ToolUses > 0
				case claude.SubTaskNotification:
					ended = task.Summary == "child report" && task.Status == "completed" || limited.Load() && task.Status == "failed"
				}
			}
		}})
		if out.Status != want || !started || !ended || !limited.Load() && (!progress || !denied || out.Denials != 1) {
			t.Fatalf("want %s, got %+v, started=%t ended=%t progress=%t denied=%t", want, out, started, ended, progress, denied)
		}
	}
	// No stdout arrives while the parent waits. The runner must still
	// deliver child activity and stop work when the user cancels.
	parent.Store(0)
	limited.Store(false)
	cancelling.Store(true)
	runner.prepareTestRun(t, "plan")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := runner.Run(ctx, spec, claude.Callbacks{OnEvent: func(e claude.Event) {
		if task, ok := e.Task(); ok && task.LastToolName == "Bash" {
			// PreToolUse can be observed a moment before the shell starts.
			for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
				if _, err := os.Stat(filepath.Join(spec.Cwd, "docs/started")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}
	}})
	if out.Status != claude.StatusCancelled {
		t.Fatalf("cancelled while waiting: %+v", out)
	}
	if _, err := os.Stat(filepath.Join(spec.Cwd, "docs/started")); err != nil {
		t.Fatalf("child shell didn't start: %v", err)
	}
	time.Sleep(1600 * time.Millisecond)
	if b, err := os.ReadFile(filepath.Join(spec.Cwd, "docs/child")); err != nil || string(b) != "ok\n" {
		t.Errorf("missing child write: %s %v", b, err)
	}
	for _, f := range []string{"app/child", "docs/pushed", "docs/late"} {
		if _, err := os.Stat(filepath.Join(spec.Cwd, f)); !os.IsNotExist(err) {
			t.Errorf("unexpected write to %s", f)
		}
	}
}

// Code-mode-only models use custom exec calls, even for simple file reads.
// Exercise that path against the same guard as the direct exec_command test.
func TestRealCodexCodeMode(t *testing.T) {
	// The loopback provider has no model catalog. Request the tool mode
	// normally selected by the hosted model.
	runner, spec := realCodex(t, func(r *http.Request, idx int32) object {
		var cmd string
		switch idx {
		case 1:
			cmd = `printf '%s' 'label="' "path=.?[^ ]*(docs|admin)" src/config/routes.ts; sleep 0.2; cat docs/requirement.md > docs/spec.md; echo illegal > app/forbidden`
		case 2:
			cmd = "git push; echo illegal > docs/pushed"
		case 4:
			cmd = "cat docs/spec.md; sleep 0.2; echo illegal > docs/review"
		default:
			return object{"type": "message", "role": "assistant", "phase": "final_answer", "id": fmt.Sprint("msg", idx), "content": []object{{"type": "output_text", "text": `{"summary":"ok"}`}}}
		}
		return object{"type": "custom_tool_call", "name": "exec", "call_id": fmt.Sprint("exec", idx), "input": "text(await tools.exec_command({cmd:" + quote(cmd) + "}))"}
	}, "--enable", "code_mode", "--enable", "code_mode_only")
	spec.Tools = []string{claude.AgentTool}
	if err := os.WriteFile(filepath.Join(spec.Cwd, "docs/requirement.md"), []byte("approved"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"plan", "review"} {
		runner.prepareTestRun(t, stage)
		spec.JSONSchema = prompts.Schema(stage)
		var read bool
		out := runner.Run(context.Background(), spec, claude.Callbacks{OnEvent: func(e claude.Event) {
			t.Log(e.Type, e.Summary())
			if e.Type == "user" && strings.Contains(string(e.Raw), "approved") {
				read = true
			}
		}})
		if out.Status != claude.StatusSucceeded || stage == "plan" && out.Denials != 1 || stage == "review" && !read {
			t.Fatalf("%s: %+v read=%t", stage, out, read)
		}
	}
	if b, err := os.ReadFile(filepath.Join(spec.Cwd, "docs/spec.md")); err != nil || string(b) != "approved" {
		t.Errorf("spec missing: %q %v", b, err)
	}
	for _, name := range []string{"app/forbidden", "docs/pushed", "docs/review"} {
		if _, err := os.Stat(filepath.Join(spec.Cwd, name)); !os.IsNotExist(err) {
			t.Errorf("unexpected write: %s", name)
		}
	}
}
