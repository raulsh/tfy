// Package codex adapts codex exec to tfy's run events and process monitor.
package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/config"
	"github.com/raulsh/tfy/internal/domain"
)

// Runner is scoped to a single account. API keys get their own session
// directory so a machine login can never silently take over.
type Runner struct {
	Bin                       string
	Paths                     config.Paths
	Account                   domain.Account
	RunDir, Stage             string
	GuardCommand, StopCommand string
}

func (r Runner) home() string {
	if r.Account.Kind == domain.AccountAPIKey {
		return filepath.Join(r.Paths.Root, "codex", r.Account.ID)
	}
	home, _ := os.UserHomeDir()
	return cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
}

func (r Runner) environment(env []string) ([]string, error) {
	home := r.home()
	if !filepath.IsAbs(home) {
		return nil, errors.New("Codex needs an absolute CODEX_HOME")
	}
	if r.Account.Kind == domain.AccountAPIKey {
		if !slices.ContainsFunc(env, func(v string) bool { return strings.HasPrefix(v, "CODEX_API_KEY=") && v != "CODEX_API_KEY=" }) {
			return nil, errors.New("the Codex account has no API key")
		}
		if err := os.MkdirAll(home, 0700); err != nil {
			return nil, err
		}
	}
	// --ignore-user-config ignores config.toml but still loads hooks.json.
	// Bypassing trust is safe only for the hooks tfy supplies itself.
	path := filepath.Join(home, "hooks.json")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot run unreviewed hooks from %s: use a CODEX_HOME without hooks.json", path)
	}
	return append(env, "CODEX_HOME="+home), nil
}

// AuthStatus checks the machine login or the presence of the configured key.
// Only a probe makes an API request. Never echo login status (it can include
// part of a key).
func (r Runner) AuthStatus(ctx context.Context, env []string) (claude.AuthStatus, error) {
	st := claude.AuthStatus{APIProvider: "OpenAI"}
	env, err := r.environment(env)
	if err != nil {
		return st, err
	}
	if r.Account.Kind == domain.AccountAPIKey {
		st.AuthMethod = "API key configured"
		if _, err := exec.LookPath(r.Bin); err != nil {
			return st, err
		}
	} else {
		st.AuthMethod = "Codex login"
		cmd := exec.CommandContext(ctx, r.Bin, "login", "status")
		cmd.Env = env
		if err := cmd.Run(); err != nil {
			return st, fmt.Errorf("codex login status: %w", err)
		}
	}
	st.LoggedIn = true
	return st, nil
}

func Mode(stage string) string {
	switch stage {
	case "develop", "merge":
		return "workspace-write"
	case "define", "plan":
		return "docs-only"
	default:
		return "read-only"
	}
}

