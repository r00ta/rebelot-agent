package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDecodeRunIsStrict(t *testing.T) {
	const valid = `{"api_version":"rebelot/v1alpha1","run_id":"r","machine_id":"m","steps":[],"completion":{"action":"idle"}}`
	if _, err := decodeRun([]byte(valid + "\n")); err != nil {
		t.Fatalf("valid run rejected: %v", err)
	}
	for name, data := range map[string]string{
		"misspelled safety field": `{"steps":[{"partition":{"disks":[{"path":"x","identiy":{"serial":"s"}}]}}]}`,
		"truncated":               `{"api_version":`,
		"trailing data":           valid + valid,
	} {
		if _, err := decodeRun([]byte(data)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestMalformedRunIsReportedOnce(t *testing.T) {
	requests := 0
	failed := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/run") {
			requests++
			_, _ = io.WriteString(w, "{")
		}
		if strings.Contains(string(body), `"stage":"failed"`) {
			failed <- struct{}{}
		}
	}))
	defer server.Close()
	a, err := New(Config{Controller: server.URL, MachineID: "m", AgentToken: "t", WorkDir: t.TempDir(), RetryInterval: time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-failed:
	case <-ctx.Done():
		t.Fatal("malformed run was never reported")
	}
	cancel()
	<-done
	if requests != 1 {
		t.Fatalf("run requested %d times, want 1", requests)
	}
}

func TestScriptMayLeaveBackgroundProcess(t *testing.T) {
	defer func(delay time.Duration) { commandWaitDelay = delay }(commandWaitDelay)
	commandWaitDelay = 100 * time.Millisecond
	spec := commandSpec{name: "/bin/sh", args: []string{"-c", "sleep 20 & exit 0"}, stdout: newTailBuffer(16), stderr: newTailBuffer(16), allowBackground: true}
	if err := (osCommandRunner{}).Run(context.Background(), spec); err != nil {
		t.Fatalf("successful script with a background child: %v", err)
	}
	spec.args[1] = "sleep 20 & exit 3"
	if err := (osCommandRunner{}).Run(context.Background(), spec); exitStatus(err) != 3 {
		t.Fatalf("failing script error = %v, want exit status 3", err)
	}
}

func TestSilentImageServer(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		<-release
	}))
	defer server.Close()
	defer close(release)
	executor := newStepExecutor(t.TempDir(), 16, time.Minute)
	executor.setDownloadTimeout(100 * time.Millisecond)
	if _, err := executor.http.Get(server.URL + "/headers"); err == nil {
		t.Fatal("server without response headers did not time out")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/stream", nil)
	response, err := executor.http.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	_, err = io.ReadAll(&stallReader{reader: response.Body, timeout: 100 * time.Millisecond, cancel: cancel})
	if err == nil || !strings.Contains(err.Error(), "no data received") {
		t.Fatalf("stalled stream error = %v", err)
	}
}

func TestKillChrootProcessesOnlyInsideTarget(t *testing.T) {
	start := func() *exec.Cmd {
		command := exec.Command("sleep", "30")
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
		return command
	}
	inside, outside := start(), start()
	target, proc := t.TempDir(), t.TempDir()
	for command, root := range map[*exec.Cmd]string{inside: target, outside: target + "-other"} {
		directory := filepath.Join(proc, strconv.Itoa(command.Process.Pid))
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(root, filepath.Join(directory, "root")); err != nil {
			t.Fatal(err)
		}
	}
	(&stepExecutor{procPath: proc}).killChrootProcesses(target)
	_ = inside.Wait()
	if status, ok := inside.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
		t.Fatalf("process inside target ended with %v, want SIGKILL", inside.ProcessState)
	}
	if err := outside.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("process outside target was killed: %v", err)
	}
}

func TestValidatePartitionRejectsPlansThatFailAfterWiping(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*PartitionStep)
		want   string
	}{
		{"xfs label", func(p *PartitionStep) {
			p.Filesystems[1].Type, p.Mounts[0].Type, p.Filesystems[1].Label = "xfs", "xfs", "thirteenchars"
		}, "12-byte limit"},
		{"ext4 label", func(p *PartitionStep) { p.Filesystems[1].Label = "seventeen-chars-x" }, "16-byte limit"},
		{"vfat label", func(p *PartitionStep) { p.Filesystems[0].Label = "TWELVE-CHARS" }, "11-byte limit"},
		{"mount type", func(p *PartitionStep) { p.Mounts[0].Type = "xfs" }, "does not match"},
		{"no root mount", func(p *PartitionStep) { p.Mounts = p.Mounts[1:] }, "installed root /"},
	} {
		t.Run(test.name, func(t *testing.T) {
			partition := validPartitionForValidation()
			test.mutate(partition)
			if err := validatePartition(partition); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validatePartition() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestValidateGroupCapacity(t *testing.T) {
	const gib = uint64(1) << 30
	for _, test := range []struct {
		level   int
		members int
		usable  uint64 // in members
	}{{0, 2, 2}, {1, 2, 1}, {5, 3, 2}, {6, 4, 2}, {10, 4, 2}} {
		plan := &PartitionStep{Arrays: []RAIDArray{{Name: "pv", Level: test.level}}, Groups: []VolumeGroup{{
			Name: "vg", PhysicalVolumes: []string{"/dev/md/pv"}, LogicalVolumes: []LogicalVolume{{Name: "a", SizeBytes: test.usable*gib - 4<<20}},
		}}}
		sectors := make(map[string]uint64)
		for i := range test.members {
			path := "/dev/disk/by-id/d" + strconv.Itoa(i)
			plan.Disks = append(plan.Disks, DiskLayout{Path: path, Partitions: []Partition{{Number: 1, StartSector: 256, EndSector: 255 + gib/4096}}})
			plan.Arrays[0].Members = append(plan.Arrays[0].Members, path+"-part1")
			sectors[path] = 4096
		}
		if err := validateGroupCapacity(plan, sectors); err != nil {
			t.Errorf("RAID%d: fitting volume refused: %v", test.level, err)
		}
		plan.Groups[0].LogicalVolumes = append(plan.Groups[0].LogicalVolumes, LogicalVolume{Name: "b", SizeBytes: 4 << 20})
		if err := validateGroupCapacity(plan, sectors); err == nil {
			t.Errorf("RAID%d: oversized volumes accepted", test.level)
		}
	}
}
