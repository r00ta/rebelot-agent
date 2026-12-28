package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type partitionRecordedCommand struct {
	name string
	args []string
}

type partitionFakeCommandRunner struct {
	calls        []partitionRecordedCommand
	lsblkOutput  string
	lsblkOutputs map[string]string
	pvsOutput    string
	failAt       int
}

func (f *partitionFakeCommandRunner) Run(_ context.Context, command commandSpec) error {
	f.calls = append(f.calls, partitionRecordedCommand{
		name: command.name,
		args: append([]string(nil), command.args...),
	})
	if command.name == "lsblk" && command.stdout != nil {
		output := f.lsblkOutput
		if f.lsblkOutputs != nil {
			output = f.lsblkOutputs[command.args[len(command.args)-1]]
		}
		_, _ = io.WriteString(command.stdout, output)
	}
	if command.name == "pvs" {
		output := f.pvsOutput
		if output == "" {
			output = `{"report":[{"pv":[]}]}`
		}
		_, _ = io.WriteString(command.stdout, output)
	}
	if f.failAt != 0 && len(f.calls) == f.failAt {
		return errors.New("injected command failure")
	}
	return nil
}

func TestEnsureStagingTargetEmpty(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	if err := ensureStagingTargetEmpty(missing); err != nil {
		t.Fatalf("missing staging target refused: %v", err)
	}

	empty := t.TempDir()
	if err := ensureStagingTargetEmpty(empty); err != nil {
		t.Fatalf("empty staging target refused: %v", err)
	}

	occupied := t.TempDir()
	if err := os.WriteFile(filepath.Join(occupied, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("populate staging target: %v", err)
	}
	if err := ensureStagingTargetEmpty(occupied); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("populated staging target error = %v", err)
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("create staging file: %v", err)
	}
	if err := ensureStagingTargetEmpty(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("file staging target error = %v", err)
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatalf("create staging symlink: %v", err)
	}
	if err := ensureStagingTargetEmpty(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink staging target error = %v", err)
	}
}

func TestExecutePartitionRefusesOccupiedStagingTargetBeforeWrites(t *testing.T) {
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("populate staging target: %v", err)
	}
	runner := &partitionFakeCommandRunner{}
	executor := newStepExecutor(t.TempDir(), 4096, time.Minute)
	executor.commands = runner
	step := Step{Partition: &PartitionStep{
		Target: target,
		Disks: []DiskLayout{{Path: "/dev/vda", Partitions: []Partition{{
			Number: 1, StartSector: 2048, EndSector: 4095, TypeGUID: linuxRAIDTypeGUID, UUID: "11111111-1111-4111-8111-111111111111",
		}}}},
		Mounts: []Mount{{Source: "/dev/vda1", Target: "/", Type: "ext4"}},
	}}
	err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("occupied staging target error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("partition executed commands before refusing target: %v", runner.calls)
	}
}

