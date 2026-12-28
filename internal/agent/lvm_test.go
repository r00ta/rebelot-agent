package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestExecutePartitionCreatesLVMOnRAID(t *testing.T) {
	plan, runner, arrays := allRAIDTestPlan()
	plan.Groups = []VolumeGroup{{
		Name:            "vg_sys",
		PhysicalVolumes: []string{"/dev/md/mirror"},
		LogicalVolumes: []LogicalVolume{
			{Name: "root", SizeBytes: 64 << 20},
			{Name: "var", SizePercent: 50},
			{Name: "home", SizePercent: 100},
		},
	}}
	plan.Filesystems = append(plan.Filesystems, Filesystem{Source: "/dev/mapper/vg_sys-root", Type: "ext4"})
	executor := &stepExecutor{commands: runner, mounts: &mountTracker{}}
	if err := executor.executePartition(context.Background(), Step{Partition: &plan}, io.Discard, io.Discard); err != nil {
		t.Fatalf("executePartition() error = %v", err)
	}
	var pvcreate, vgcreate, lvcreate, mkfs []partitionRecordedCommand
	for _, call := range runner.calls {
		switch call.name {
		case "pvcreate":
			pvcreate = append(pvcreate, call)
		case "vgcreate":
			vgcreate = append(vgcreate, call)
		case "lvcreate":
			lvcreate = append(lvcreate, call)
		case "mkfs.ext4":
			mkfs = append(mkfs, call)
		}
	}
	mdArrayIndex, pvcreateIndex, vgcreateIndex, lvcreateIndex, mkfsIndex := -1, -1, -1, -1, -1
	for index, call := range runner.calls {
		switch {
		case call.name == "mdadm" && len(call.args) > 1 && call.args[1] == "/dev/md/mirror":
			mdArrayIndex = index
		case call.name == "pvcreate":
			pvcreateIndex = index
		case call.name == "vgcreate":
			vgcreateIndex = index
		case call.name == "lvcreate" && len(call.args) > 2 && call.args[2] == "root":
			lvcreateIndex = index
		case call.name == "mkfs.ext4" && len(call.args) > 0 && call.args[len(call.args)-1] == "/dev/mapper/vg_sys-root":
			mkfsIndex = index
		}
	}
	if !(mdArrayIndex < pvcreateIndex && pvcreateIndex < vgcreateIndex && vgcreateIndex < lvcreateIndex && lvcreateIndex < mkfsIndex) {
		t.Fatalf("mdadm/LVM/filesystem ordering = %d, %d, %d, %d, %d", mdArrayIndex, pvcreateIndex, vgcreateIndex, lvcreateIndex, mkfsIndex)
	}
	if len(pvcreate) != 1 || fmt.Sprint(pvcreate[0].args) != "[-ff -y /dev/md/mirror]" {
		t.Fatalf("pvcreate = %#v", pvcreate)
	}
	if len(vgcreate) != 1 || fmt.Sprint(vgcreate[0].args) != "[-y vg_sys /dev/md/mirror]" {
		t.Fatalf("vgcreate = %#v", vgcreate)
	}
	wantLV := [][]string{
		{"-y", "-n", "root", "-L", "67108864B", "vg_sys"},
		{"-y", "-n", "var", "-l", "50%FREE", "vg_sys"},
		{"-y", "-n", "home", "-l", "100%FREE", "vg_sys"},
	}
	if len(lvcreate) != len(wantLV) {
		t.Fatalf("lvcreate count = %d, want %d", len(lvcreate), len(wantLV))
	}
	for i, call := range lvcreate {
		if got := strings.Join(call.args, " "); got != strings.Join(wantLV[i], " ") {
			t.Errorf("lvcreate[%d] = %q, want %q", i, got, wantLV[i])
		}
	}
	if got := mkfs[len(mkfs)-1].args[len(mkfs[len(mkfs)-1].args)-1]; got != "/dev/mapper/vg_sys-root" {
		t.Fatalf("LV filesystem target = %q", got)
	}
	if len(arrays) != 5 {
		t.Fatal("RAID fixture changed unexpectedly")
	}
}

