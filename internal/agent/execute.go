package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	stepIDPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	uuidPattern         = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	envPattern          = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	partitionLinkSuffix = regexp.MustCompile(`-part[0-9]+$`)
	raidNamePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,30}$`)
	lvmNamePattern      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
	linuxLVMTypeGUID    = "e6d6d379-f507-44c2-a23c-238f2a3df928"
)

func validateRun(response RunResponse, machineID string) error {
	if response.APIVersion != RunAPIVersion {
		return fmt.Errorf("controller returned unsupported api_version %q", response.APIVersion)
	}
	if response.RunID == "" || len(response.RunID) > 128 {
		return errors.New("controller returned an empty or oversized run_id")
	}
	if response.MachineID == "" || response.MachineID != machineID {
		return fmt.Errorf("controller returned run for machine %q, want %q", response.MachineID, machineID)
	}
	if response.Completion.Action != CompletionIdle && response.Completion.Action != CompletionReboot {
		return fmt.Errorf("controller returned unsupported completion action %q", response.Completion.Action)
	}
	seen := make(map[string]struct{}, len(response.Steps))
	for _, step := range response.Steps {
		if !stepIDPattern.MatchString(step.ID) {
			return fmt.Errorf("controller returned invalid step ID %q", step.ID)
		}
		if _, ok := seen[step.ID]; ok {
			return fmt.Errorf("controller returned duplicate step ID %q", step.ID)
		}
		seen[step.ID] = struct{}{}
		if step.TimeoutSeconds < 0 || int64(step.TimeoutSeconds) > int64((time.Duration(1<<63-1))/time.Second) {
			return fmt.Errorf("step %q has an invalid timeout", step.ID)
		}
		if err := validateStepPayload(step); err != nil {
			return fmt.Errorf("step %q: %w", step.ID, err)
		}
	}
	if err := validateStorageSequence(response.Steps); err != nil {
		return fmt.Errorf("controller returned invalid storage sequence: %w", err)
	}
	return nil
}

func validateStorageSequence(steps []Step) error {
	hasPartition := false
	mountedTarget := ""
	mountedIndex := -1
	filesystemSources := make(map[string]string)
	espBySource := make(map[string]string)
	espMountTargets := make(map[string]string)
	partitionedDisks := make(map[string]string)
	for index, step := range steps {
		if step.Kind != StepKindPartition {
			continue
		}
		hasPartition = true
		for _, disk := range step.Partition.Disks {
			if previous, ok := partitionedDisks[disk.Path]; ok {
				return fmt.Errorf("disk %q is destructively partitioned by both steps %q and %q", disk.Path, previous, step.ID)
			}
			partitionedDisks[disk.Path] = step.ID
		}
		for _, fs := range step.Partition.Filesystems {
			filesystemSources[fs.Source] = fs.Type
		}
		for _, mount := range step.Partition.Mounts {
			espMountTargets[mount.Source] = mount.Target
		}
		for _, disk := range step.Partition.Disks {
			for _, part := range disk.Partitions {
				if strings.EqualFold(part.TypeGUID, efiSystemPartitionTypeGUID) {
					uuid := strings.ToLower(part.UUID)
					espBySource["/dev/disk/by-partuuid/"+uuid] = disk.Path + ":" + strconv.Itoa(part.Number)
					espBySource[disk.Path+"-part"+strconv.Itoa(part.Number)] = disk.Path + ":" + strconv.Itoa(part.Number)
				}
			}
		}
		if len(step.Partition.Mounts) == 0 {
			continue
		}
		if mountedTarget != "" {
			return errors.New("multiple partition steps mount installation roots")
		}
		mountedTarget = step.Partition.Target
		mountedIndex = index
	}
	if !hasPartition {
		return nil
	}
	for index, step := range steps {
		target := ""
		switch step.Kind {
		case StepKindFlash:
			target = step.Flash.Target
		case StepKindChroot:
			target = step.Chroot.Target
		case StepKindBoot:
			target = step.Boot.Target
		default:
			continue
		}
		if mountedTarget == "" {
			return fmt.Errorf("step %q requires a partition step with a mounted installation root", step.ID)
		}
		if target != mountedTarget {
			return fmt.Errorf("step %q targets %q, want partition-mounted root %q", step.ID, target, mountedTarget)
		}
		if index < mountedIndex {
			return fmt.Errorf("step %q precedes its partition step", step.ID)
		}
		if step.Kind == StepKindBoot {
			if filesystemSources[step.Boot.PrimaryESP] != "vfat" || espBySource[step.Boot.PrimaryESP] == "" {
				return fmt.Errorf("boot primary ESP %q was not declared as a formatted ESP", step.Boot.PrimaryESP)
			}
			if espMountTargets[step.Boot.PrimaryESP] != "/boot/efi" {
				return fmt.Errorf("boot primary ESP %q must be mounted at /boot/efi", step.Boot.PrimaryESP)
			}
			registeredESPs := make(map[string]string, len(step.Boot.Entries))
			for _, entry := range step.Boot.Entries {
				if filesystemSources[entry.Source] != "vfat" {
					return fmt.Errorf("boot ESP %q was not formatted as vfat by its partition step", entry.Source)
				}
				identity := espBySource[entry.Source]
				if identity == "" || identity != entry.Device+":"+strconv.Itoa(entry.Number) {
					return fmt.Errorf("ESP %q firmware identity does not match its GPT disk/number", entry.Source)
				}
				if previous, exists := registeredESPs[identity]; exists {
					return fmt.Errorf("boot ESPs %q and %q identify the same GPT partition", previous, entry.Source)
				}
				registeredESPs[identity] = entry.Source
			}
			primaryIdentity := espBySource[step.Boot.PrimaryESP]
			if _, ok := registeredESPs[primaryIdentity]; !ok {
				return fmt.Errorf("boot entries must include primary ESP %q", step.Boot.PrimaryESP)
			}
			for source, filesystemType := range filesystemSources {
				identity := espBySource[source]
				if filesystemType == "vfat" && identity != "" {
					if _, ok := registeredESPs[identity]; !ok {
						return fmt.Errorf("formatted ESP %q has no boot entry", source)
					}
				}
			}
		}
	}
	return nil
}

func validateStepPayload(step Step) error {
	payloads := 0
	for _, present := range []bool{step.Script != nil, step.Partition != nil, step.Flash != nil, step.Chroot != nil, step.Boot != nil} {
		if present {
			payloads++
		}
	}
	if payloads != 1 {
		return errors.New("exactly one step payload is required")
	}
	switch step.Kind {
	case StepKindScript:
		if step.Script == nil {
			return errors.New("kind script requires script payload")
		}
		return validateScript(step.Script)
	case StepKindPartition:
		if step.Partition == nil {
			return errors.New("kind partition requires partition payload")
		}
		return validatePartition(step.Partition)
	case StepKindFlash:
		if step.Flash == nil {
			return errors.New("kind flash requires flash payload")
		}
		return validateFlash(step.Flash)
	case StepKindChroot:
		if step.Chroot == nil {
			return errors.New("kind chroot requires chroot payload")
		}
		return validateChroot(step.Chroot)
	case StepKindBoot:
		if step.Boot == nil {
			return errors.New("kind boot requires boot payload")
		}
		return validateBoot(step.Boot)
	default:
		return fmt.Errorf("unsupported kind %q", step.Kind)
	}
}

func validateScript(script *ScriptStep) error {
	if script.Content == "" {
		return errors.New("script has empty content")
	}
	digest, err := hex.DecodeString(script.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("script has an invalid sha256")
	}
	actual := sha256.Sum256([]byte(script.Content))
	if string(digest) != string(actual[:]) {
		return errors.New("script content does not match sha256")
	}
	return nil
}

const linuxRAIDTypeGUID = "a19d880f-05fc-4d3b-a006-743f0f84911e"

const efiSystemPartitionTypeGUID = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"

const defaultLVMExtentSizeBytes uint64 = 4 << 20

// maxLabelBytes holds on-disk limits. mkfs either fails, after the disk has
// been wiped, or silently truncates a longer label.
var maxLabelBytes = map[string]int{"ext4": 16, "xfs": 12, "vfat": 11, "swap": 16}

type partitionSource struct {
	uuid     string
	disk     string
	typeGUID string
}

func validatePartition(partition *PartitionStep) error {
	if len(partition.Disks) == 0 {
		return errors.New("partition step requires at least one disk")
	}
	disks := make(map[string]struct{}, len(partition.Disks))
	partitionUUIDs := make(map[string]struct{})
	sources := make(map[string]partitionSource)
	for _, disk := range partition.Disks {
		if !stableDiskPath(disk.Path) {
			return fmt.Errorf("disk %q must be a canonical /dev/disk/by-id path", disk.Path)
		}
		if _, ok := disks[disk.Path]; ok {
			return fmt.Errorf("duplicate disk %q", disk.Path)
		}
		disks[disk.Path] = struct{}{}
		if err := validateExpectedDiskIdentity(disk.Identity); err != nil {
			return fmt.Errorf("disk %q: %w", disk.Path, err)
		}
		if len(disk.Partitions) == 0 {
			return fmt.Errorf("disk %q has no partitions", disk.Path)
		}
		numbers := make(map[int]struct{}, len(disk.Partitions))
		created := make([]Partition, 0, len(disk.Partitions))
		for _, part := range disk.Partitions {
			if part.Number < 1 || part.Number > 128 {
				return fmt.Errorf("disk %q has invalid partition number %d", disk.Path, part.Number)
			}
			if _, ok := numbers[part.Number]; ok {
				return fmt.Errorf("disk %q has duplicate partition number %d", disk.Path, part.Number)
			}
			numbers[part.Number] = struct{}{}
			if part.StartSector == 0 || part.EndSector < part.StartSector {
				return fmt.Errorf("disk %q partition %d has invalid sector bounds", disk.Path, part.Number)
			}
			if !uuidPattern.MatchString(part.TypeGUID) || !uuidPattern.MatchString(part.UUID) {
				return fmt.Errorf("disk %q partition %d requires canonical type and partition UUIDs", disk.Path, part.Number)
			}
			canonicalUUID := strings.ToLower(part.UUID)
			if _, ok := partitionUUIDs[canonicalUUID]; ok {
				return fmt.Errorf("disk %q partition %d duplicates partition UUID %s", disk.Path, part.Number, part.UUID)
			}
			partitionUUIDs[canonicalUUID] = struct{}{}
			for _, previous := range created {
				if part.StartSector <= previous.EndSector && previous.StartSector <= part.EndSector {
					return fmt.Errorf("disk %q partitions %d and %d overlap", disk.Path, previous.Number, part.Number)
				}
			}
			created = append(created, part)
			source := partitionSource{uuid: canonicalUUID, disk: disk.Path, typeGUID: strings.ToLower(part.TypeGUID)}
			sources[disk.Path+"-part"+strconv.Itoa(part.Number)] = source
			sources["/dev/disk/by-partuuid/"+canonicalUUID] = source
			if !utf8.ValidString(part.Name) || strings.ContainsRune(part.Name, '\x00') || len(utf16.Encode([]rune(part.Name))) > 36 {
				return fmt.Errorf("disk %q partition %d has an invalid GPT name", disk.Path, part.Number)
			}
		}
	}
	arraySources := make(map[string]string, len(partition.Arrays))
	arrayNames := make(map[string]struct{}, len(partition.Arrays))
	raidMembers := make(map[string]string)
	for _, array := range partition.Arrays {
		if !raidNamePattern.MatchString(array.Name) {
			return fmt.Errorf("invalid mdraid array name %q", array.Name)
		}
		if _, ok := arrayNames[array.Name]; ok {
			return fmt.Errorf("duplicate mdraid array name %q", array.Name)
		}
		arrayNames[array.Name] = struct{}{}
		minimum := 0
		switch array.Level {
		case 0, 1:
			minimum = 2
		case 5:
			minimum = 3
		case 6, 10:
			minimum = 4
		default:
			return fmt.Errorf("unsupported mdraid level %d", array.Level)
		}
		memberCountSuffix := ""
		if array.Level == 10 {
			memberCountSuffix = " and an even member count"
		}
		if len(array.Members) < minimum || (array.Level == 10 && len(array.Members)%2 != 0) {
			return fmt.Errorf("RAID level %d requires at least %d members%s", array.Level, minimum, memberCountSuffix)
		}
		if array.Metadata != "" && array.Metadata != "1.0" && array.Metadata != "1.1" && array.Metadata != "1.2" {
			return fmt.Errorf("unsupported mdraid metadata version %q", array.Metadata)
		}
		if array.ChunkSizeKiB != 0 {
			if array.Level == 1 || array.ChunkSizeKiB < 4 || array.ChunkSizeKiB > 1024 || array.ChunkSizeKiB&(array.ChunkSizeKiB-1) != 0 {
				return fmt.Errorf("invalid chunk_size_kib %d for RAID level %d", array.ChunkSizeKiB, array.Level)
			}
		}
		memberUUIDs := make(map[string]struct{}, len(array.Members)+len(array.SpareMembers))
		memberDisks := make(map[string]struct{}, len(array.Members)+len(array.SpareMembers))
		checkMember := func(memberPath string) error {
			if !devicePath(memberPath) {
				return fmt.Errorf("invalid member source %q for array %s", memberPath, array.Name)
			}
			member, ok := sources[memberPath]
			if !ok {
				return fmt.Errorf("member %q for array %s is not a partition in this plan", memberPath, array.Name)
			}
			if member.typeGUID != linuxRAIDTypeGUID {
				return fmt.Errorf("member %q for array %s lacks the Linux RAID GPT type", memberPath, array.Name)
			}
			if _, ok := memberUUIDs[member.uuid]; ok {
				return fmt.Errorf("array %s repeats member partition UUID %s", array.Name, member.uuid)
			}
			memberUUIDs[member.uuid] = struct{}{}
			if _, ok := memberDisks[member.disk]; ok {
				return fmt.Errorf("array %s has multiple members from disk %s", array.Name, member.disk)
			}
			memberDisks[member.disk] = struct{}{}
			if previous, ok := raidMembers[member.uuid]; ok {
				return fmt.Errorf("partition UUID %s is shared by arrays %s and %s", member.uuid, previous, array.Name)
			}
			raidMembers[member.uuid] = array.Name
			return nil
		}
		for _, memberPath := range array.Members {
			if err := checkMember(memberPath); err != nil {
				return err
			}
		}
		for _, memberPath := range array.SpareMembers {
			if err := checkMember(memberPath); err != nil {
				return err
			}
		}
		arraySources["/dev/md/"+array.Name] = "md:" + array.Name
	}
	logicalSources := make(map[string]string, len(sources)+len(arraySources))
	for path, source := range sources {
		logicalSources[path] = source.uuid
	}
	for path, identity := range arraySources {
		logicalSources[path] = identity
	}
	groupNames := make(map[string]struct{}, len(partition.Groups))
	physicalVolumeUses := make(map[string]string)
	for _, group := range partition.Groups {
		if !lvmNamePattern.MatchString(group.Name) {
			return fmt.Errorf("invalid volume group name %q", group.Name)
		}
		if _, ok := groupNames[group.Name]; ok {
			return fmt.Errorf("duplicate volume group name %q", group.Name)
		}
		groupNames[group.Name] = struct{}{}
		if len(group.PhysicalVolumes) == 0 {
			return fmt.Errorf("volume group %s has no physical volumes", group.Name)
		}
		if len(group.LogicalVolumes) == 0 {
			return fmt.Errorf("volume group %s has no logical volumes", group.Name)
		}
		for _, pvPath := range group.PhysicalVolumes {
			if !devicePath(pvPath) {
				return fmt.Errorf("invalid PV %q for group %s", pvPath, group.Name)
			}
			canonicalID, ok := logicalSources[pvPath]
			if !ok {
				return fmt.Errorf("PV %q for group %s is not a partition or array", pvPath, group.Name)
			}
			partition, isPartition := sources[pvPath]
			if _, isArray := arraySources[pvPath]; !isPartition && !isArray {
				return fmt.Errorf("PV %q for group %s is not a partition or array", pvPath, group.Name)
			}
			if isPartition && partition.typeGUID != linuxLVMTypeGUID {
				return fmt.Errorf("partition %q lacks the Linux LVM GPT type", pvPath)
			}
			if previous, ok := physicalVolumeUses[canonicalID]; ok {
				return fmt.Errorf("PV %s is shared by groups %s and %s", canonicalID, previous, group.Name)
			}
			physicalVolumeUses[canonicalID] = group.Name
		}
		lvNames := make(map[string]struct{}, len(group.LogicalVolumes))
		freeSpaceExhausted := false
		for _, volume := range group.LogicalVolumes {
			if !lvmNamePattern.MatchString(volume.Name) {
				return fmt.Errorf("invalid LV name %q for group %s", volume.Name, group.Name)
			}
			if _, ok := lvNames[volume.Name]; ok {
				return fmt.Errorf("duplicate LV name %q for group %s", volume.Name, group.Name)
			}
			lvNames[volume.Name] = struct{}{}
			if (volume.SizeBytes == 0) == (volume.SizePercent == 0) {
				return fmt.Errorf("LV %s/%s must specify exactly one size", group.Name, volume.Name)
			}
			if volume.SizeBytes != 0 && volume.SizeBytes%defaultLVMExtentSizeBytes != 0 {
				return fmt.Errorf("LV %s/%s size_bytes must be a multiple of the 4 MiB VG extent", group.Name, volume.Name)
			}
			if volume.SizePercent < 0 || volume.SizePercent > 100 {
				return fmt.Errorf("LV %s/%s size_percent must be between 1 and 100", group.Name, volume.Name)
			}
			// Percentages apply to the space still free when each LV is created
			// (lvcreate %FREE), so they do not accumulate; 100 leaves nothing.
			if freeSpaceExhausted {
				return fmt.Errorf("LV %s/%s exceeds remaining group space: a previous LV takes 100%% of it", group.Name, volume.Name)
			}
			freeSpaceExhausted = volume.SizePercent == 100
			logicalSources["/dev/mapper/"+group.Name+"-"+volume.Name] = "lvm:" + group.Name + "/" + volume.Name
		}
	}
	filesystems := make(map[string]string, len(partition.Filesystems))
	formattedUUIDs := make(map[string]struct{}, len(partition.Filesystems))
	for _, fs := range partition.Filesystems {
		if !devicePath(fs.Source) {
			return fmt.Errorf("invalid filesystem source %q", fs.Source)
		}
		canonicalID, ok := logicalSources[fs.Source]
		if !ok {
			return fmt.Errorf("filesystem source %q is not a declared partition or mdraid array", fs.Source)
		}
		if array, isMember := raidMembers[canonicalID]; isMember {
			return fmt.Errorf("partition %q is a member of array %s and cannot be formatted directly", fs.Source, array)
		}
		if group, isPV := physicalVolumeUses[canonicalID]; isPV {
			return fmt.Errorf("device %q is a physical volume in group %s and cannot be formatted directly", fs.Source, group)
		}
		if _, ok := formattedUUIDs[canonicalID]; ok {
			return fmt.Errorf("duplicate filesystem for device %s", canonicalID)
		}
		formattedUUIDs[canonicalID] = struct{}{}
		filesystems[fs.Source] = fs.Type
		switch fs.Type {
		case "ext4", "xfs", "vfat", "swap":
		default:
			return fmt.Errorf("unsupported filesystem type %q", fs.Type)
		}
		if strings.ContainsRune(fs.Label, '\x00') {
			return errors.New("filesystem label contains NUL")
		}
		if limit := maxLabelBytes[fs.Type]; len(fs.Label) > limit {
			return fmt.Errorf("label %q for %s exceeds the %d-byte limit of %s", fs.Label, fs.Source, limit, fs.Type)
		}
		if optionsContainNUL(fs.Options) {
			return fmt.Errorf("filesystem options for %s contain NUL", fs.Source)
		}
	}
	if len(partition.Mounts) > 0 {
		if err := validateTarget(partition.Target); err != nil {
			return fmt.Errorf("partition target: %w", err)
		}
	}
	mounts := make(map[string]struct{}, len(partition.Mounts))
	previousTargets := make([]string, 0, len(partition.Mounts))
	for _, mount := range partition.Mounts {
		filesystemType, ok := filesystems[mount.Source]
		if !ok || filesystemType == "swap" {
			return fmt.Errorf("mount source %q is not a formatted non-swap partition in this plan", mount.Source)
		}
		if mount.Target == "" || !filepath.IsAbs(mount.Target) || filepath.Clean(mount.Target) != mount.Target || strings.ContainsRune(mount.Target, '\x00') {
			return fmt.Errorf("invalid installed-system mount target %q", mount.Target)
		}
		for _, previous := range previousTargets {
			if mountIsAncestor(mount.Target, previous) {
				return fmt.Errorf("mount target %q precedes its parent mount", mount.Target)
			}
		}
		previousTargets = append(previousTargets, mount.Target)
		if _, ok := mounts[mount.Target]; ok {
			return fmt.Errorf("duplicate mount target %q", mount.Target)
		}
		mounts[mount.Target] = struct{}{}
		if mount.Type != filesystemType {
			return fmt.Errorf("mount type %q for %s does not match its %s filesystem", mount.Type, mount.Target, filesystemType)
		}
		if optionsContainNUL(mount.Options) {
			return fmt.Errorf("mount options for %s contain NUL", mount.Target)
		}
	}
	if len(partition.Mounts) > 0 && partition.Mounts[0].Target != "/" {
		return errors.New("the first mount must be the installed root /")
	}
	return nil
}

func validateFlash(flash *FlashStep) error {
	if err := validateTarget(flash.Target); err != nil {
		return fmt.Errorf("flash target: %w", err)
	}
	if len(flash.Sources) == 0 {
		return errors.New("flash requires at least one source")
	}
	for _, source := range flash.Sources {
		u, err := url.Parse(source)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
			return fmt.Errorf("invalid image source %q", source)
		}
	}
	digest, err := hex.DecodeString(flash.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("flash has an invalid sha256")
	}
	return nil
}

func validateChroot(chroot *ChrootStep) error {
	if err := validateTarget(chroot.Target); err != nil {
		return fmt.Errorf("chroot target: %w", err)
	}
	if len(chroot.Command) == 0 || !filepath.IsAbs(chroot.Command[0]) || filepath.Clean(chroot.Command[0]) != chroot.Command[0] {
		return errors.New("chroot command requires an absolute executable path")
	}
	for _, arg := range chroot.Command {
		if strings.ContainsRune(arg, '\x00') {
			return errors.New("chroot command contains NUL")
		}
	}
	for _, variable := range chroot.Environment {
		if !envPattern.MatchString(variable) || strings.ContainsRune(variable, '\x00') {
			return fmt.Errorf("invalid chroot environment entry %q", variable)
		}
	}
	return nil
}

func validateBoot(boot *BootStep) error {
	if err := validateTarget(boot.Target); err != nil {
		return fmt.Errorf("boot target: %w", err)
	}
	if !filepath.IsAbs(boot.PrimaryESP) || filepath.Clean(boot.PrimaryESP) != boot.PrimaryESP || boot.PrimaryESP == "/" {
		return errors.New("primary_esp must be an absolute mount point other than /")
	}
	if !devicePath(boot.PrimaryESP) {
		return errors.New("primary_esp must be a stable block-device source")
	}
	if len(boot.Entries) == 0 {
		return errors.New("boot requires at least one ESP entry")
	}
	seen := make(map[string]struct{}, len(boot.Entries))
	primaryRegistered := false
	for _, entry := range boot.Entries {
		if !devicePath(entry.Source) {
			return errors.New("ESP source must be a stable block-device path")
		}
		if _, ok := seen[entry.Source]; ok {
			return fmt.Errorf("duplicate ESP mount point %q", entry.Source)
		}
		seen[entry.Source] = struct{}{}
		if entry.Source == boot.PrimaryESP {
			primaryRegistered = true
		}
		if !stableDiskPath(entry.Device) {
			return fmt.Errorf("ESP device %q must be a whole-disk by-id path", entry.Device)
		}
		if entry.Number < 1 || entry.Number > 128 {
			return fmt.Errorf("ESP device %q has invalid partition number %d", entry.Device, entry.Number)
		}
		if !stepIDPattern.MatchString(entry.Label) {
			return fmt.Errorf("invalid UEFI entry label %q", entry.Label)
		}
		if !strings.HasPrefix(entry.Loader, "\\") || strings.HasPrefix(entry.Loader, "\\\\") || strings.ContainsRune(entry.Loader, '\x00') || strings.Contains(entry.Loader, "..") || strings.HasSuffix(entry.Loader, "\\") {
			return fmt.Errorf("invalid UEFI loader path %q", entry.Loader)
		}
	}
	if !primaryRegistered {
		return errors.New("boot entries must include primary_esp")
	}
	return nil
}

func optionsContainNUL(options []string) bool {
	for _, option := range options {
		if strings.ContainsRune(option, '\x00') {
			return true
		}
	}
	return false
}

func mountIsAncestor(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil || relative == "." || relative == ".." || filepath.IsAbs(relative) {
		return false
	}
	return !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func stableDiskPath(path string) bool {
	return devicePath(path) && strings.HasPrefix(path, "/dev/disk/by-id/") && len(path) > len("/dev/disk/by-id/") && !partitionLinkSuffix.MatchString(path)
}

func devicePath(path string) bool {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, '\x00') {
		return false
	}
	for _, prefix := range []string{"/dev/disk/by-id/", "/dev/disk/by-partuuid/", "/dev/mapper/", "/dev/md/"} {
		if strings.HasPrefix(path, prefix) && len(path) > len(prefix) {
			return true
		}
	}
	return false
}

func validateTarget(path string) error {
	if path == "" || path == "/" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, '\x00') {
		return errors.New("must be a clean absolute path other than /")
	}
	return nil
}

type tailBuffer struct {
	data      []byte
	limit     int
	truncated bool
}

func newTailBuffer(limit int) *tailBuffer {
	return &tailBuffer{data: make([]byte, 0, min(limit, 4096)), limit: limit}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	originalLength := len(p)
	if b.limit <= 0 {
		b.truncated = b.truncated || originalLength > 0
		return originalLength, nil
	}
	if len(p) >= b.limit {
		b.data = append(b.data[:0], p[len(p)-b.limit:]...)
		b.truncated = true
		return originalLength, nil
	}
	if excess := len(b.data) + len(p) - b.limit; excess > 0 {
		copy(b.data, b.data[excess:])
		b.data = b.data[:len(b.data)-excess]
		b.truncated = true
	}
	b.data = append(b.data, p...)
	return originalLength, nil
}

func (b *tailBuffer) String() string { return string(b.data) }

func (e *stepExecutor) execute(ctx context.Context, response RunResponse, index int, step Step, machineID string, bootID string) (result StepResult) {
	result = StepResult{
		RunID: response.RunID, MachineID: machineID, BootID: bootID,
		StepID: step.ID, Kind: step.Kind, State: StepFailed, ExitCode: -1,
		StartedAt: time.Now().UTC(),
	}
	stdout := newTailBuffer(e.outputLimit)
	stderr := newTailBuffer(e.outputLimit)
	defer func() {
		result.Stdout = stdout.String()
		result.Stderr = stderr.String()
		result.StdoutTruncated = stdout.truncated
		result.StderrTruncated = stderr.truncated
		result.FinishedAt = time.Now().UTC()
	}()

	timeout := e.defaultTimeout
	if step.TimeoutSeconds > 0 {
		timeout = time.Duration(step.TimeoutSeconds) * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var err error
	switch step.Kind {
	case StepKindScript:
		err = e.executeScript(runCtx, response, index, step, machineID, bootID, stdout, stderr)
	case StepKindPartition:
		err = e.executePartition(runCtx, step, stdout, stderr)
	case StepKindFlash:
		err = e.executeFlash(runCtx, step, stdout, stderr)
	case StepKindChroot:
		err = e.executeChroot(runCtx, step, stdout, stderr)
	case StepKindBoot:
		err = e.executeBoot(runCtx, step, stdout, stderr)
	default:
		err = errors.New("unvalidated step kind")
	}
	if err != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		result.State = StepTimeout
		result.Error = fmt.Sprintf("step exceeded %s: %v", timeout, err)
		return result
	}
	if err != nil {
		result.Error = err.Error()
		result.ExitCode = exitStatus(err)
		return result
	}
	result.State = StepPassed
	result.ExitCode = 0
	return result
}

func (e *stepExecutor) executeScript(ctx context.Context, response RunResponse, index int, step Step, machineID string, bootID string, stdout, stderr *tailBuffer) error {
	dir := filepath.Join(e.workDir, "steps", strconv.Itoa(index))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create script directory: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(path, []byte(step.Script.Content), 0o700); err != nil {
		return fmt.Errorf("write script: %w", err)
	}
	env := append(baseEnvironment(),
		"REBELOT_MACHINE_ID="+machineID,
		"REBELOT_BOOT_ID="+bootID,
		"REBELOT_RUN_ID="+response.RunID,
		"REBELOT_STEP_ID="+step.ID,
	)
	return e.run(ctx, commandSpec{
		name: "/bin/sh", args: []string{path}, dir: dir, env: env,
		stdout: stdout, stderr: stderr, allowBackground: true,
	})
}