func TestExecutePartitionUsesExactPlanAndMountsInOrder(t *testing.T) {
	target := t.TempDir()
	runner := &partitionFakeCommandRunner{lsblkOutputs: map[string]string{
		"/dev/vda": `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":107374182400,"log-sec":512,"mountpoints":[null],"children":[{"path":"/dev/vda1","type":"part","size":1127219200,"log-sec":512,"mountpoints":[null]}]}]}`,
		"/dev/vdb": `{"blockdevices":[{"path":"/dev/vdb","type":"disk","size":107374182400,"log-sec":512,"mountpoints":[null]}]}`,
	}}
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	step := Step{Partition: &PartitionStep{
		Target: target,
		Disks: []DiskLayout{
			{
				Path: "/dev/vda",
				Partitions: []Partition{
					{Number: 1, StartSector: 2048, EndSector: 1050623, TypeGUID: "C12A7328-F81F-11D2-BA4B-00A0C93EC93B", UUID: "11111111-1111-1111-1111-111111111111", Name: "EFI system"},
					{Number: 3, StartSector: 1050624, EndSector: 4194303, TypeGUID: "0FC63DAF-8483-4772-8E79-3D69D8477DE4", UUID: "33333333-3333-3333-3333-333333333333"},
				},
			},
			{Path: "/dev/vdb"},
		},
		Filesystems: []Filesystem{
			{Source: "/dev/vda1", Type: "vfat", Label: "ESP", Options: []string{"-F", "32"}},
			{Source: "/dev/vda3", Type: "ext4", Label: "root", Options: []string{"-m", "0"}},
			{Source: "/dev/vda4", Type: "xfs", Options: []string{"-f"}},
			{Source: "/dev/vda5", Type: "swap", Label: "swap"},
			{Source: "/dev/vda6", Type: "xfs", Label: "data"},
		},
		Mounts: []Mount{
			{Source: "/dev/vda3", Target: "/", Type: "ext4", Options: []string{"noatime", "nodiscard"}},
			{Source: "/dev/vda1", Target: "/boot/efi", Type: "vfat", Options: []string{"umask=0077"}},
		},
	}}

	if err := executor.executePartition(context.Background(), step, io.Discard, io.Discard); err != nil {
		t.Fatalf("executePartition() error = %v", err)
	}

	want := []partitionRecordedCommand{
		{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vda"}},
		{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vdb"}},
		{name: "pvs", args: []string{"--reportformat", "json", "-o", "pv_name,vg_name,vg_uuid"}},
		{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vda"}},
		{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vdb"}},
		{name: "wipefs", args: []string{"-a", "/dev/vda"}},
		{name: "sgdisk", args: []string{"--zap-all", "/dev/vda"}},
		{name: "sgdisk", args: []string{"--clear", "--new=1:2048:1050623", "--typecode=1:C12A7328-F81F-11D2-BA4B-00A0C93EC93B", "--partition-guid=1:11111111-1111-1111-1111-111111111111", "--change-name=1:EFI system", "--new=3:1050624:4194303", "--typecode=3:0FC63DAF-8483-4772-8E79-3D69D8477DE4", "--partition-guid=3:33333333-3333-3333-3333-333333333333", "/dev/vda"}},
		{name: "wipefs", args: []string{"-a", "/dev/vdb"}},
		{name: "sgdisk", args: []string{"--zap-all", "/dev/vdb"}},
		{name: "sgdisk", args: []string{"--clear", "/dev/vdb"}},
		{name: "udevadm", args: []string{"settle"}},
		{name: "mkfs.vfat", args: []string{"-F", "32", "-n", "ESP", "/dev/vda1"}},
		{name: "mkfs.ext4", args: []string{"-m", "0", "-L", "root", "/dev/vda3"}},
		{name: "mkfs.xfs", args: []string{"-f", "/dev/vda4"}},
		{name: "mkswap", args: []string{"-L", "swap", "/dev/vda5"}},
		{name: "mkfs.xfs", args: []string{"-f", "-L", "data", "/dev/vda6"}},
		{name: "udevadm", args: []string{"settle"}},
		{name: "mount", args: []string{"--bind", target, target}},
		{name: "mount", args: []string{"--make-rprivate", target}},
		{name: "mount", args: []string{"-t", "ext4", "-o", "noatime,nodiscard", "/dev/vda3", target}},
		{name: "mount", args: []string{"-t", "vfat", "-o", "umask=0077", "/dev/vda1", filepath.Join(target, "boot/efi")}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("commands =\n%#v\nwant\n%#v", runner.calls, want)
	}
	wantMounts := []string{target, target, filepath.Join(target, "boot/efi")}
	if !reflect.DeepEqual(executor.mounts.paths, wantMounts) {
		t.Fatalf("tracked mounts = %q, want %q", executor.mounts.paths, wantMounts)
	}
}

func TestExecutePartitionRefusesMountedDiskBeforeWriting(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		mountpoint string
	}{
		{name: "disk", output: `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":["/mnt"]}]}`, mountpoint: "/mnt"},
		{name: "nested child swap", output: `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null],"children":[{"path":"/dev/vda1","type":"disk","size":536870912,"log-sec":512,"mountpoints":[null],"children":[{"path":"/dev/mapper/swap","type":"disk","size":536870912,"log-sec":512,"mountpoints":["[SWAP]"]}]}]}]}`, mountpoint: "[SWAP]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &partitionFakeCommandRunner{lsblkOutput: test.output}
			executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
			step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{Path: "/dev/vda"}}}}

			err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), test.mountpoint) {
				t.Fatalf("executePartition() error = %v, want mountpoint %q", err, test.mountpoint)
			}
			want := []partitionRecordedCommand{{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vda"}}}
			if !reflect.DeepEqual(runner.calls, want) {
				t.Fatalf("commands = %#v, want inspection only %#v", runner.calls, want)
			}
		})
	}
}
func TestExecutePartitionRejectsOutOfRangeGPTBeforeWriting(t *testing.T) {
	runner := &partitionFakeCommandRunner{lsblkOutput: `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`}
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{
		Path: "/dev/vda",
		Partitions: []Partition{{
			Number: 1, StartSector: 2048, EndSector: 2097152,
			TypeGUID: "0fc63daf-8483-4772-8e79-3d69d8477de4",
			UUID:     "11111111-1111-1111-1111-111111111111",
		}},
	}}}}

	err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("executePartition() succeeded with an end sector beyond the disk")
	}
	if len(runner.calls) != 1 || runner.calls[0].name != "lsblk" {
		t.Fatalf("commands = %#v, want disk inspection only before rejecting the plan", runner.calls)
	}
}

