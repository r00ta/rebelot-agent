package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type chrootStepFakeRunner struct {
	calls    []commandSpec
	failures map[int]error
}

func (r *chrootStepFakeRunner) Run(_ context.Context, command commandSpec) error {
	command.args = append([]string(nil), command.args...)
	command.env = append([]string(nil), command.env...)
	r.calls = append(r.calls, command)
	return r.failures[len(r.calls)-1]
}

type chrootStepExpectedCall struct {
	name string
	args []string
}

func assertChrootStepCalls(t *testing.T, got []commandSpec, want []chrootStepExpectedCall) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d commands, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].name != want[i].name || !reflect.DeepEqual(got[i].args, want[i].args) {
			t.Errorf("command %d = %s %#v, want %s %#v", i, got[i].name, got[i].args, want[i].name, want[i].args)
		}
	}
}

func chrootStepSetupCalls(target string) []chrootStepExpectedCall {
	calls := make([]chrootStepExpectedCall, 0, 10)
	for _, source := range []string{"/dev", "/dev/pts", "/proc", "/sys", "/run"} {
		mountPoint := filepath.Join(target, source[1:])
		calls = append(calls,
			chrootStepExpectedCall{name: "mount", args: []string{"--rbind", source, mountPoint}},
			chrootStepExpectedCall{name: "mount", args: []string{"--make-rslave", mountPoint}},
		)
	}
	return calls
}

func chrootStepCleanupCalls(target string) []chrootStepExpectedCall {
	calls := make([]chrootStepExpectedCall, 0, 5)
	for _, source := range []string{"/run", "/sys", "/proc", "/dev/pts", "/dev"} {
		calls = append(calls, chrootStepExpectedCall{
			name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, source[1:])},
		})
	}
	return calls
}

func TestExecuteChrootRefusesUnmountedTarget(t *testing.T) {
	target := t.TempDir()
	runner := &chrootStepFakeRunner{}
	executor := &stepExecutor{commands: runner, mountInfoPath: flashTestMountInfoPath(t, t.TempDir())}
	step := Step{Chroot: &ChrootStep{Target: target, Command: []string{"/usr/bin/true"}}}
	err := executor.executeChroot(context.Background(), step, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "distinct whole-filesystem") {
		t.Fatalf("executeChroot() error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("commands ran for unmounted target: %#v", runner.calls)
	}
}

func TestExecuteChrootBindsRunsCommandAndCleansUp(t *testing.T) {
	target := t.TempDir()
	runner := &chrootStepFakeRunner{}
	executor := &stepExecutor{commands: runner, mountInfoPath: flashTestMountInfoPath(t, target)}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	step := Step{Chroot: &ChrootStep{
		Target:      target,
		Command:     []string{"/bin/sh", "-c", "grub-install /dev/vda && update-grub && update-initramfs -u"},
		Environment: []string{"DEBIAN_FRONTEND=noninteractive", "KERNEL_INSTALL_LAYOUT=bls"},
	}}

	if err := executor.executeChroot(context.Background(), step, stdout, stderr); err != nil {
		t.Fatalf("executeChroot() error = %v", err)
	}

	want := append(chrootStepSetupCalls(target),
		chrootStepExpectedCall{name: "chroot", args: []string{
			target, "/bin/sh", "-c", "grub-install /dev/vda && update-grub && update-initramfs -u",
		}},
	)
	want = append(want, chrootStepCleanupCalls(target)...)
	assertChrootStepCalls(t, runner.calls, want)

	command := runner.calls[10]
	wantEnvironment := []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"LANG=C.UTF-8",
		"DEBIAN_FRONTEND=noninteractive",
		"KERNEL_INSTALL_LAYOUT=bls",
	}
	if !reflect.DeepEqual(command.env, wantEnvironment) {
		t.Errorf("chroot environment = %#v, want %#v", command.env, wantEnvironment)
	}
	if command.stdout != io.Writer(stdout) || command.stderr != io.Writer(stderr) {
		t.Errorf("chroot did not inherit stdout/stderr: stdout=%v stderr=%v", command.stdout, command.stderr)
	}
	for _, directory := range []string{"dev/pts", "proc", "sys", "run"} {
		info, err := os.Stat(filepath.Join(target, directory))
		if err != nil {
			t.Errorf("mount point %s: %v", directory, err)
		} else if !info.IsDir() {
			t.Errorf("mount point %s is not a directory", directory)
		}
	}
}

func TestExecuteChrootJoinsCommandAndCleanupErrors(t *testing.T) {
	target := t.TempDir()
	commandError := errors.New("kernel-install failed")
	cleanupError := errors.New("run is busy")
	runner := &chrootStepFakeRunner{failures: map[int]error{10: commandError, 11: cleanupError}}
	executor := &stepExecutor{commands: runner, mountInfoPath: flashTestMountInfoPath(t, target)}
	step := Step{Chroot: &ChrootStep{Target: target, Command: []string{"kernel-install", "add", "6.12.0", "/vmlinuz"}}}

	err := executor.executeChroot(context.Background(), step, io.Discard, io.Discard)
	if !errors.Is(err, commandError) || !errors.Is(err, cleanupError) {
		t.Fatalf("executeChroot() error = %v, want command and cleanup errors", err)
	}

	want := append(chrootStepSetupCalls(target),
		chrootStepExpectedCall{name: "chroot", args: []string{target, "kernel-install", "add", "6.12.0", "/vmlinuz"}},
	)
	want = append(want, chrootStepCleanupCalls(target)...)
	want = append(want, chrootStepExpectedCall{name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, "run")}})
	assertChrootStepCalls(t, runner.calls, want)
}

func TestExecuteChrootCleansUpAfterPartialSetupFailure(t *testing.T) {
	target := t.TempDir()
	setupError := errors.New("cannot change proc propagation")
	runner := &chrootStepFakeRunner{failures: map[int]error{5: setupError}}
	executor := &stepExecutor{commands: runner, mountInfoPath: flashTestMountInfoPath(t, target)}
	step := Step{Chroot: &ChrootStep{Target: target, Command: []string{"resize2fs", "/dev/vda2"}}}

	err := executor.executeChroot(context.Background(), step, io.Discard, io.Discard)
	if !errors.Is(err, setupError) {
		t.Fatalf("executeChroot() error = %v, want setup error", err)
	}

	want := []chrootStepExpectedCall{
		{name: "mount", args: []string{"--rbind", "/dev", filepath.Join(target, "dev")}},
		{name: "mount", args: []string{"--make-rslave", filepath.Join(target, "dev")}},
		{name: "mount", args: []string{"--rbind", "/dev/pts", filepath.Join(target, "dev/pts")}},
		{name: "mount", args: []string{"--make-rslave", filepath.Join(target, "dev/pts")}},
		{name: "mount", args: []string{"--rbind", "/proc", filepath.Join(target, "proc")}},
		{name: "mount", args: []string{"--make-rslave", filepath.Join(target, "proc")}},
		{name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, "proc")}},
		{name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, "dev/pts")}},
		{name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, "dev")}},
	}
	assertChrootStepCalls(t, runner.calls, want)
}
