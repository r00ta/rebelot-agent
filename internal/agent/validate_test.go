package agent

import (
	"fmt"
	"strings"
	"testing"
)

func validPartitionForValidation() *PartitionStep {
	return &PartitionStep{
		Target: "/mnt/target",
		Disks: []DiskLayout{{
			Path: "/dev/disk/by-id/nvme-test",
			Partitions: []Partition{
				{Number: 1, StartSector: 2048, EndSector: 4095, TypeGUID: "C12A7328-F81F-11D2-BA4B-00A0C93EC93B", UUID: "11111111-1111-1111-1111-111111111111"},
				{Number: 2, StartSector: 4096, EndSector: 8191, TypeGUID: "0FC63DAF-8483-4772-8E79-3D69D8477DE4", UUID: "22222222-2222-2222-2222-222222222222"},
			},
		}},
		Filesystems: []Filesystem{
			{Source: "/dev/disk/by-id/nvme-test-part1", Type: "vfat"},
			{Source: "/dev/disk/by-partuuid/22222222-2222-2222-2222-222222222222", Type: "ext4"},
		},
		Mounts: []Mount{
			{Source: "/dev/disk/by-partuuid/22222222-2222-2222-2222-222222222222", Target: "/", Type: "ext4"},
			{Source: "/dev/disk/by-id/nvme-test-part1", Target: "/boot/efi", Type: "vfat"},
		},
	}
}

func validRAIDPartitionForValidation(level, memberCount int) *PartitionStep {
	partition := validPartitionForValidation()
	partition.Disks[0].Partitions[1].TypeGUID = linuxRAIDTypeGUID
	for index := 2; index <= memberCount; index++ {
		uuid := fmt.Sprintf("%08d-2222-4222-8222-222222222222", index)
		partition.Disks = append(partition.Disks, DiskLayout{
			Path: fmt.Sprintf("/dev/disk/by-id/nvme-test-%d", index),
			Partitions: []Partition{{
				Number: 2, StartSector: 4096, EndSector: 8191,
				TypeGUID: linuxRAIDTypeGUID, UUID: uuid,
			}},
		})
	}
	members := []string{"/dev/disk/by-partuuid/22222222-2222-2222-2222-222222222222"}
	for index := 2; index <= memberCount; index++ {
		members = append(members, fmt.Sprintf("/dev/disk/by-partuuid/%08d-2222-4222-8222-222222222222", index))
	}
	partition.Arrays = []RAIDArray{{Name: "root", Level: level, Members: members}}
	partition.Filesystems = []Filesystem{
		{Source: "/dev/disk/by-id/nvme-test-part1", Type: "vfat"},
		{Source: "/dev/md/root", Type: "ext4"},
	}
	partition.Mounts = []Mount{
		{Source: "/dev/md/root", Target: "/", Type: "ext4"},
		{Source: "/dev/disk/by-id/nvme-test-part1", Target: "/boot/efi", Type: "vfat"},
	}
	return partition
}

func validRunForValidation() RunResponse {
	return RunResponse{
		APIVersion: RunAPIVersion,
		RunID:      "run-1",
		MachineID:  "machine-1",
		Completion: Completion{Action: CompletionIdle},
		Steps: []Step{{
			ID: "partition", Kind: StepKindPartition, Partition: validPartitionForValidation(),
		}},
	}
}

