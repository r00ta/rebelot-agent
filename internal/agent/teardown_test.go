package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeSysfs creates /sys/class/block-style files; a trailing slash means directory.
func fakeSysfs(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// mirroredLVM is two disks, each with one partition, in a RAID1 holding LVM.
func mirroredLVM(arrayState string) map[string]string {
	files := map[string]string{
		"md127/md/array_state": arrayState + "\n",
	}
	for _, disk := range []string{"sdx", "sdy"} {
		partition := disk + "1"
		files[disk+"/"+partition+"/partition"] = "1\n"
		files[partition+"/holders/md127"] = ""
		files["md127/slaves/"+partition] = ""
	}
	if arrayState != "inactive" {
		files["md127/holders/dm-0"] = ""
		files["dm-0/slaves/md127"] = ""
		files["dm-0/dm/name"] = "vg-root\n"
		files["dm-0/dm/uuid"] = "LVM-abc\n"
	}
	return files
}

type teardownRunner struct {
	calls []string
	pvs   string
	fail  func(call string) error
}

func (r *teardownRunner) Run(_ context.Context, command commandSpec) error {
	call := command.name + " " + strings.Join(command.args, " ")
	r.calls = append(r.calls, call)
	if r.fail != nil {
		if err := r.fail(call); err != nil {
			return err
		}
	}
	if command.name == "pvs" {
		_, _ = io.WriteString(command.stdout, `{"report":[{"pv":[`+r.pvs+`]}]}`)
	}
	return nil
}

func pvJSON(name, uuid string) string {
	return fmt.Sprintf(`{"pv_name":%q,"vg_name":"vg","vg_uuid":%q}`, name, uuid)
}

const listPVs = "pvs --reportformat json -o pv_name,vg_name,vg_uuid"

func TestTeardownStopsLVMThenArrays(t *testing.T) {
	for _, state := range []string{"active", "inactive"} {
		t.Run(state, func(t *testing.T) {
			runner := &teardownRunner{pvs: pvJSON("/dev/md127", "uuid-1")}
			executor := &stepExecutor{commands: runner, sysBlockPath: fakeSysfs(t, mirroredLVM(state))}
			if err := executor.teardownStorage(context.Background(), []string{"sdx", "sdy"}, io.Discard, io.Discard); err != nil {
				t.Fatalf("teardownStorage() error = %v", err)
			}
			var want []string
			if state == "inactive" {
				want = append(want, "mdadm --run /dev/md127")
			}
			want = append(want, "udevadm settle", listPVs, listPVs+" /dev/md127",
				"vgchange -an --select vg_uuid=uuid-1", "wipefs -a /dev/md127", "mdadm --stop /dev/md127", "udevadm settle")
			if !reflect.DeepEqual(runner.calls, want) {
				t.Fatalf("commands =\n%s\nwant\n%s", strings.Join(runner.calls, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestTeardownStopsNestedArraysBeforeTheirMembers(t *testing.T) {
	runner := &teardownRunner{}
	executor := &stepExecutor{commands: runner, sysBlockPath: fakeSysfs(t, map[string]string{
		"sdx/holders/md1": "", "sdy/holders/md2": "",
		"md1/md/array_state": "clean", "md1/slaves/sdx": "", "md1/holders/md3": "",
		"md2/md/array_state": "clean", "md2/slaves/sdy": "", "md2/holders/md3": "",
		"md3/md/array_state": "clean", "md3/slaves/md1": "", "md3/slaves/md2": "",
	})}
	if err := executor.teardownStorage(context.Background(), []string{"sdx", "sdy"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	var stops []string
	for _, call := range runner.calls {
		if strings.HasPrefix(call, "mdadm --stop") {
			stops = append(stops, call)
		}
	}
	if len(stops) != 3 || stops[0] != "mdadm --stop /dev/md3" {
		t.Fatalf("array stop order = %q, want md3 first", stops)
	}
}

func TestTeardownRefusesWithoutChanges(t *testing.T) {
	crypt := map[string]string{"sdx/holders/dm-3": "", "dm-3/slaves/sdx": "", "dm-3/dm/name": "secret", "dm-3/dm/uuid": "CRYPT-LUKS2-abc"}
	for _, test := range []struct {
		name  string
		files map[string]string
		pvs   string
		want  string
	}{
		{"array shared with unplanned disk", mirroredLVM("active"), "", "it also uses /dev/sdy1"},
		{"inactive array shared with unplanned disk", mirroredLVM("inactive"), "", "it also uses /dev/sdy1"},
		{"inactive volume group shared with unplanned disk", map[string]string{"sdx/sdx1/partition": "1"},
			pvJSON("/dev/sdx1", "uuid-1") + "," + pvJSON("/dev/sdz1", "uuid-1"), "it also uses /dev/sdz1"},
		{"encrypted volume", crypt, "", "unsupported device-mapper holder"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &teardownRunner{pvs: test.pvs}
			executor := &stepExecutor{commands: runner, sysBlockPath: fakeSysfs(t, test.files)}
			err := executor.teardownStorage(context.Background(), []string{"sdx"}, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("teardownStorage() error = %v, want %q", err, test.want)
			}
			for _, call := range runner.calls {
				if !strings.HasPrefix(call, "pvs ") {
					t.Fatalf("command %q ran before refusal", call)
				}
			}
		})
	}
}

func TestTeardownLeavesUnrelatedVolumeGroupsAlone(t *testing.T) {
	runner := &teardownRunner{pvs: pvJSON("/dev/sdz1", "uuid-other") + "," + pvJSON("/dev/sdx1", "uuid-1") + "," + pvJSON("[unknown]", "uuid-1")}
	executor := &stepExecutor{commands: runner, sysBlockPath: fakeSysfs(t, map[string]string{"sdx/sdx1/partition": "1"})}
	if err := executor.teardownStorage(context.Background(), []string{"sdx"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("group with a lost disk refused: %v", err)
	}
	for _, call := range runner.calls {
		if strings.HasPrefix(call, "wipefs") && call != "wipefs -a /dev/sdx1" {
			t.Fatalf("unexpected erase %q", call)
		}
	}
}

func TestTeardownWithoutLVMTools(t *testing.T) {
	runner := &teardownRunner{fail: func(call string) error {
		if strings.HasPrefix(call, "pvs") {
			return &exec.Error{Name: "pvs", Err: exec.ErrNotFound}
		}
		return nil
	}}
	executor := &stepExecutor{commands: runner, sysBlockPath: fakeSysfs(t, map[string]string{"sdx/": ""})}
	if err := executor.teardownStorage(context.Background(), []string{"sdx"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("plain disk refused without LVM tools: %v", err)
	}
}

func TestEraseDeviceDeactivatesResurfacedLVMAndRetries(t *testing.T) {
	busy := 2
	runner := &teardownRunner{pvs: pvJSON("/dev/md/root", "stale")}
	runner.fail = func(call string) error {
		if strings.HasPrefix(call, "wipefs") && busy > 0 {
			busy--
			return errors.New("device or resource busy")
		}
		return nil
	}
	executor := &stepExecutor{commands: runner}
	if err := executor.eraseDevice(context.Background(), "/dev/md/root", io.Discard, io.Discard); err != nil {
		t.Fatalf("eraseDevice() error = %v", err)
	}
	if got := strings.Count(strings.Join(runner.calls, "\n"), "vgchange -an --select vg_uuid=stale"); got != 3 {
		t.Fatalf("deactivations = %d, want one per attempt", got)
	}
}

func TestErasePartitionsClearsOldPartitions(t *testing.T) {
	runner := &teardownRunner{}
	executor := &stepExecutor{commands: runner, sysBlockPath: fakeSysfs(t, map[string]string{
		"nvme0n1/nvme0n1p1/partition": "1", "nvme0n1/nvme0n1p2/partition": "2", "nvme0n1/queue/": "",
	})}
	if err := executor.erasePartitions(context.Background(), []string{"nvme0n1"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := []string{"wipefs -a /dev/nvme0n1p1", "wipefs -a /dev/nvme0n1p2"}; !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("commands = %q, want %q", runner.calls, want)
	}
}
