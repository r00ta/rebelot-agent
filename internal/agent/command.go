package agent

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"
)

// commandWaitDelay is how long to wait for output after a command exits.
var commandWaitDelay = 5 * time.Second

// commandSpec contains an argv invocation; no shell is introduced implicitly.
type commandSpec struct {
	name   string
	args   []string
	dir    string
	env    []string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	// allowBackground accepts a successful command whose background children
	// still hold its output open. Their later output is discarded.
	allowBackground bool
}

type commandRunner interface {
	Run(ctx context.Context, command commandSpec) error
}

type osCommandRunner struct{}

func (osCommandRunner) Run(ctx context.Context, command commandSpec) error {
	cmd := exec.CommandContext(ctx, command.name, command.args...)
	cmd.Dir = command.dir
	cmd.Env = command.env
	cmd.Stdin = command.stdin
	cmd.Stdout = command.stdout
	cmd.Stderr = command.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = commandWaitDelay
	err := cmd.Run()
	if command.allowBackground && errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		return nil
	}
	return err
}

// exitStatus extracts an external command's status while retaining -1 for
// setup, validation, context, and other non-exit failures.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode()
	}
	return -1
}