func TestValidateRunRequiresRegistrationForEveryFormattedESP(t *testing.T) {
	run := validRunForValidation()
	partition := run.Steps[0].Partition
	secondaryUUID := "33333333-3333-4333-8333-333333333333"
	secondarySource := "/dev/disk/by-partuuid/" + secondaryUUID
	partition.Disks = append(partition.Disks, DiskLayout{
		Path: "/dev/disk/by-id/nvme-secondary",
		Partitions: []Partition{{
			Number: 1, StartSector: 2048, EndSector: 4095,
			TypeGUID: efiSystemPartitionTypeGUID, UUID: secondaryUUID,
		}},
	})
	partition.Filesystems = append(partition.Filesystems, Filesystem{Source: secondarySource, Type: "vfat"})
	primarySource := "/dev/disk/by-id/nvme-test-part1"
	run.Steps = append(run.Steps, Step{
		ID: "boot", Kind: StepKindBoot,
		Boot: &BootStep{
			Target: "/mnt/target", PrimaryESP: primarySource,
			Entries: []ESPBootEntry{
				{Source: primarySource, Device: "/dev/disk/by-id/nvme-test", Number: 1, Label: "primary", Loader: "\\EFI\\ubuntu\\shimx64.efi"},
				{Source: secondarySource, Device: "/dev/disk/by-id/nvme-secondary", Number: 1, Label: "secondary", Loader: "\\EFI\\ubuntu\\shimx64.efi"},
			},
		},
	})
	if err := validateRun(run, "machine-1"); err != nil {
		t.Fatalf("complete two-ESP registration plan rejected: %v", err)
	}
	secondaryEntry := run.Steps[1].Boot.Entries[1]
	run.Steps[1].Boot.Entries = run.Steps[1].Boot.Entries[:1]
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "formatted ESP") {
		t.Fatalf("missing secondary ESP registration error = %v", err)
	}
	run.Steps[1].Boot.Entries = []ESPBootEntry{secondaryEntry}
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "include primary_esp") {
		t.Fatalf("missing primary ESP registration error = %v", err)
	}
}

func TestValidateRunAcceptsConcreteProvisioningPlan(t *testing.T) {
	if err := validateRun(validRunForValidation(), "machine-1"); err != nil {
		t.Fatalf("valid run rejected: %v", err)
	}
}

func TestValidateRAIDSupportsAllLevels(t *testing.T) {
	for _, test := range []struct {
		level   int
		members int
	}{{0, 2}, {1, 2}, {5, 3}, {6, 4}, {10, 4}} {
		t.Run(fmt.Sprintf("level-%d", test.level), func(t *testing.T) {
			if err := validatePartition(validRAIDPartitionForValidation(test.level, test.members)); err != nil {
				t.Fatalf("valid RAID level %d rejected: %v", test.level, err)
			}
		})
	}
}

