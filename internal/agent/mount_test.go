package agent

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
)

type mountCleanupFakeRunner struct {
	calls    []string
	failOnce string
	args     [][]string
}

func (r *mountCleanupFakeRunner) Run(_ context.Context, command commandSpec) error {
	path := command.args[len(command.args)-1]
	r.calls = append(r.calls, path)
	r.args = append(r.args, append([]string(nil), command.args...))
	if path == r.failOnce {
		r.failOnce = ""
		return errors.New("target busy")
	}
	return nil
}

func TestMountCleanupRetainsFailuresForRetry(t *testing.T) {
	runner := &mountCleanupFakeRunner{failOnce: "/target"}
	mounts := &mountTracker{paths: []string{"/target", "/target/boot"}}
	if err := mounts.cleanup(context.Background(), runner, io.Discard); err == nil {
		t.Fatal("first cleanup succeeded despite injected unmount failure")
	}
	if !reflect.DeepEqual(mounts.paths, []string{"/target"}) {
		t.Fatalf("remaining mounts = %q, want failed root", mounts.paths)
	}
	if err := mounts.cleanup(context.Background(), runner, io.Discard); err != nil {
		t.Fatalf("retry cleanup: %v", err)
	}
	if len(mounts.paths) != 0 {
		t.Fatalf("mounts remain after retry: %q", mounts.paths)
	}
	if want := []string{"/target/boot", "/target", "/target"}; !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("unmount calls = %q, want %q", runner.calls, want)
	}
}

func TestMountCleanupUsesRecursiveUnmountOnlyForBinds(t *testing.T) {
	runner := &mountCleanupFakeRunner{}
	mounts := &mountTracker{}
	mounts.track("/mnt/target")
	mounts.track("/mnt/target/dev", true)
	if err := mounts.cleanup(context.Background(), runner, io.Discard); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	want := [][]string{{"--verbose", "-R", "/mnt/target/dev"}, {"--verbose", "/mnt/target"}}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("umount argv = %#v, want %#v", runner.args, want)
	}
}
