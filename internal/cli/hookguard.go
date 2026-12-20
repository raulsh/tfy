package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/raulsh/tfy/internal/claude"
	"github.com/raulsh/tfy/internal/guard"
)

func newHookGuardCmd() *cobra.Command {
	var stage, codexLog string
	var subagents bool
	cmd := &cobra.Command{
		Use:    "hook-guard",
		Short:  "PreToolUse hook that keeps agents from publishing (internal)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			code := runHookGuard(cmd.InOrStdin(), cmd.ErrOrStderr(), stage, codexLog, subagents)
			// The marker tells the run's monitor this response is the
			// guard's; Claude Code does not show a PreToolUse hook's stdout
			// to the model.
			if codexLog == "" {
				fmt.Fprintln(cmd.OutOrStdout(), claude.GuardMarker)
			}
			if code != 0 {
				return exitCode(code)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&subagents, "codex-subagents", false, "allow Codex delegation and record child hooks")
	cmd.Flags().StringVar(&codexLog, "codex-log", "", "private log of Codex hook decisions")
	cmd.Flags().StringVar(&stage, "stage", "", "run kind the hook guards")
	return cmd
}

// runHookGuard implements the hook protocol: exit 0 allows the tool call,
// exit 2 blocks it and feeds stderr back to the agent. It fails closed: any
// problem reading the input, or a panic, blocks the call.
func runHookGuard(in io.Reader, errw io.Writer, stage, codexLog string, subagents bool) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(errw, "tfy guard failed (%v); the command was blocked\n", r)
			code = 2
		}
	}()
	data, err := io.ReadAll(io.LimitReader(in, 8<<20))
	if err != nil {
		fmt.Fprintln(errw, "tfy guard could not read the hook input; the command was blocked")
		return 2
	}
	var input guard.Input
	if err := json.Unmarshal(data, &input); err != nil {
		fmt.Fprintln(errw, "tfy guard could not parse the hook input; the command was blocked")
		return 2
	}
	var d guard.Decision
	if codexLog != "" {
		answer := guard.CodexAnswer{Tool: input.ToolName, Event: input.HookEventName, AgentID: input.AgentID, CallID: input.ToolUseID}
		switch input.HookEventName {
		case "PreToolUse":
			d = guard.CheckCodex(stage, input, subagents)
			answer.Reason = d.Reason
			if strings.TrimPrefix(input.ToolName, "multi_agent_v1") == "send_input" {
				answer.Target = input.ToolInput.Target
			}
		case "PostToolUse", "SubagentStart", "SubagentStop":
			if input.AgentID == "" || !subagents {
				return 0
			}
			d.Allow = true
			if input.HookEventName == "SubagentStart" {
				answer.Model, answer.AgentType = input.Model, input.AgentType
			}
			if input.HookEventName == "SubagentStop" {
				answer.Report = input.LastAssistantMessage[:min(len(input.LastAssistantMessage), 4096)]
			}
		default:
			return 2
		}
		if err := answer.Append(codexLog); err != nil {
			fmt.Fprintln(errw, "tfy could not record the hook decision")
			return 2
		}
	} else {
		d = guard.Check(input)
	}
	if d.Allow {
		return 0
	}
	fmt.Fprintln(errw, d.Reason)
	return 2
}
