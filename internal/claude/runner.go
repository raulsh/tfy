package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Status is how a run ended.
type Status string

const (
	StatusSucceeded      Status = "succeeded"
	StatusFailed         Status = "failed"
	StatusCancelled      Status = "cancelled"
	StatusTimedOut       Status = "timed_out"
	StatusBudgetExceeded Status = "budget_exceeded"
	StatusRateLimited    Status = "rate_limited"
	// StatusAborted means the runner stopped the run for safety: the guard
	// failed, the permission mode was wrong, or the agent pushed.
	StatusAborted Status = "aborted"
)

// Outcome is the result of Runner.Run.
type Outcome struct {
	Status    Status
	Reason    string // why the run did not succeed
	ExitCode  int
	PID       int
	Init      *Init
	Result    *Result
	RateLimit *RateLimit // the last one seen
	Denials   int
	Stderr    string // tail
	StartedAt time.Time
	EndedAt   time.Time
	// LimitedUntil, on a rate-limited outcome, is when the first of the
	// accounts the run could use is free again. The pipeline sets it.
	LimitedUntil time.Time
	// ModelUnavailable, on a failed outcome, means none of the accounts the
	// run could use can run its model for now: a person chooses another.
	// The pipeline sets it.
	ModelUnavailable bool
}

// Callbacks observe a run while it happens. Both are optional and are called
// from the goroutine running Run.
type Callbacks struct {
	OnStart func(pid int)
	OnEvent func(Event)
}

// Runner starts claude processes.
type Runner struct {
	Bin string
	Log *slog.Logger

	// PostResultGrace is how long the process may linger once its work is
	// done (it waits on background shell commands) before it is stopped.
	// Sub-agents still working, or a session that resumes after a result,
	// hold it off.
	PostResultGrace time.Duration
	// InterruptGrace separates SIGINT from SIGTERM, TerminateGrace SIGTERM
	// from SIGKILL. SIGINT goes first: it still yields a result event.
	InterruptGrace time.Duration
	TerminateGrace time.Duration
}

