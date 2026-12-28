package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

func allRAIDTestPlan() (PartitionStep, *partitionFakeCommandRunner, []RAIDArray) {
	disks := make([]DiskLayout, 4)
	lsblkOutputs := make(map[string]string, len(disks))
	for diskIndex := range disks {
		path := fmt.Sprintf("/dev/disk/by-id/raid-test-%d", diskIndex)
		resolved := fmt.Sprintf("/dev/vd%c", 'a'+diskIndex)
		lsblkOutputs[path] = fmt.Sprintf(`{"blockdevices":[{"path":%q,"type":"disk","size":2147483648,"log-sec":512,"mountpoints":[null]}]}`, resolved)
		partitions := make([]Partition, 5)
		for partitionIndex := range partitions {
			number := partitionIndex + 2
			identity := diskIndex*10 + number
			partitions[partitionIndex] = Partition{
				Number:      number,
				StartSector: uint64(number * 262144),
				EndSector:   uint64(number*262144 + 262143),
				TypeGUID:    linuxRAIDTypeGUID,
				UUID:        fmt.Sprintf("%08x-1111-4111-8111-%012x", identity, identity),
			}
		}
		disks[diskIndex] = DiskLayout{Path: path, Partitions: partitions}
	}
	member := func(partitionNumber, diskIndex int) string {
		identity := diskIndex*10 + partitionNumber
		return fmt.Sprintf("/dev/disk/by-partuuid/%08x-1111-4111-8111-%012x", identity, identity)
	}
	arrays := []RAIDArray{
		{Name: "stripe", Level: 0, Members: []string{member(2, 0), member(2, 1)}},
		{Name: "mirror", Level: 1, Members: []string{member(3, 0), member(3, 1)}, SpareMembers: []string{member(3, 2)}},
		{Name: "parity5", Level: 5, Members: []string{member(4, 0), member(4, 1), member(4, 2)}},
		{Name: "parity6", Level: 6, Members: []string{member(5, 0), member(5, 1), member(5, 2), member(5, 3)}},
		{Name: "stripe-mirror", Level: 10, Members: []string{member(6, 0), member(6, 1), member(6, 2), member(6, 3)}},
	}
	filesystems := make([]Filesystem, len(arrays))
	for i, array := range arrays {
		filesystems[i] = Filesystem{Source: "/dev/md/" + array.Name, Type: "ext4", Label: array.Name}
	}
	return PartitionStep{Disks: disks, Arrays: arrays, Filesystems: filesystems}, &partitionFakeCommandRunner{lsblkOutputs: lsblkOutputs}, arrays
}

func TestExecutePartitionCreatesEverySupportedRAIDLevel(t *testing.T) {
	plan, runner, arrays := allRAIDTestPlan()
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	if err := executor.executePartition(context.Background(), Step{Partition: &plan}, io.Discard, io.Discard); err != nil {
		t.Fatalf("executePartition() error = %v", err)
	}

	var mdadmCalls []partitionRecordedCommand
	var mkfsCalls []partitionRecordedCommand
	for _, call := range runner.calls {
		switch call.name {
		case "mdadm":
			mdadmCalls = append(mdadmCalls, call)
		case "mkfs.ext4":
			mkfsCalls = append(mkfsCalls, call)
		}
	}
	if len(mdadmCalls) != len(arrays) {
		t.Fatalf("mdadm calls = %d, want %d", len(mdadmCalls), len(arrays))
	}
	if len(mkfsCalls) != len(arrays) {
		t.Fatalf("mkfs.ext4 calls = %d, want one per array", len(arrays))
	}
	for i, array := range arrays {
		args := mdadmCalls[i].args
		if len(args) < 2 || args[0] != "--create" || args[1] != "/dev/md/"+array.Name {
			t.Fatalf("array %s command = %#v", array.Name, args)
		}
		if !raidTestHasArg(args, "--level="+fmt.Sprint(array.Level)) || !raidTestHasArg(args, "--raid-devices="+fmt.Sprint(len(array.Members))) || !raidTestHasArg(args, "--metadata=1.2") {
			t.Errorf("array %s missing level/count/metadata in %#v", array.Name, args)
		}
		if len(array.SpareMembers) != 0 && !raidTestHasArg(args, "--spare-devices="+fmt.Sprint(len(array.SpareMembers))) {
			t.Errorf("array %s missing spare count in %#v", array.Name, args)
		}
		if array.Level != 1 && !raidTestHasArg(args, "--chunk=512K") {
			t.Errorf("array %s missing deterministic default chunk in %#v", array.Name, args)
		}
		wantMembers := append(append([]string(nil), array.Members...), array.SpareMembers...)
		if got := args[len(args)-len(wantMembers):]; strings.Join(got, " ") != strings.Join(wantMembers, " ") {
			t.Errorf("array %s members = %q, want %q", array.Name, got, wantMembers)
		}
		if got := mkfsCalls[i].args[len(mkfsCalls[i].args)-1]; got != "/dev/md/"+array.Name {
			t.Errorf("filesystem target %d = %q, want array %q", i, got, array.Name)
		}
	}

}
func raidTestHasArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}