func TestValidateRAIDRejectsUnsafeGraphs(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*PartitionStep)
		want   string
	}{
		{"unsupported level", func(p *PartitionStep) { p.Arrays[0].Level = 4 }, "unsupported mdraid level"},
		{"too few members", func(p *PartitionStep) { p.Arrays[0].Members = p.Arrays[0].Members[:1] }, "requires at least 2"},
		{"non-raid GPT type", func(p *PartitionStep) { p.Disks[0].Partitions[1].TypeGUID = "0fc63daf-8483-4772-8e79-3d69d8477de4" }, "lacks the Linux RAID GPT type"},
		{"unplanned member", func(p *PartitionStep) {
			p.Arrays[0].Members[1] = "/dev/disk/by-partuuid/99999999-9999-4999-8999-999999999999"
		}, "not a partition in this plan"},
		{"repeated member", func(p *PartitionStep) { p.Arrays[0].Members[1] = p.Arrays[0].Members[0] }, "repeats member partition UUID"},
		{"member shared by arrays", func(p *PartitionStep) {
			p.Arrays = append(p.Arrays, RAIDArray{Name: "other", Level: 1, Members: p.Arrays[0].Members})
		}, "shared by arrays"},
		{"format member directly", func(p *PartitionStep) {
			p.Filesystems = append(p.Filesystems, Filesystem{Source: p.Arrays[0].Members[0], Type: "ext4"})
		}, "cannot be formatted directly"},
		{"unsupported metadata", func(p *PartitionStep) { p.Arrays[0].Metadata = "0.90" }, "unsupported mdraid metadata"},
		{"invalid chunk size", func(p *PartitionStep) { p.Arrays[0].ChunkSizeKiB = 96 }, "invalid chunk_size_kib"},
		{"odd RAID10 members", func(p *PartitionStep) {
			p.Arrays[0].Level = 10
			p.Arrays[0].Members = []string{p.Arrays[0].Members[0], p.Arrays[0].Members[1], "/dev/disk/by-partuuid/00000003-2222-4222-8222-222222222222"}
		}, "even member count"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			partition := validRAIDPartitionForValidation(1, 2)
			test.mutate(partition)
			err := validatePartition(partition)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validatePartition() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestValidateRAIDSpareMembers(t *testing.T) {
	partition := validRAIDPartitionForValidation(1, 2)
	spareUUID := "33333333-3333-4333-8333-333333333333"
	partition.Disks = append(partition.Disks, DiskLayout{
		Path: "/dev/disk/by-id/nvme-spare",
		Partitions: []Partition{{
			Number: 2, StartSector: 4096, EndSector: 8191,
			TypeGUID: linuxRAIDTypeGUID, UUID: spareUUID,
		}},
	})
	partition.Arrays[0].SpareMembers = []string{"/dev/disk/by-partuuid/" + spareUUID}
	if err := validatePartition(partition); err != nil {
		t.Fatalf("valid RAID spare rejected: %v", err)
	}
	partition.Arrays[0].SpareMembers = []string{partition.Arrays[0].Members[0]}
	if err := validatePartition(partition); err == nil || !strings.Contains(err.Error(), "repeats member partition UUID") {
		t.Fatalf("duplicate spare error = %v", err)
	}
}

func TestValidateRunRejectsUnsafeStoragePlans(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*RunResponse)
		message string
	}{
		{name: "api version", mutate: func(r *RunResponse) { r.APIVersion = "other" }, message: "api_version"},
		{name: "kernel disk name", mutate: func(r *RunResponse) { r.Steps[0].Partition.Disks[0].Path = "/dev/sda" }, message: "by-id"},
		{name: "partition as disk", mutate: func(r *RunResponse) { r.Steps[0].Partition.Disks[0].Path += "-part1" }, message: "by-id"},
		{name: "overlap", mutate: func(r *RunResponse) { r.Steps[0].Partition.Disks[0].Partitions[1].StartSector = 4095 }, message: "overlap"},
		{name: "duplicate partition UUID", mutate: func(r *RunResponse) {
			r.Steps[0].Partition.Disks[0].Partitions[1].UUID = r.Steps[0].Partition.Disks[0].Partitions[0].UUID
		}, message: "duplicates partition UUID"},
		{name: "foreign filesystem", mutate: func(r *RunResponse) { r.Steps[0].Partition.Filesystems[0].Source = "/dev/disk/by-id/other-part1" }, message: "not a declared partition"},
		{name: "same partition formatted twice", mutate: func(r *RunResponse) {
			r.Steps[0].Partition.Filesystems[1].Source = r.Steps[0].Partition.Filesystems[0].Source
		}, message: "duplicate filesystem for device"},
		{name: "filesystem option NUL", mutate: func(r *RunResponse) { r.Steps[0].Partition.Filesystems[0].Options = []string{"bad\x00arg"} }, message: "options"},
		{name: "mount option NUL", mutate: func(r *RunResponse) { r.Steps[0].Partition.Mounts[0].Options = []string{"bad\x00arg"} }, message: "options"},
		{name: "direct child before root", mutate: func(r *RunResponse) {
			mounts := r.Steps[0].Partition.Mounts
			mounts[0].Target, mounts[1].Target = "/boot", "/"
		}, message: "precedes its parent"},
		{name: "timeout overflow", mutate: func(r *RunResponse) { r.Steps[0].TimeoutSeconds = int(^uint(0) >> 1) }, message: "invalid timeout"},
		{name: "mount before root", mutate: func(r *RunResponse) {
			mounts := r.Steps[0].Partition.Mounts
			mounts[0], mounts[1] = mounts[1], mounts[0]
		}, message: "precedes its parent"},
		{name: "multiple payloads", mutate: func(r *RunResponse) { r.Steps[0].Script = &ScriptStep{} }, message: "exactly one"},
		{name: "missing payload", mutate: func(r *RunResponse) { r.Steps[0].Partition = nil }, message: "exactly one"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			run := validRunForValidation()
			test.mutate(&run)
			err := validateRun(run, "machine-1")
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("error = %v, want substring %q", err, test.message)
			}
		})
	}
}

func TestValidateRunBindsFlashAndChrootToPartitionTarget(t *testing.T) {
	flash := Step{ID: "flash", Kind: StepKindFlash, Flash: &FlashStep{
		Sources: []string{"https://images.example/root.tar.zst"}, SHA256: strings.Repeat("00", 32), Target: "/mnt/other",
	}}
	chroot := Step{ID: "chroot", Kind: StepKindChroot, Chroot: &ChrootStep{
		Target: "/mnt/target", Command: []string{"/usr/bin/true"},
	}}
	run := validRunForValidation()
	run.Steps = append(run.Steps, flash, chroot)
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "partition-mounted root") {
		t.Fatalf("mismatched target error = %v", err)
	}
	run.Steps[1].Flash.Target = "/mnt/target"
	run.Steps[0], run.Steps[1] = run.Steps[1], run.Steps[0]
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "precedes its partition") {
		t.Fatalf("out-of-order flash error = %v", err)
	}
	run.Steps = []Step{flash}
	run.Steps[0].Flash.Target = "/mnt/already-mounted"
	if err := validateRun(run, "machine-1"); err != nil {
		t.Fatalf("standalone flash to explicitly mounted target rejected: %v", err)
	}
}

