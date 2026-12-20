// Package proc runs the tools tfy itself calls (git, gh) so that
// cancelling one stops everything it started.
package proc

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// WaitDelay bounds how long Run waits for the output pipes once the tool
// has exited or been killed.
const WaitDelay = 5 * time.Second

// Run runs cmd, which must come from exec.CommandContext, in a session of
// its own. Cancelling the context kills the whole session: git push runs
// ssh, and an ssh left behind keeps the output pipes open, which held Wait
// (and the unit's job) until it exited. In its own session nothing can
// prompt on tfy's terminal either; it fails instead.
func Run(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// A process that left the session still holds the pipes: stop waiting.
	cmd.WaitDelay = WaitDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The tool succeeded; only something it left running held the pipes.
		return nil
	}
	return err
}