func TestValidateGPTPartitionBoundsHonorsLogicalSectorSize(t *testing.T) {
	tests := []struct {
		name              string
		sizeBytes         uint64
		logicalSectorSize uint64
		startSector       uint64
		endSector         uint64
		wantErr           bool
	}{
		{name: "512-byte sectors at usable boundaries", sizeBytes: 1 << 30, logicalSectorSize: 512, startSector: 34, endSector: 2097118},
		{name: "4K sectors at usable boundaries", sizeBytes: 1 << 30, logicalSectorSize: 4096, startSector: 6, endSector: 262138},
		{name: "before primary GPT metadata", sizeBytes: 1 << 30, logicalSectorSize: 512, startSector: 33, endSector: 4095, wantErr: true},
		{name: "inside backup GPT metadata", sizeBytes: 1 << 30, logicalSectorSize: 512, startSector: 2048, endSector: 2097119, wantErr: true},
		{name: "missing disk size", sizeBytes: 0, logicalSectorSize: 512, startSector: 34, endSector: 1000, wantErr: true},
		{name: "missing logical sector size", sizeBytes: 1 << 30, logicalSectorSize: 0, startSector: 34, endSector: 1000, wantErr: true},
		{name: "non-integral sector capacity", sizeBytes: (1 << 30) + 1, logicalSectorSize: 512, startSector: 34, endSector: 1000, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			disk := DiskLayout{Path: "/dev/vda", Partitions: []Partition{{Number: 1, StartSector: test.startSector, EndSector: test.endSector}}}
			device := partitionLSBLKDevice{SizeBytes: test.sizeBytes, LogicalSectorSize: test.logicalSectorSize}
			err := validateGPTPartitionBounds(disk, device)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateGPTPartitionBounds() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestExecutePartitionRejectsPartitionDeviceBeforeWriting(t *testing.T) {
	runner := &partitionFakeCommandRunner{lsblkOutput: `{"blockdevices":[{"path":"/dev/vda1","type":"part","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`}
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{Path: "/dev/vda1"}}}}
	err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not a whole disk") {
		t.Fatalf("executePartition() error = %v", err)
	}
	if len(runner.calls) != 1 || runner.calls[0].name != "lsblk" {
		t.Fatalf("commands = %#v, want inspection only", runner.calls)
	}
}

func TestExecutePartitionRejectsDuplicateResolvedDisk(t *testing.T) {
	runner := &partitionFakeCommandRunner{lsblkOutputs: map[string]string{
		"/dev/disk/by-id/one": `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`,
		"/dev/disk/by-id/two": `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`,
	}}
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{Path: "/dev/disk/by-id/one"}, {Path: "/dev/disk/by-id/two"}}}}
	err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "both resolve to physical disk") {
		t.Fatalf("executePartition() error = %v", err)
	}
	if len(runner.calls) != 2 || runner.calls[0].name != "lsblk" || runner.calls[1].name != "lsblk" {
		t.Fatalf("commands = %#v, want inspection only", runner.calls)
	}
}

