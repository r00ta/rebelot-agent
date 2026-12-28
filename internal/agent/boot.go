package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type firmwareEntry struct {
	bootnum string
	label   string
	path    string
}

// parseFirmwareEntries reads `efibootmgr -v` output. Each entry is
// "BootXXXX[*] label<TAB>device-path", where label is a validated step-style
// token and the device path ends in the loader path.
func parseFirmwareEntries(data []byte) []firmwareEntry {
	var entries []firmwareEntry
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Boot") || len(line) < 9 {
			continue
		}
		bootnum := line[4:8]
		if _, err := strconv.ParseUint(bootnum, 16, 16); err != nil {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line[8:], "*"))
		label, path, ok := strings.Cut(rest, "\t")
		if !ok {
			fields := strings.Fields(rest)
			if len(fields) < 2 {
				continue
			}
			label, path = fields[0], fields[1]
		}
		entries = append(entries, firmwareEntry{
			bootnum: bootnum, label: strings.TrimSpace(label), path: strings.TrimSpace(path),
		})
	}
	return entries
}

// firmwareEntryPartition extracts the GPT partition UUID from a device path
// such as HD(1,GPT,<uuid>,0x800,0x100000)/..., or returns "".
func firmwareEntryPartition(path string) string {
	_, rest, ok := strings.Cut(strings.ToLower(path), "gpt,")
	if !ok {
		return ""
	}
	uuid, _, ok := strings.Cut(rest, ",")
	if !ok {
		return ""
	}
	return uuid
}

// firmwareEntryMatches reports whether an existing entry is superseded by the
// planned one: same label and loader, on the same partition or on one that no
// longer exists because an earlier deployment used different partition UUIDs.
func (e *stepExecutor) firmwareEntryMatches(existing firmwareEntry, entry ESPBootEntry, partitionUUID string) bool {
	// efibootmgr prints the loader as /File(\EFI\...) or, in newer releases,
	// as /\EFI\...
	path, loader := strings.ToLower(existing.path), strings.ToLower(entry.Loader)
	if existing.label != entry.Label ||
		(!strings.HasSuffix(path, "/file("+loader+")") && !strings.HasSuffix(path, "/"+loader)) {
		return false
	}
	existingUUID := firmwareEntryPartition(existing.path)
	return existingUUID != "" && (existingUUID == partitionUUID || e.partitionGone(existingUUID))
}

// partitionGone is conservative: any doubt means the partition may exist.
func (e *stepExecutor) partitionGone(uuid string) bool {
	if info, err := os.Stat(e.partUUIDPath); err != nil || !info.IsDir() {
		return false
	}
	_, err := os.Lstat(filepath.Join(e.partUUIDPath, uuid))
	return errors.Is(err, os.ErrNotExist)
}

func partitionUUIDForSource(source string) string {
	const prefix = "/dev/disk/by-partuuid/"
	if strings.HasPrefix(source, prefix) {
		return strings.ToLower(strings.TrimPrefix(source, prefix))
	}
	return ""
}

const bootCleanupTimeout = 30 * time.Second