func (r *Runner) bin() string {
	if r.Bin != "" {
		return r.Bin
	}
	return "claude"
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Run executes spec and blocks until the process has exited and its output is
// consumed. It never returns nil.
func (r *Runner) Run(ctx context.Context, spec *Spec, cb Callbacks) *Outcome {
	return r.RunCommand(ctx, spec, cb, Command{Name: "claude", Args: spec.Args()})
}

// Command lets another CLI reuse the process lifecycle, cancellation,
// timeouts and event monitor. A decoder error aborts the process group.
type Command struct {
	Name   string
	Args   []string
	Decode func([]byte) ([]Event, error)
	// Poll drains auxiliary events while the CLI is silent (e.g. waiting
	// on a Codex sub-agent). It runs serially with Decode.
	Poll func() ([]Event, error)
}

func (r *Runner) RunCommand(ctx context.Context, spec *Spec, cb Callbacks, command Command) *Outcome {
	out := &Outcome{StartedAt: time.Now()}
	defer func() { out.EndedAt = time.Now() }()

	if err := spec.Validate(); err != nil {
		out.Status, out.Reason = StatusFailed, "invalid run: "+err.Error()
		return out
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		out.Status, out.Reason = StatusFailed, "stdout pipe: "+err.Error()
		return out
	}
	stderr := newTail(64 << 10)

	cmd := exec.Command(r.bin(), command.Args...)
	cmd.Dir = spec.Cwd
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = BuildEnv(EnvOptions{})
	}
	cmd.Stdin = strings.NewReader(spec.Prompt)
	// A plain *os.File, not StdoutPipe: Wait closes StdoutPipe as soon as the
	// process exits, which can drop the final lines still being read.
	cmd.Stdout = pw
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM, // if tfy dies, so does the run
	}

	started := make(chan error, 1)
	exited := make(chan struct{})
	var waitErr error
	go func() {
		// Pdeathsig fires when the OS thread that forked exits, not the
		// process; keep this goroutine on its thread until the child is done.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		waitErr = cmd.Wait()
		close(exited)
	}()
	if err := <-started; err != nil {
		pr.Close()
		pw.Close()
		out.Status, out.Reason = StatusFailed, "start "+command.Name+": "+err.Error()
		return out
	}
	pw.Close() // the child holds its own copy
	pgid := cmd.Process.Pid
	out.PID = pgid
	r.log().Debug("agent started", "pid", pgid, "cwd", spec.Cwd, "cli", command.Name)
	if cb.OnStart != nil {
		cb.OnStart(pgid)
	}

	events := make(chan streamEvent, 64)
	go readEvents(pr, events, command.Decode != nil)
	var pollC <-chan time.Time
	if command.Poll != nil {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		pollC = ticker.C
	}

	mon := newMonitor(spec)
	var (
		timeoutC   <-chan time.Time
		graceC     <-chan time.Time
		drainC     <-chan time.Time
		ctxDone    = ctx.Done()
		exitedC    = (<-chan struct{})(exited)
		stopOnce   sync.Once
		cancelled  bool
		timedOut   bool
		abortWhy   string
		procExited bool
	)
	stop := func() {
		stopOnce.Do(func() { go r.escalate(pgid, exited) })
	}
	if spec.Timeout > 0 {
		t := time.NewTimer(spec.Timeout)
		defer t.Stop()
		timeoutC = t.C
	}

	seq := 0
	observe := func(batch []Event, err error) {
		for _, ev := range batch {
			seq++
			ev.Seq = seq
			if cb.OnEvent != nil {
				cb.OnEvent(ev)
			}
			if why := mon.observe(ev); why != "" && abortWhy == "" {
				abortWhy = why
				r.log().Warn("aborting agent run", "pid", pgid, "reason", why)
				stop()
			}
			// The grace runs while the session is idle, and not while its
			// sub-agents work on after a result or it resumes for them.
			if !mon.idle() {
				graceC = nil
			} else if graceC == nil {
				graceC = time.After(orDefault(r.PostResultGrace, 30*time.Second))
			}
		}
		if err != nil && abortWhy == "" {
			abortWhy = err.Error()
			stop()
		}
	}
	for events != nil || !procExited {
		select {
		case item, ok := <-events:
			if !ok {
				events = nil
				pollC = nil
				continue
			}
			switch {
			case item.err != nil:
				observe(nil, item.err)
			case command.Decode == nil:
				observe([]Event{item.Event}, nil)
			case abortWhy == "":
				observe(command.Decode(item.raw))
			}
		case <-pollC:
			if abortWhy == "" {
				observe(command.Poll())
			}
		case <-ctxDone:
			ctxDone = nil
			// Once the work is done, stopping a lingering process is not a
			// cancellation.
			cancelled = !mon.idle()
			stop()
		case <-timeoutC:
			timeoutC = nil
			timedOut = !mon.idle()
			stop()
		case <-graceC:
			graceC = nil
			stop()
		case <-exitedC:
			exitedC = nil
			procExited = true
			// A descendant that inherited stdout can keep the pipe open;
			// give the reader a moment, then stop waiting for it.
			drainC = time.After(2 * time.Second)
		case <-drainC:
			drainC = nil
			pr.Close()
		}
	}
	pr.Close()
	// Take down anything the run left behind in its process group.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)

	out.ExitCode = exitCode(waitErr)
	out.Init, out.Result, out.RateLimit, out.Denials = mon.init, mon.result, mon.rateLimit, mon.denials
	out.Stderr = stderr.String()

	res := mon.result
	switch {
	case abortWhy != "":
		out.Status, out.Reason = StatusAborted, abortWhy
	case cancelled:
		out.Status, out.Reason = StatusCancelled, "cancelled"
	case timedOut:
		out.Status, out.Reason = StatusTimedOut, fmt.Sprintf("exceeded the %s time limit", spec.Timeout)
	case res == nil:
		out.Status = StatusFailed
		out.Reason = fmt.Sprintf("%s exited with code %d without a result", command.Name, out.ExitCode)
		if tail := lastLines(out.Stderr, 5); tail != "" {
			out.Reason += ": " + tail
		}
	case command.Decode != nil && out.ExitCode != 0 && !res.IsError:
		out.Status, out.Reason = StatusFailed, fmt.Sprintf("%s exited with code %d", command.Name, out.ExitCode)
	case strings.Contains(res.Subtype, "budget"):
		out.Status, out.Reason = StatusBudgetExceeded, "the run hit its budget"
	// A provider other than Anthropic's reports no usage windows, only the
	// API's 429 (docs/spike.md).
	case res.IsError && (mon.rateLimited || res.APIErrorStatus == 429):
		out.Status, out.Reason = StatusRateLimited, "rate limited"
		if rl := mon.rateLimit; rl != nil && rl.RefusesModel() {
			out.Reason = clip(oneLine(res.Result), 300)
		}
	case res.IsError:
		out.Status = StatusFailed
		out.Reason = res.Subtype
		if t := strings.TrimSpace(res.Result); t != "" {
			out.Reason += ": " + clip(oneLine(t), 300)
		}
	default:
		out.Status = StatusSucceeded
	}
	return out
}