func TestExecutePartitionChecksEveryDiskBeforeWriting(t *testing.T) {
	runner := &partitionFakeCommandRunner{lsblkOutputs: map[string]string{
		"/dev/vda": `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`,
		"/dev/vdb": `{"blockdevices":[{"path":"/dev/vdb","type":"disk","size":1073741824,"log-sec":512,"mountpoints":["/mnt"]}]}`,
	}}
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{Path: "/dev/vda"}, {Path: "/dev/vdb"}}}}
	err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "/mnt") {
		t.Fatalf("executePartition() error = %v", err)
	}
	want := []partitionRecordedCommand{
		{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vda"}},
		{name: "lsblk", args: []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", "/dev/vdb"}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("commands = %#v, want inspection only %#v", runner.calls, want)
	}
}

func TestExecutePartitionChecksExpectedIdentityBeforeWriting(t *testing.T) {
	tests := []struct {
		name       string
		identity   *DiskIdentity
		output     string
		wantErr    string
		wantWrites bool
	}{
		{
			name:     "serial mismatch aborts before writes",
			identity: &DiskIdentity{Serial: "expected-serial"},
			output:   `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null],"serial":"other-serial","wwn":"0x500abc"}]}`,
			wantErr:  "disk serial mismatch",
		},
		{
			name:       "matching normalized WWN proceeds",
			identity:   &DiskIdentity{Serial: "drive-1", WWN: "wwn-0x500ABC"},
			output:     `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null],"serial":"drive-1","wwn":"0X500abc"}]}`,
			wantWrites: true,
		},
		{
			name:     "missing expected WWN aborts before writes",
			identity: &DiskIdentity{WWN: "eui.1234"},
			output:   `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`,
			wantErr:  "lsblk omitted WWN",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &partitionFakeCommandRunner{lsblkOutput: test.output}
			executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
			step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{
				Path: "/dev/disk/by-id/test-disk", Identity: test.identity,
				Partitions: []Partition{{
					Number: 1, StartSector: 2048, EndSector: 4095,
					TypeGUID: "0fc63daf-8483-4772-8e79-3d69d8477de4", UUID: "11111111-1111-4111-8111-111111111111",
				}},
			}}}}
			err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("executePartition() error = %v, want %q", err, test.wantErr)
				}
				for _, call := range runner.calls {
					if call.name == "wipefs" || call.name == "sgdisk" {
						t.Fatalf("destructive command %q ran after identity mismatch", call.name)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("matching identity rejected: %v", err)
			}
			if !test.wantWrites {
				t.Fatal("test case must specify expected write behavior")
			}
			foundWipe := false
			for _, call := range runner.calls {
				if call.name == "wipefs" {
					foundWipe = true
				}
			}
			if !foundWipe {
				t.Fatal("matching identity did not proceed to partition writes")
			}
		})
	}
}

func TestValidatePartitionRejectsEmptyDiskIdentity(t *testing.T) {
	partition := &PartitionStep{Disks: []DiskLayout{{
		Path:     "/dev/disk/by-id/test-disk",
		Identity: &DiskIdentity{},
		Partitions: []Partition{
			{Number: 1, StartSector: 2048, EndSector: 4095, TypeGUID: "c12a7328-f81f-11d2-ba4b-00a0c93ec93b", UUID: "11111111-1111-4111-8111-111111111111"},
			{Number: 2, StartSector: 4096, EndSector: 8191, TypeGUID: "0fc63daf-8483-4772-8e79-3d69d8477de4", UUID: "22222222-2222-4222-8222-222222222222"},
		},
	}}}
	if err := validatePartition(partition); err == nil || !strings.Contains(err.Error(), "disk identity must contain a serial or WWN") {
		t.Fatalf("validatePartition() error = %v, want empty identity rejection", err)
	}
}
func TestExecutePartitionStopsAtFailedCommand(t *testing.T) {
	runner := &partitionFakeCommandRunner{
		lsblkOutput: `{"blockdevices":[{"path":"/dev/vda","type":"disk","size":1073741824,"log-sec":512,"mountpoints":[null]}]}`,
		failAt:      6,
	}
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	step := Step{Partition: &PartitionStep{Disks: []DiskLayout{{
		Path: "/dev/vda",
		Partitions: []Partition{
			{Number: 1, StartSector: 2048, EndSector: 4095, TypeGUID: "type-one", UUID: "uuid-one"},
			{Number: 2, StartSector: 4096, EndSector: 8191, TypeGUID: "type-two", UUID: "uuid-two"},
		},
	}}}}

	err := executor.executePartition(context.Background(), step, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "create partitions on disk /dev/vda") {
		t.Fatalf("executePartition() error = %v, want partition context", err)
	}
	if len(runner.calls) != 6 {
		t.Fatalf("executed %d commands, want exactly 6: %#v", len(runner.calls), runner.calls)
	}
	if got := fmt.Sprint(runner.calls[len(runner.calls)-1].args); got != "[--clear --new=1:2048:4095 --typecode=1:type-one --partition-guid=1:uuid-one --new=2:4096:8191 --typecode=2:type-two --partition-guid=2:uuid-two /dev/vda]" {
		t.Fatalf("failed command args = %s", got)
	}
}
