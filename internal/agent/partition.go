package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type partitionLSBLKOutput struct {
	BlockDevices []partitionLSBLKDevice `json:"blockdevices"`
}

type partitionLSBLKDevice struct {
	Path              string                 `json:"path"`
	Type              string                 `json:"type"`
	SizeBytes         uint64                 `json:"size"`
	LogicalSectorSize uint64                 `json:"log-sec"`
	Mountpoints       []string               `json:"mountpoints"`
	Serial            string                 `json:"serial"`
	WWN               string                 `json:"wwn"`
	Children          []partitionLSBLKDevice `json:"children"`
}

func normalizeDiskWWN(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimPrefix(value, "wwn-")
	value = strings.TrimPrefix(value, "0x")
	return value
}

func validateExpectedDiskIdentity(expected *DiskIdentity) error {
	if expected == nil {
		return nil
	}
	serial := strings.TrimSpace(expected.Serial)
	wwn := strings.TrimSpace(expected.WWN)
	if strings.ContainsRune(expected.Serial, '\x00') || strings.ContainsRune(expected.WWN, '\x00') {
		return fmt.Errorf("disk identity contains NUL")
	}
	if (expected.Serial != "" && serial == "") || (expected.WWN != "" && wwn == "") {
		return fmt.Errorf("disk identity fields must not be whitespace-only")
	}
	if serial == "" && normalizeDiskWWN(wwn) == "" {
		return fmt.Errorf("disk identity must contain a serial or WWN")
	}
	return nil
}

func validateDiskIdentity(expected *DiskIdentity, observed partitionLSBLKDevice) error {
	if err := validateExpectedDiskIdentity(expected); err != nil {
		return err
	}
	if expected == nil {
		return nil
	}
	serial := strings.TrimSpace(expected.Serial)
	wwn := normalizeDiskWWN(expected.WWN)
	if serial != "" {
		actual := strings.TrimSpace(observed.Serial)
		if actual == "" {
			return fmt.Errorf("lsblk omitted SERIAL required by disk identity")
		}
		if actual != serial {
			return fmt.Errorf("disk serial mismatch: expected %q, lsblk reports %q", serial, actual)
		}
	}
	if wwn != "" {
		actual := normalizeDiskWWN(observed.WWN)
		if actual == "" {
			return fmt.Errorf("lsblk omitted WWN required by disk identity")
		}
		if actual != wwn {
			return fmt.Errorf("disk WWN mismatch: expected %q, lsblk reports %q", wwn, actual)
		}
	}
	return nil
}

const (
	gptEntryCount     uint64 = 128
	gptEntrySizeBytes uint64 = 128
)

// validateGPTPartitionBounds checks the usable LBAs in the fresh GPT table
// sgdisk creates by default. It must run during preflight, before wipefs or
// sgdisk writes, because sgdisk may reject an out-of-range plan only after
// the existing signatures have already been removed.
func validateGPTPartitionBounds(disk DiskLayout, device partitionLSBLKDevice) error {
	if device.SizeBytes == 0 || device.LogicalSectorSize == 0 {
		return fmt.Errorf("refuse to partition disk %s: lsblk omitted non-zero SIZE or LOG-SEC", disk.Path)
	}
	if device.SizeBytes%device.LogicalSectorSize != 0 {
		return fmt.Errorf("refuse to partition disk %s: size %d bytes is not a multiple of its %d-byte logical sector", disk.Path, device.SizeBytes, device.LogicalSectorSize)
	}

	totalSectors := device.SizeBytes / device.LogicalSectorSize
	entryArraySectors := gptEntryCount * gptEntrySizeBytes / device.LogicalSectorSize
	if gptEntryCount*gptEntrySizeBytes%device.LogicalSectorSize != 0 {
		entryArraySectors++
	}
	if totalSectors < 2*entryArraySectors+4 {
		return fmt.Errorf("refuse to partition disk %s: %d logical sectors are too small for a GPT", disk.Path, totalSectors)
	}
	firstUsable := entryArraySectors + 2               // protective MBR, primary header, entry array
	lastUsable := totalSectors - entryArraySectors - 2 // backup entry array and header

	for _, partition := range disk.Partitions {
		if partition.StartSector > partition.EndSector || partition.StartSector < firstUsable || partition.EndSector > lastUsable {
			return fmt.Errorf("refuse to partition disk %s: partition %d sector range [%d,%d] is outside GPT usable range [%d,%d]", disk.Path, partition.Number, partition.StartSector, partition.EndSector, firstUsable, lastUsable)
		}
	}
	return nil
}