// escalate stops the process group: SIGINT, then SIGTERM, then SIGKILL.
func (r *Runner) escalate(pgid int, exited <-chan struct{}) {
	steps := []struct {
		sig  syscall.Signal
		wait time.Duration
	}{
		{syscall.SIGINT, orDefault(r.InterruptGrace, 10*time.Second)},
		{syscall.SIGTERM, orDefault(r.TerminateGrace, 5*time.Second)},
		{syscall.SIGKILL, 0},
	}
	for _, s := range steps {
		if err := syscall.Kill(-pgid, s.sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			r.log().Warn("signal agent", "pid", pgid, "signal", s.sig, "error", err)
		}
		if s.wait == 0 {
			return
		}
		select {
		case <-exited:
			return
		case <-time.After(s.wait):
		}
	}
}

type streamEvent struct {
	Event
	raw []byte
	err error
}

func readEvents(pr *os.File, events chan<- streamEvent, decode bool) {
	defer close(events)
	sc := bufio.NewScanner(pr)
	// Tool results can be large; bufio's 64 KiB default kills runs.
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if decode {
			events <- streamEvent{raw: bytes.Clone(line)}
		} else {
			events <- streamEvent{Event: ParseLine(0, line)}
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		events <- streamEvent{err: err}
	}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return -1
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " | "))
}

// tail keeps the last max bytes written to it.
type tail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTail(max int) *tail { return &tail{max: max} }

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// Purge deletes Claude Code's stored state for a project directory:
// transcripts, file history, and its config entry.
func (r *Runner) Purge(ctx context.Context, dir string) error {
	cmd := exec.CommandContext(ctx, r.bin(), "project", "purge", "-y", dir)
	cmd.Env = BuildEnv(EnvOptions{})
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("claude project purge: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// AuthStatus is what `claude auth status --json` reports for an environment:
// it follows the credentials and provider the environment sets.
type AuthStatus struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod,omitempty"`
	APIProvider      string `json:"apiProvider,omitempty"`
	SubscriptionType string `json:"subscriptionType,omitempty"`
	Email            string `json:"email,omitempty"`
	OrgName          string `json:"orgName,omitempty"`
}

// AuthStatus asks the CLI how env signs in. The CLI exits non-zero when it is
// not signed in, with the report still on stdout.
func (r *Runner) AuthStatus(ctx context.Context, env []string) (AuthStatus, error) {
	cmd := exec.CommandContext(ctx, r.bin(), "auth", "status", "--json")
	cmd.Env = env
	out, err := cmd.Output()
	var st AuthStatus
	if jerr := json.Unmarshal(out, &st); jerr != nil {
		if err == nil {
			err = jerr
		}
		return st, fmt.Errorf("claude auth status: %v", err)
	}
	return st, nil
}