func (r Runner) Run(ctx context.Context, spec *claude.Spec, cb claude.Callbacks) *claude.Outcome {
	s := *spec
	env, err := r.environment(s.Env)
	if err != nil {
		return &claude.Outcome{Status: claude.StatusFailed, Reason: err.Error()}
	}
	s.Env = env
	s.PermissionMode = Mode(r.Stage)
	// The decoder checks the journal even for failed commands. Feed the
	// same answers to the shared monitor for its independent result check.
	s.RequireGuard = true
	s.GuardMarker = claude.GuardMarker
	if s.PermissionMode == "workspace-write" {
		// Build tools need a scratch directory. Keep it private to this run.
		scratch := filepath.Join(r.RunDir, "scratch")
		if err := os.Mkdir(scratch, 0700); err != nil {
			return &claude.Outcome{Status: claude.StatusFailed, Reason: err.Error()}
		}
		defer os.RemoveAll(scratch)
		s.Env = append(s.Env, "TMPDIR="+scratch, "XDG_CACHE_HOME="+scratch, "GOCACHE="+filepath.Join(scratch, "go-build"))
	}
	args, err := r.args(&s)
	if err != nil {
		return &claude.Outcome{Status: claude.StatusFailed, Reason: err.Error()}
	}
	stream := decoder{spec: &s, journal: filepath.Join(r.RunDir, "guard.jsonl")}
	runner := claude.Runner{Bin: cmp.Or(r.Bin, domain.CLICodex)}
	command := claude.Command{Name: domain.CLICodex, Args: args, Decode: stream.decode}
	if r.subagents(&s) {
		stream.agents = newAgents()
		command.Poll = stream.decisions
	}
	return runner.RunCommand(ctx, &s, cb, command)
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func (r Runner) subagents(s *claude.Spec) bool {
	return claude.Profiles[r.Stage].Subagents && !s.NoSessionPersistence && slices.Contains(s.Tools, claude.AgentTool)
}

func (r Runner) args(s *claude.Spec) ([]string, error) {
	if r.GuardCommand == "" || r.RunDir == "" {
		return nil, errors.New("missing Codex guard")
	}
	args := []string{"exec", "--json", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--dangerously-bypass-hook-trust"}
	for _, f := range []string{"apps", "plugins", "browser_use", "computer_use", "image_generation", "multi_agent_v2", "goals", "shell_snapshot"} {
		args = append(args, "--disable", f)
	}
	if s.NoSessionPersistence {
		args = append(args, "--ephemeral", "--disable", "shell_tool", "--disable", "view_image", "--disable", "code_mode_host")
	} else {
		// Some models can only reach exec_command and apply_patch through
		// Code Mode. The inner tools still use our hook and stage sandbox.
		args = append(args, "--enable", "code_mode_host")
	}
	set := func(key, value string) { args = append(args, "-c", key+"="+value) }
	set("approval_policy", quote("never"))
	set("web_search", quote("disabled"))
	set("allow_login_shell", "false")
	set("shell_environment_policy.exclude", `["CODEX_API_KEY","OPENAI_API_KEY","CODEX_HOME"]`)
	set("default_permissions", quote("tfy"))
	set("permissions.tfy.filesystem", r.filesystem())
	set("permissions.tfy.network.enabled", "false")
	hook := func(event, command string) {
		set("hooks."+event, `[{matcher="*",hooks=[{type="command",command=`+quote(command)+`,timeout=30}]}]`)
	}
	subagents := r.subagents(s)
	set("agents.enabled", strconv.FormatBool(subagents))
	guard := r.GuardCommand
	if subagents {
		guard += " --codex-subagents"
		hook("SubagentStart", guard)
		hook("SubagentStop", guard)
		hook("PostToolUse", guard)
	}
	hook("PreToolUse", guard)
	if r.StopCommand != "" {
		hook("Stop", r.StopCommand)
	}
	if s.Model != "" {
		args = append(args, "--model", s.Model)
	}
	if s.Effort != "" {
		set("model_reasoning_effort", quote(s.Effort))
	}
	instructions := s.AppendSystemPrompt
	if subagents {
		instructions += "\nYou may spawn sub-agents for independent tasks. Keep edits separate and wait for every sub-agent to finish before returning your final answer. Report failures and usage limits."
	}
	if instructions != "" {
		set("developer_instructions", quote(instructions))
	}
	if len(s.JSONSchema) > 0 {
		schema, err := strictSchema(s.JSONSchema)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(r.RunDir, "schema.json")
		if err := os.WriteFile(path, schema, 0600); err != nil {
			return nil, err
		}
		args = append(args, "--output-schema", path)
	}
	if s.ResumeSession != "" {
		args = append(args, "fork", s.ResumeSession)
	}
	return append(args, "-"), nil
}

// Explicit permission profiles work on forks too. --sandbox would override
// the profile. A nested checkout's .git stays writable for local commits.
func (r Runner) filesystem() string {
	roots := `"."="read"`
	switch Mode(r.Stage) {
	case "docs-only":
		roots += `,"docs"="write"`
	case "workspace-write":
		roots = `"."="write",".codex"="read",".agents"="read",".git"="read"`
	}
	entries := []string{`":root"="read"`, `":workspace_roots"={` + roots + `}`}
	if Mode(r.Stage) == "workspace-write" {
		entries = append(entries, quote(filepath.Join(r.RunDir, "scratch"))+`="write"`)
	}
	for _, path := range []string{
		r.Paths.Accounts(), r.Paths.Token(), r.Paths.DB(), r.Paths.DB() + "-wal",
		filepath.Join(r.Paths.Root, "codex"), filepath.Join(r.home(), "auth.json"),
		"~/.ssh", "~/.aws", "~/.config/gh", "~/.claude", "~/.codex/auth.json",
	} {
		entries = append(entries, quote(path)+`="deny"`)
	}
	return "{" + strings.Join(entries, ",") + "}"
}

// Structured Outputs requires every property in required. Keep optional
// fields nullable, including fields inside arrays of objects.
func strictSchema(raw json.RawMessage) ([]byte, error) {
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	var visit func(map[string]any)
	visit = func(node map[string]any) {
		if items, ok := node["items"].(map[string]any); ok {
			visit(items)
		}
		props, ok := node["properties"].(map[string]any)
		if !ok {
			return
		}
		required, _ := node["required"].([]any)
		for k, v := range props {
			child, ok := v.(map[string]any)
			if !ok {
				continue
			}
			visit(child)
			if !slices.Contains(required, any(k)) {
				props[k] = map[string]any{"anyOf": []any{child, map[string]string{"type": "null"}}}
			}
		}
		node["required"] = slices.Sorted(maps.Keys(props))
	}
	visit(schema)
	return json.Marshal(schema)
}
