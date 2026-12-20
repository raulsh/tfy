package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/raulsh/tfy/internal/codex"
	"github.com/raulsh/tfy/internal/domain"
	"github.com/raulsh/tfy/internal/store/db"
)

func (p *Pipeline) codexRunner(a domain.Account, req runRequest, dir string) codex.Runner {
	return codex.Runner{
		Bin: p.Config.CodexBin, Paths: p.Paths, Account: a, Stage: req.Kind, RunDir: dir,
		GuardCommand: p.hookCommand("hook-guard", "--stage", req.Kind, "--codex-log", filepath.Join(dir, "guard.jsonl")),
		StopCommand:  p.stopCommand(req),
	}
}

// Codex starts one directory above the checkouts and doesn't understand
// Claude's @imports. Include each checkout's instructions under its own
// heading. Never follow a symlink out of a checkout to build this file.
func (p *Pipeline) prepareCodexProject(ctx context.Context, u db.Unit, urs []db.ListUnitReposRow) error {
	project, err := p.Store.Q.GetProject(ctx, u.ProjectID)
	if err != nil {
		return err
	}
	docs := filepath.Join(u.WorkspacePath, "docs")
	if info, err := os.Lstat(docs); err != nil || !info.IsDir() {
		return fmt.Errorf("expected a docs directory at %s", docs)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n# Workspace of %s\n\n%s\n", workspaceMemoryNote, domain.Label(u.Seq), project.Conventions)
	b.WriteString("\nEach section applies only to the named checkout. Follow any more specific AGENTS.md instructions there.\n")
	for _, ur := range urs {
		if _, err := os.Stat(filepath.Join(ur.CheckoutPath, ".git")); err != nil {
			continue
		}
		root, err := os.OpenRoot(ur.CheckoutPath)
		if err != nil {
			return err
		}
		for _, name := range []string{"AGENTS.override.md", "AGENTS.md", "CLAUDE.md", ".claude/CLAUDE.md"} {
			data, err := root.ReadFile(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				root.Close()
				return err
			}
			if text := strings.TrimSpace(string(data)); text != "" {
				fmt.Fprintf(&b, "\n## %s/ (%s)\n\n%s\n", dirOf(ur), name, text)
				break
			}
		}
		root.Close()
	}
	for _, name := range []string{"AGENTS.md", "AGENTS.override.md"} {
		if err := os.Remove(filepath.Join(u.WorkspacePath, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.WriteFile(filepath.Join(u.WorkspacePath, "AGENTS.md"), []byte(b.String()), 0644)
}