// ensureStagingTargetEmpty refuses to use an existing host directory that
// already holds data. The mount target is controller-supplied, and a typo
// such as "/etc" must not result in system directories being mounted over.
func ensureStagingTargetEmpty(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect staging target %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse staging target %s: it is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("refuse staging target %s: it is not a directory", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("inspect staging target %s: %w", path, err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("refuse staging target %s: directory is not empty", path)
	}
	return nil
}

// preflightDisks inspects every planned disk without modifying it and returns
// their kernel names. Holders are tolerated only when allowHolders is set.
func (e *stepExecutor) preflightDisks(ctx context.Context, plan *PartitionStep, allowHolders bool, stderr io.Writer) ([]string, error) {
	names := make([]string, 0, len(plan.Disks))
	sectorSizes := make(map[string]uint64, len(plan.Disks))
	resolvedDisks := make(map[string]string, len(plan.Disks))
	for _, disk := range plan.Disks {
		var output bytes.Buffer
		if err := e.run(ctx, commandSpec{
			name:   "lsblk",
			args:   []string{"--json", "--bytes", "--tree", "--output", "PATH,TYPE,SIZE,LOG-SEC,MOUNTPOINTS,SERIAL,WWN", disk.Path},
			env:    baseEnvironment(),
			stdout: &output,
			stderr: stderr,
		}); err != nil {
			return nil, fmt.Errorf("check mounts on disk %s: %w", disk.Path, err)
		}
		var listing partitionLSBLKOutput
		if err := json.Unmarshal(output.Bytes(), &listing); err != nil {
			return nil, fmt.Errorf("parse lsblk output for disk %s: %w", disk.Path, err)
		}
		if len(listing.BlockDevices) == 0 {
			return nil, fmt.Errorf("refuse to partition disk %s: lsblk returned no device", disk.Path)
		}
		for _, device := range listing.BlockDevices {
			if device.Path == "" {
				return nil, fmt.Errorf("refuse to partition %s: lsblk omitted resolved device path", disk.Path)
			}
			if previous, ok := resolvedDisks[device.Path]; ok {
				return nil, fmt.Errorf("refuse to partition %s and %s: both resolve to physical disk %s", previous, disk.Path, device.Path)
			}
			resolvedDisks[device.Path] = disk.Path
			names = append(names, kernelName(device.Path))
			sectorSizes[disk.Path] = device.LogicalSectorSize
			if device.Type != "disk" {
				return nil, fmt.Errorf("refuse to partition %s: resolved type %q is not a whole disk", disk.Path, device.Type)
			}
			if err := validateDiskIdentity(disk.Identity, device); err != nil {
				return nil, fmt.Errorf("refuse to partition disk %s: %w", disk.Path, err)
			}
			if err := partitionCheckUnmounted(device, disk.Path, allowHolders); err != nil {
				return nil, fmt.Errorf("refuse to partition disk %s: %w", disk.Path, err)
			}
			if err := validateGPTPartitionBounds(disk, device); err != nil {
				return nil, err
			}
		}
	}
	if err := validateGroupCapacity(plan, sectorSizes); err != nil {
		return nil, err
	}
	return names, nil
}

// validateGroupCapacity refuses fixed-size LVs that cannot fit in their group,
// which lvcreate would report only after the disks are wiped. It is an upper
// bound: RAID metadata makes the real capacity slightly smaller.
func validateGroupCapacity(plan *PartitionStep, sectorSizes map[string]uint64) error {
	capacity := make(map[string]uint64)
	for _, disk := range plan.Disks {
		for _, partition := range disk.Partitions {
			size := (partition.EndSector - partition.StartSector + 1) * sectorSizes[disk.Path]
			capacity[disk.Path+"-part"+strconv.Itoa(partition.Number)] = size
			capacity["/dev/disk/by-partuuid/"+partition.UUID] = size
			capacity["/dev/disk/by-partuuid/"+strings.ToLower(partition.UUID)] = size
		}
	}
	for _, array := range plan.Arrays {
		var total uint64
		smallest := ^uint64(0)
		for _, member := range array.Members {
			total += capacity[member]
			smallest = min(smallest, capacity[member])
		}
		count := uint64(len(array.Members))
		switch array.Level {
		case 1:
			total = smallest
		case 5:
			total = smallest * (count - 1)
		case 6:
			total = smallest * (count - 2)
		case 10:
			total = smallest * (count / 2)
		}
		capacity["/dev/md/"+array.Name] = total
	}
	for _, group := range plan.Groups {
		var available, requested uint64
		for _, volume := range group.PhysicalVolumes {
			// Every PV starts with 1 MiB of metadata; only whole extents count.
			if size := capacity[volume]; size > 1<<20 {
				available += (size - 1<<20) / defaultLVMExtentSizeBytes * defaultLVMExtentSizeBytes
			}
		}
		for _, volume := range group.LogicalVolumes {
			if volume.SizeBytes > available-requested {
				return fmt.Errorf("refuse to partition: logical volumes in group %s need more than its %d available bytes", group.Name, available)
			}
			requested += volume.SizeBytes
		}
	}
	return nil
}

func (e *stepExecutor) executePartition(ctx context.Context, step Step, stdout, stderr io.Writer) error {
	plan := step.Partition
	if plan == nil {
		return fmt.Errorf("partition step has no partition payload")
	}
	if len(plan.Mounts) != 0 {
		if err := ensureStagingTargetEmpty(plan.Target); err != nil {
			return err
		}
	}

	run := func(name string, args ...string) error {
		return e.run(ctx, commandSpec{
			name:   name,
			args:   args,
			env:    baseEnvironment(),
			stdout: stdout,
			stderr: stderr,
		})
	}

	// Check everything that can be checked before touching existing storage,
	// then require the disks to be completely free before the first wipe.
	disks, err := e.preflightDisks(ctx, plan, true, stderr)
	if err != nil {
		return err
	}
	if err := e.teardownStorage(ctx, disks, stdout, stderr); err != nil {
		return fmt.Errorf("tear down existing storage: %w", err)
	}
	if disks, err = e.preflightDisks(ctx, plan, false, stderr); err != nil {
		return err
	}
	if err := e.erasePartitions(ctx, disks, stdout, stderr); err != nil {
		return err
	}

	for _, disk := range plan.Disks {
		if err := run("wipefs", "-a", disk.Path); err != nil {
			return fmt.Errorf("wipe filesystem signatures on disk %s: %w", disk.Path, err)
		}
		if err := run("sgdisk", "--zap-all", disk.Path); err != nil {
			return fmt.Errorf("zap partition table on disk %s: %w", disk.Path, err)
		}
		// One invocation writes the table once, so udev never sees a partial one.
		args := []string{"--clear"}
		for _, partition := range disk.Partitions {
			number := strconv.Itoa(partition.Number)
			args = append(args,
				"--new="+number+":"+strconv.FormatUint(partition.StartSector, 10)+":"+strconv.FormatUint(partition.EndSector, 10),
				"--typecode="+number+":"+partition.TypeGUID,
				"--partition-guid="+number+":"+partition.UUID,
			)
			if partition.Name != "" {
				args = append(args, "--change-name="+number+":"+partition.Name)
			}
		}
		if err := run("sgdisk", append(args, disk.Path)...); err != nil {
			return fmt.Errorf("create partitions on disk %s: %w", disk.Path, err)
		}
	}

	if err := run("udevadm", "settle"); err != nil {
		return fmt.Errorf("settle devices after partition creation: %w", err)
	}

	for _, array := range plan.Arrays {
		clearMember := func(member string) error {
			if err := run("wipefs", "-a", member); err != nil {
				return fmt.Errorf("clear signatures on RAID member %s: %w", member, err)
			}
			return nil
		}
		for _, member := range array.Members {
			if err := clearMember(member); err != nil {
				return err
			}
		}
		for _, member := range array.SpareMembers {
			if err := clearMember(member); err != nil {
				return err
			}
		}
		metadata := array.Metadata
		if metadata == "" {
			metadata = "1.2"
		}
		args := []string{
			"--create", "/dev/md/" + array.Name,
			"--run", "--metadata=" + metadata,
			"--level=" + strconv.Itoa(array.Level),
			"--raid-devices=" + strconv.Itoa(len(array.Members)),
			"--name=" + array.Name,
		}
		if len(array.SpareMembers) != 0 {
			args = append(args, "--spare-devices="+strconv.Itoa(len(array.SpareMembers)))
		}
		if array.Level != 1 {
			chunk := array.ChunkSizeKiB
			if chunk == 0 {
				chunk = 512
			}
			args = append(args, "--chunk="+strconv.Itoa(chunk)+"K")
		}
		args = append(args, array.Members...)
		args = append(args, array.SpareMembers...)
		if err := run("mdadm", args...); err != nil {
			return fmt.Errorf("create RAID level %d array %s: %w", array.Level, array.Name, err)
		}
	}
	if len(plan.Arrays) != 0 {
		if err := run("udevadm", "settle"); err != nil {
			return fmt.Errorf("settle md devices: %w", err)
		}
		for _, array := range plan.Arrays {
			if err := e.eraseDevice(ctx, "/dev/md/"+array.Name, stdout, stderr); err != nil {
				return fmt.Errorf("erase old signatures on array %s: %w", array.Name, err)
			}
		}
	}

	for _, group := range plan.Groups {
		for _, pvPath := range group.PhysicalVolumes {
			if err := run("pvcreate", "-ff", "-y", pvPath); err != nil {
				return fmt.Errorf("create LVM physical volume %s: %w", pvPath, err)
			}
		}
		args := append([]string{"-y", group.Name}, group.PhysicalVolumes...)
		if err := run("vgcreate", args...); err != nil {
			return fmt.Errorf("create volume group %s: %w", group.Name, err)
		}
		for _, volume := range group.LogicalVolumes {
			args := []string{"-y", "-n", volume.Name}
			if volume.SizeBytes != 0 {
				args = append(args, "-L", strconv.FormatUint(volume.SizeBytes, 10)+"B")
			} else {
				args = append(args, "-l", strconv.Itoa(volume.SizePercent)+"%FREE")
			}
			args = append(args, group.Name)
			if err := run("lvcreate", args...); err != nil {
				return fmt.Errorf("create logical volume %s/%s: %w", group.Name, volume.Name, err)
			}
		}
	}
	if len(plan.Groups) != 0 {
		if err := run("udevadm", "settle"); err != nil {
			return fmt.Errorf("settle LVM devices: %w", err)
		}
	}

	for _, filesystem := range plan.Filesystems {
		var name, labelOption string
		switch filesystem.Type {
		case "ext4":
			name, labelOption = "mkfs.ext4", "-L"
		case "xfs":
			name, labelOption = "mkfs.xfs", "-L"
		case "vfat":
			name, labelOption = "mkfs.vfat", "-n"
		case "swap":
			name, labelOption = "mkswap", "-L"
		default:
			return fmt.Errorf("format %s: unsupported filesystem type %q", filesystem.Source, filesystem.Type)
		}
		args := make([]string, 0, len(filesystem.Options)+4)
		// mkfs.xfs refuses a device holding an old signature. Wiping the whole
		// disk does not clear signatures inside a recreated partition.
		if filesystem.Type == "xfs" && !slices.Contains(filesystem.Options, "-f") {
			args = append(args, "-f")
		}
		args = append(args, filesystem.Options...)
		if filesystem.Label != "" {
			args = append(args, labelOption, filesystem.Label)
		}
		args = append(args, filesystem.Source)
		if err := run(name, args...); err != nil {
			return fmt.Errorf("format %s as %s: %w", filesystem.Source, filesystem.Type, err)
		}
	}

	if err := run("udevadm", "settle"); err != nil {
		return fmt.Errorf("settle devices after formatting: %w", err)
	}

	if len(plan.Mounts) == 0 {
		return nil
	}
	if err := os.MkdirAll(plan.Target, 0o755); err != nil {
		return fmt.Errorf("create mount target %s: %w", plan.Target, err)
	}
	// Mount the staging root as a private self-bind before its children. On a
	// host whose root mount is shared, a normal mount is propagated into the
	// private mount namespaces systemd gives its services; unmounting here then
	// leaves stale copies there, and the block device stays busy for any later
	// wipefs or repartition. Private propagation keeps the whole staging tree
	// inside this namespace.
	if err := run("mount", "--bind", plan.Target, plan.Target); err != nil {
		return fmt.Errorf("bind staging target %s: %w", plan.Target, err)
	}
	e.mounts.track(plan.Target)
	if err := run("mount", "--make-rprivate", plan.Target); err != nil {
		return fmt.Errorf("make staging target %s private: %w", plan.Target, err)
	}
	for _, mount := range plan.Mounts {
		target := filepath.Join(plan.Target, mount.Target)
		if err := os.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("create mount point %s: %w", target, err)
		}
		args := []string{"-t", mount.Type}
		if len(mount.Options) != 0 {
			args = append(args, "-o", strings.Join(mount.Options, ","))
		}
		args = append(args, mount.Source, target)
		if err := run("mount", args...); err != nil {
			return fmt.Errorf("mount %s on %s: %w", mount.Source, target, err)
		}
		e.mounts.track(target)
	}
	return nil
}

func partitionCheckUnmounted(device partitionLSBLKDevice, fallbackPath string, allowHolders bool) error {
	path := device.Path
	if path == "" {
		path = fallbackPath
	}
	for _, mountpoint := range device.Mountpoints {
		if mountpoint != "" {
			return fmt.Errorf("device %s has mountpoint %q", path, mountpoint)
		}
	}
	_, statErr := os.Stat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("inspect block device %s: %w", path, statErr)
	}
	if statErr == nil && !allowHolders {
		holdersPath := filepath.Join("/sys/class/block", filepath.Base(path), "holders")
		holders, err := os.ReadDir(holdersPath)
		if err != nil {
			return fmt.Errorf("inspect active holders for %s: %w", path, err)
		}
		if len(holders) != 0 {
			return fmt.Errorf("device %s has active holder %q", path, holders[0].Name())
		}
	}
	for _, child := range device.Children {
		if err := partitionCheckUnmounted(child, fallbackPath, allowHolders); err != nil {
			return err
		}
	}
	return nil
}
