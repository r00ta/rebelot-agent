package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (e *stepExecutor) executeChroot(ctx context.Context, step Step, stdout, stderr io.Writer) (err error) {
	chroot := step.Chroot
	if err := e.requireMountpoint(chroot.Target); err != nil {
		return fmt.Errorf("refuse chroot target: %w", err)
	}
	mounts := &mountTracker{}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		// Package scripts and similar commands may leave daemons behind, which
		// would keep the target busy.
		e.killChrootProcesses(chroot.Target)
		if cleanupErr := mounts.cleanup(cleanupCtx, e.commands, stderr); cleanupErr != nil {
			retryErr := mounts.cleanup(cleanupCtx, e.commands, stderr)
			err = errors.Join(err, cleanupErr, retryErr)
		}
	}()

	for _, source := range []string{"/dev", "/dev/pts", "/proc", "/sys", "/run"} {
		target := filepath.Join(chroot.Target, strings.TrimPrefix(source, "/"))
		if err := os.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("create chroot mount point %s: %w", target, err)
		}
		if err := e.run(ctx, commandSpec{
			name: "mount", args: []string{"--rbind", source, target}, stderr: stderr,
		}); err != nil {
			return fmt.Errorf("rbind %s at %s: %w", source, target, err)
		}
		mounts.track(target, true)
		if err := e.run(ctx, commandSpec{
			name: "mount", args: []string{"--make-rslave", target}, stderr: stderr,
		}); err != nil {
			return fmt.Errorf("make %s rslave: %w", target, err)
		}
	}

	args := make([]string, 0, len(chroot.Command)+1)
	args = append(args, chroot.Target)
	args = append(args, chroot.Command...)
	if err := e.run(ctx, commandSpec{
		name:   "chroot",
		args:   args,
		env:    append(baseEnvironment(), chroot.Environment...),
		stdout: stdout,
		stderr: stderr,

		allowBackground: true,
	}); err != nil {
		return fmt.Errorf("chroot %s: %w", chroot.Target, err)
	}
	return nil
}

const chrootKillAttempts = 20

// killChrootProcesses kills every process whose root directory is the target.
// It repeats until none is left, because a process may fork while being killed.
func (e *stepExecutor) killChrootProcesses(target string) {
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil || resolved == "/" || e.procPath == "" {
		return
	}
	for range chrootKillAttempts {
		entries, err := os.ReadDir(e.procPath)
		if err != nil {
			return
		}
		found := false
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 1 || pid == os.Getpid() {
				continue
			}
			root, err := os.Readlink(filepath.Join(e.procPath, entry.Name(), "root"))
			if err != nil || (root != resolved && !strings.HasPrefix(root, resolved+"/")) {
				continue
			}
			found = true
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if !found {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