// executeBoot installs every secondary ESP from the primary's EFI tree and
// creates its firmware entry. It does not run bootloader installation itself;
// the controller places this step after grub-install/GRUB generation.
func (e *stepExecutor) executeBoot(ctx context.Context, step Step, stdout, stderr io.Writer) (err error) {
	if step.Boot == nil {
		return errors.New("boot step has no configuration")
	}
	boot := step.Boot
	if err := e.requireMountpoint(boot.Target); err != nil {
		return fmt.Errorf("refuse boot target: %w", err)
	}
	primaryTarget := filepath.Join(boot.Target, ".rebelot-boot-primary")
	mounts := &mountTracker{}
	mountpoints := []string{primaryTarget}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bootCleanupTimeout)
		defer cancel()
		if cleanupErr := mounts.cleanup(cleanupCtx, e.commands, stderr); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
			return
		}
		// Only empty directories are removed; the ESPs are unmounted by now.
		for _, mountpoint := range mountpoints {
			_ = os.Remove(mountpoint)
		}
	}()

	run := func(name string, args ...string) error {
		return e.run(ctx, commandSpec{name: name, args: args, env: baseEnvironment(), stdout: stdout, stderr: stderr})
	}
	if err := os.MkdirAll(primaryTarget, 0o755); err != nil {
		return fmt.Errorf("create primary ESP mountpoint: %w", err)
	}
	data, err := os.ReadFile(e.mountInfoPath)
	if err != nil {
		return fmt.Errorf("read mount information for primary ESP: %w", err)
	}
	existing := ""
	ok := false
	if e.mountSource != nil {
		var lookupErr error
		existing, ok, lookupErr = e.mountSource(ctx, boot.PrimaryESP, primaryTarget)
		if lookupErr != nil {
			return lookupErr
		}
	} else {
		existing, ok = mountinfoSourceForSource(data, boot.PrimaryESP)
	}
	if ok {
		if err := run("mount", "--bind", existing, primaryTarget); err != nil {
			return fmt.Errorf("bind existing primary ESP mount %s: %w", existing, err)
		}
		if err := run("mount", "-o", "remount,ro,bind", primaryTarget); err != nil {
			return fmt.Errorf("remount primary ESP read-only: %w", err)
		}
	} else if err := run("mount", "-t", "vfat", "-o", "ro", boot.PrimaryESP, primaryTarget); err != nil {
		return fmt.Errorf("mount primary ESP %s read-only: %w", boot.PrimaryESP, err)
	}
	mounts.track(primaryTarget, true)
	if _, err := os.Stat(filepath.Join(primaryTarget, "EFI")); err != nil {
		return fmt.Errorf("primary ESP %s has no EFI tree: %w", boot.PrimaryESP, err)
	}

	existingEntries := []firmwareEntry{}
	deleted := make(map[string]bool)
	if len(boot.Entries) != 0 {
		var nvram bytes.Buffer
		if err := e.run(ctx, commandSpec{name: "efibootmgr", args: []string{"-v"}, stdout: &nvram, stderr: stderr}); err != nil {
			return fmt.Errorf("read firmware boot entries: %w", err)
		}
		existingEntries = parseFirmwareEntries(nvram.Bytes())
	}

	partitionUUIDs := make([]string, len(boot.Entries))
	for index, entry := range boot.Entries {
		partitionUUID := partitionUUIDForSource(entry.Source)
		if partitionUUID == "" {
			var output bytes.Buffer
			if err := e.run(ctx, commandSpec{
				name: "blkid", args: []string{"-s", "PARTUUID", "-o", "value", entry.Source},
				stdout: &output, stderr: stderr,
			}); err != nil {
				return fmt.Errorf("read partition UUID for %s: %w", entry.Source, err)
			}
			partitionUUID = strings.ToLower(strings.TrimSpace(output.String()))
			if partitionUUID == "" {
				return fmt.Errorf("partition %s has no PARTUUID", entry.Source)
			}
		}
		partitionUUIDs[index] = partitionUUID
		if entry.Source != boot.PrimaryESP {
			sourceTarget := filepath.Join(boot.Target, ".rebelot-boot-esp-"+strconv.Itoa(index))
			mountpoints = append(mountpoints, sourceTarget)
			if err := os.MkdirAll(sourceTarget, 0o755); err != nil {
				return fmt.Errorf("create ESP mountpoint %s: %w", sourceTarget, err)
			}
			if err := run("mount", "-t", "vfat", entry.Source, sourceTarget); err != nil {
				return fmt.Errorf("mount redundant ESP %s: %w", entry.Source, err)
			}
			mounts.track(sourceTarget, true)
			if err := run("rsync", "-r", "--delete", filepath.Join(primaryTarget, "EFI")+"/", filepath.Join(sourceTarget, "EFI")+"/"); err != nil {
				return fmt.Errorf("copy EFI tree to ESP %s: %w", entry.Source, err)
			}
		}
	}

	// efibootmgr --create puts each new entry first in BootOrder. Register in
	// reverse so the firmware tries the ESPs in the order the plan lists them.
	for index, entry := range slices.Backward(boot.Entries) {
		for _, existing := range existingEntries {
			if deleted[existing.bootnum] || !e.firmwareEntryMatches(existing, entry, partitionUUIDs[index]) {
				continue
			}
			if err := run("efibootmgr", "--bootnum", existing.bootnum, "--delete-bootnum"); err != nil {
				return fmt.Errorf("delete stale UEFI entry %s on %s: %w", existing.bootnum, entry.Device, err)
			}
			deleted[existing.bootnum] = true
		}
		if err := run("efibootmgr", "--create", "--disk", entry.Device, "--part", strconv.Itoa(entry.Number), "--label", entry.Label, "--loader", entry.Loader); err != nil {
			return fmt.Errorf("register UEFI entry %q on %s: %w", entry.Label, entry.Device, err)
		}
	}

	syscall.Sync()
	return nil
}