func TestValidateLVMComposition(t *testing.T) {
	partition := validRAIDPartitionForValidation(1, 2)
	partition.Disks[0].Partitions[1].TypeGUID = linuxLVMTypeGUID
	partition.Arrays[0].Members = nil
	if err := validatePartition(partition); err == nil {
		t.Fatal("RAID array with no members accepted")
	}
	partition.Arrays = nil
	partition.Groups = []VolumeGroup{{
		Name: "vg_sys", PhysicalVolumes: []string{"/dev/md/root"},
		LogicalVolumes: []LogicalVolume{{Name: "root", SizePercent: 100}},
	}}
	if err := validatePartition(partition); err == nil {
		t.Fatal("group over nonexistent md array accepted")
	}
	partition.Arrays = []RAIDArray{{Name: "root", Level: 1, Members: []string{
		"/dev/disk/by-partuuid/22222222-2222-2222-2222-222222222222",
		"/dev/disk/by-partuuid/00000002-2222-4222-8222-222222222222",
	}}}
	if err := validatePartition(partition); err == nil {
		t.Fatal("md member partition lacking Linux RAID GUID accepted")
	}
	partition.Disks[0].Partitions[1].TypeGUID = linuxRAIDTypeGUID
	partition.Filesystems = []Filesystem{
		{Source: "/dev/disk/by-id/nvme-test-part1", Type: "vfat"},
		{Source: "/dev/mapper/vg_sys-root", Type: "ext4"},
	}
	partition.Mounts = []Mount{
		{Source: "/dev/mapper/vg_sys-root", Target: "/", Type: "ext4"},
		{Source: "/dev/disk/by-id/nvme-test-part1", Target: "/boot/efi", Type: "vfat"},
	}
	if err := validatePartition(partition); err != nil {
		t.Fatalf("valid md-backed LVM layout rejected: %v", err)
	}
}

func TestValidateLVMPercentagesApplyToRemainingSpace(t *testing.T) {
	partition := validPartitionForValidation()
	partition.Disks[0].Partitions[1].TypeGUID = linuxLVMTypeGUID
	partition.Groups = []VolumeGroup{{
		Name: "vg_sys", PhysicalVolumes: []string{partition.Disks[0].Path + "-part2"},
		LogicalVolumes: []LogicalVolume{
			{Name: "root", SizeBytes: 1 << 30},
			{Name: "var", SizePercent: 50},
			{Name: "home", SizePercent: 100},
		},
	}}
	partition.Filesystems[1].Source = "/dev/mapper/vg_sys-root"
	partition.Mounts[0].Source = "/dev/mapper/vg_sys-root"
	if err := validatePartition(partition); err != nil {
		t.Fatalf("documented 50%% then 100%% layout rejected: %v", err)
	}
}

func TestValidateLVMRejectsInvalidVolumes(t *testing.T) {
	base := func() *PartitionStep {
		partition := validPartitionForValidation()
		partition.Disks[0].Partitions[1].TypeGUID = linuxLVMTypeGUID
		partition.Groups = []VolumeGroup{{
			Name: "vg_sys", PhysicalVolumes: []string{partition.Disks[0].Path + "-part2"},
			LogicalVolumes: []LogicalVolume{{Name: "root", SizePercent: 100}},
		}}
		partition.Filesystems[1].Source = "/dev/mapper/vg_sys-root"
		partition.Mounts[0].Source = "/dev/mapper/vg_sys-root"
		return partition
	}
	for _, test := range []struct {
		name   string
		mutate func(*PartitionStep)
		want   string
	}{
		{"bad VG name", func(p *PartitionStep) { p.Groups[0].Name = "bad-name" }, "invalid volume group"},
		{"two sizes", func(p *PartitionStep) { p.Groups[0].LogicalVolumes[0].SizeBytes = 4096 }, "exactly one size"},
		{"no size", func(p *PartitionStep) { p.Groups[0].LogicalVolumes[0].SizePercent = 0 }, "exactly one size"},
		{"misaligned size", func(p *PartitionStep) {
			p.Groups[0].LogicalVolumes[0].SizePercent = 0
			p.Groups[0].LogicalVolumes[0].SizeBytes = 1
		}, "multiple of the 4 MiB VG extent"},
		{"percentage overflow", func(p *PartitionStep) {
			p.Groups[0].LogicalVolumes = append(p.Groups[0].LogicalVolumes, LogicalVolume{Name: "var", SizePercent: 1})
		}, "exceeds remaining"},
		{"fixed size after 100 percent", func(p *PartitionStep) {
			p.Groups[0].LogicalVolumes = append(p.Groups[0].LogicalVolumes, LogicalVolume{Name: "var", SizeBytes: 4 << 20})
		}, "exceeds remaining"},
		{"percentage above 100", func(p *PartitionStep) { p.Groups[0].LogicalVolumes[0].SizePercent = 101 }, "between 1 and 100"},
		{"negative percentage", func(p *PartitionStep) { p.Groups[0].LogicalVolumes[0].SizePercent = -1 }, "between 1 and 100"},
		{"invalid LV name", func(p *PartitionStep) { p.Groups[0].LogicalVolumes[0].Name = "bad-name" }, "invalid LV name"},
		{"shared PV", func(p *PartitionStep) { p.Groups = append(p.Groups, p.Groups[0]); p.Groups[1].Name = "vg_other" }, "shared by groups"},
	} {
		t.Run(test.name, func(t *testing.T) {
			partition := base()
			test.mutate(partition)
			err := validatePartition(partition)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}
