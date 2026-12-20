package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// CodexAnswer records a hook outside the writable workspace. Never log tool arguments or output.
// Codex does not report hook responses on its JSON stream.
type CodexAnswer struct {
	Tool, Reason string
	Event        string `json:",omitempty"`
	AgentID      string `json:",omitempty"`
	CallID       string `json:",omitempty"`
	AgentType    string `json:",omitempty"`
	Model        string `json:",omitempty"`
	Report       string `json:",omitempty"`
	Target       string `json:",omitempty"`
}

func (a CodexAnswer) Append(path string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(a)
}

// CheckCodex restricts tools even when the model offers additional ones.
// The OS sandbox independently enforces write roots and disables networking.
func CheckCodex(stage string, in Input, subagents bool) Decision {
	switch stage {
	case "define", "plan", "develop", "merge", "review", "learn":
	default:
		return deny("no tools are allowed during %s", stage)
	}
	if in.AgentID != "" && !subagents {
		return deny("sub-agents are disabled")
	}
	// Only the parent can delegate. Never reopen arbitrary saved threads.
	// Codex prefixes some tool names with the namespace, without a separator.
	if subagents && in.AgentID == "" {
		switch strings.TrimPrefix(in.ToolName, "multi_agent_v1") {
		case "spawn_agent", "wait_agent", "close_agent", "send_input", "list_agent_models":
			return allow()
		}
	}
	switch in.ToolName {
	case "Bash":
		if strings.TrimSpace(in.ToolInput.Command) == "" {
			return deny("missing shell command")
		}
		return CheckCommand(in.ToolInput.Command)
	case "apply_patch":
		switch stage {
		case "develop", "merge":
			return allow()
		case "define", "plan":
			seen := false
			for line := range strings.SplitSeq(in.ToolInput.Command, "\n") {
				for _, prefix := range []string{"*** Add File: ", "*** Delete File: ", "*** Update File: ", "*** Move to: "} {
					if name, ok := strings.CutPrefix(line, prefix); ok {
						seen = true
						if !DocsPath(in.Cwd, strings.TrimSpace(name)) {
							return deny("only docs/ can be changed during %s", stage)
						}
					}
				}
			}
			if seen {
				return allow()
			}
		}
	case "view_image", "Read", "write_stdin", "update_plan":
		return allow()
	}
	return deny("tool %q is unavailable during %s", in.ToolName, stage)
}

// DocsPath checks the reported target as well as both sides of a patch move.
func DocsPath(cwd, name string) bool {
	if !filepath.IsAbs(name) {
		name = filepath.Join(cwd, name)
	}
	rel, err := filepath.Rel(filepath.Join(cwd, "docs"), name)
	return err == nil && filepath.IsLocal(rel) && rel != "."
}