func TestValidatePartitionRejectsFormattedPhysicalVolumes(t *testing.T) {
	partition := validPartitionForValidation()
	partition.Disks[0].Partitions[1].TypeGUID = linuxLVMTypeGUID
	partition.Groups = []VolumeGroup{{
		Name:            "vg_sys",
		PhysicalVolumes: []string{"/dev/disk/by-id/nvme-test-part2"},
		LogicalVolumes:  []LogicalVolume{{Name: "root", SizeBytes: 4 << 20}},
	}}
	err := validatePartition(partition)
	if err == nil || !strings.Contains(err.Error(), "cannot be formatted directly") {
		t.Fatalf("partition PV formatted directly error = %v", err)
	}

	array := validRAIDPartitionForValidation(1, 2)
	array.Groups = []VolumeGroup{{
		Name:            "vg_sys",
		PhysicalVolumes: []string{"/dev/md/root"},
		LogicalVolumes:  []LogicalVolume{{Name: "root", SizeBytes: 4 << 20}},
	}}
	err = validatePartition(array)
	if err == nil || !strings.Contains(err.Error(), "cannot be formatted directly") {
		t.Fatalf("array PV formatted directly error = %v", err)
	}
}

func TestValidatePartitionRejectsLogicalVolumeAsPhysicalVolume(t *testing.T) {
	partition := validPartitionForValidation()
	partition.Disks[0].Partitions[1].TypeGUID = linuxLVMTypeGUID
	partition.Mounts = nil
	partition.Groups = []VolumeGroup{
		{
			Name:            "vg_sys",
			PhysicalVolumes: []string{"/dev/disk/by-id/nvme-test-part2"},
			LogicalVolumes:  []LogicalVolume{{Name: "inner", SizeBytes: 4 << 20}},
		},
		{
			Name:            "vg_nested",
			PhysicalVolumes: []string{"/dev/mapper/vg_sys-inner"},
			LogicalVolumes:  []LogicalVolume{{Name: "root", SizeBytes: 4 << 20}},
		},
	}
	err := validatePartition(partition)
	if err == nil || !strings.Contains(err.Error(), "not a partition or array") {
		t.Fatalf("logical volume as physical volume error = %v", err)
	}
}

func TestValidateRunRejectsDiskPartitionedByTwoSteps(t *testing.T) {
	run := validRunForValidation()
	first := run.Steps[0].Partition
	second := *first
	second.Mounts = nil
	run.Steps = append(run.Steps, Step{ID: "partition-again", Kind: StepKindPartition, Partition: &second})
	err := validateRun(run, "machine-1")
	if err == nil || !strings.Contains(err.Error(), "destructively partitioned by both steps") {
		t.Fatalf("disk reused by two steps error = %v", err)
	}
}

func TestValidateRunRejectsUnsafeFlashAndChroot(t *testing.T) {
	run := validRunForValidation()
	run.Steps = []Step{
		{ID: "flash", Kind: StepKindFlash, Flash: &FlashStep{Sources: []string{"https://images.example/root.tar.zst"}, SHA256: strings.Repeat("00", 32), Target: "/"}},
		{ID: "chroot", Kind: StepKindChroot, Chroot: &ChrootStep{Target: "/mnt/target", Command: []string{"grub-install"}}},
	}
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "flash target") {
		t.Fatalf("unsafe flash error = %v", err)
	}
	run.Steps[0].Flash.Target = "/mnt/target"
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "absolute executable") {
		t.Fatalf("unsafe chroot error = %v", err)
	}
	run.Steps[1].Chroot.Command = []string{"/usr/sbin/grub-install"}
	run.Steps[1].Chroot.Environment = []string{"BAD-NAME=value"}
	if err := validateRun(run, "machine-1"); err == nil || !strings.Contains(err.Error(), "environment") {
		t.Fatalf("unsafe environment error = %v", err)
	}
}
