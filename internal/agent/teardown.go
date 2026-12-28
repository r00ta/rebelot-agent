package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	eraseAttempts   = 10
	eraseRetryDelay = 100 * time.Millisecond
)

// storageStack describes everything the kernel has assembled on a set of disks.
type storageStack struct {
	// names holds kernel names, every holder before the devices it is built on.
	names []string
	owned map[string]bool
}

type physicalVolume struct {
	Name      string `json:"pv_name"`
	Group     string `json:"vg_name"`
	GroupUUID string `json:"vg_uuid"`
}

// kernelName converts a /dev path reported by lsblk to its sysfs name.
func kernelName(devicePath string) string {
	return strings.ReplaceAll(strings.TrimPrefix(devicePath, "/dev/"), "/", "!")
}

// deviceNode converts a sysfs name to a usable device path.
func (e *stepExecutor) deviceNode(name string) string {
	if data, err := os.ReadFile(filepath.Join(e.sysBlockPath, name, "dm", "name")); err == nil {
		return "/dev/mapper/" + strings.TrimSpace(string(data))
	}
	return "/dev/" + strings.ReplaceAll(name, "!", "/")
}

// sysfsNames lists a sysfs directory; an absent directory is empty.
func sysfsNames(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

func (e *stepExecutor) partitionsOf(name string) ([]string, error) {
	children, err := sysfsNames(filepath.Join(e.sysBlockPath, name))
	if err != nil {
		return nil, err
	}
	var partitions []string
	for _, child := range children {
		if _, err := os.Stat(filepath.Join(e.sysBlockPath, name, child, "partition")); err == nil {
			partitions = append(partitions, child)
		}
	}
	return partitions, nil
}

// discoverStack walks sysfs rather than lsblk output, because lsblk omits
// inactive md arrays even though they hold their members.
func (e *stepExecutor) discoverStack(disks []string) (storageStack, error) {
	stack := storageStack{owned: make(map[string]bool)}
	var visit func(string) error
	visit = func(name string) error {
		if stack.owned[name] {
			return nil
		}
		stack.owned[name] = true
		partitions, err := e.partitionsOf(name)
		if err != nil {
			return fmt.Errorf("inspect partitions of %s: %w", name, err)
		}
		holders, err := sysfsNames(filepath.Join(e.sysBlockPath, name, "holders"))
		if err != nil {
			return fmt.Errorf("inspect holders of %s: %w", name, err)
		}
		for _, child := range append(partitions, holders...) {
			if err := visit(child); err != nil {
				return err
			}
		}
		stack.names = append(stack.names, name)
		return nil
	}
	for _, disk := range disks {
		if err := visit(disk); err != nil {
			return storageStack{}, err
		}
	}
	return stack, nil
}

// teardownStorage deactivates md arrays and LVM groups left on the planned
// disks by an earlier installation. It refuses storage that also uses a disk
// outside the plan, and holders other than md and LVM. Callers must already
// have checked disk identity and that nothing on the disks is mounted, and must
// repeat the strict holder check afterwards.
func (e *stepExecutor) teardownStorage(ctx context.Context, disks []string, stdout, stderr io.Writer) error {
	run := func(name string, args ...string) error {
		return e.run(ctx, commandSpec{name: name, args: args, env: baseEnvironment(), stdout: stdout, stderr: stderr})
	}
	stack, err := e.discoverStack(disks)
	if err != nil {
		return err
	}

	var arrays []string
	for _, name := range stack.names {
		slaves, err := sysfsNames(filepath.Join(e.sysBlockPath, name, "slaves"))
		if err != nil {
			return fmt.Errorf("inspect members of %s: %w", name, err)
		}
		for _, slave := range slaves {
			if !stack.owned[slave] {
				return fmt.Errorf("refuse to tear down %s: it also uses %s, which is not on a planned disk", e.deviceNode(name), e.deviceNode(slave))
			}
		}
		if _, err := os.Stat(filepath.Join(e.sysBlockPath, name, "md")); err == nil {
			arrays = append(arrays, name)
			continue
		}
		uuid, err := os.ReadFile(filepath.Join(e.sysBlockPath, name, "dm", "uuid"))
		if err == nil && !strings.HasPrefix(string(uuid), "LVM-") {
			return fmt.Errorf("refuse to tear down %s: unsupported device-mapper holder %q", e.deviceNode(name), strings.TrimSpace(string(uuid)))
		}
	}

	// An array missing a disk is assembled but not started. Start it so that
	// LVM inside becomes visible now; otherwise it resurfaces, and is activated
	// by udev, when an array is recreated at the same offset. An array missing
	// too many disks cannot start, which eraseDevice handles after creation.
	for _, array := range arrays {
		state, err := os.ReadFile(filepath.Join(e.sysBlockPath, array, "md", "array_state"))
		if err == nil && strings.TrimSpace(string(state)) == "inactive" {
			_ = run("mdadm", "--run", e.deviceNode(array))
		}
	}
	if len(arrays) != 0 {
		if err := run("udevadm", "settle"); err != nil {
			return fmt.Errorf("settle existing arrays: %w", err)
		}
	}

	volumes, err := e.physicalVolumes(ctx, stderr)
	if err != nil {
		return err
	}
	isOwned := func(volume physicalVolume) bool {
		resolved, err := filepath.EvalSymlinks(volume.Name)
		if err != nil {
			resolved = volume.Name
		}
		return stack.owned[kernelName(resolved)]
	}
	groups := make(map[string]bool)
	for _, volume := range volumes {
		if volume.GroupUUID != "" && isOwned(volume) {
			groups[volume.GroupUUID] = true
		}
	}
	for _, volume := range volumes {
		// A missing volume is reported as "[unknown]": that disk is gone.
		if groups[volume.GroupUUID] && strings.HasPrefix(volume.Name, "/dev/") && !isOwned(volume) {
			return fmt.Errorf("refuse to tear down volume group %s: it also uses %s, which is not on a planned disk", volume.Group, volume.Name)
		}
	}
	for _, volume := range volumes {
		if !isOwned(volume) {
			continue
		}
		if err := e.eraseDevice(ctx, volume.Name, stdout, stderr); err != nil {
			return fmt.Errorf("erase existing physical volume %s: %w", volume.Name, err)
		}
	}
	for _, array := range arrays {
		if err := run("mdadm", "--stop", e.deviceNode(array)); err != nil {
			return fmt.Errorf("stop existing array %s: %w", e.deviceNode(array), err)
		}
	}
	if len(arrays) != 0 || len(groups) != 0 {
		if err := run("udevadm", "settle"); err != nil {
			return fmt.Errorf("settle devices after teardown: %w", err)
		}
	}
	return nil
}

// physicalVolumes lists all LVM PVs. A host without LVM tools has none to
// manage; any active LVM holder is then refused by the strict preflight.
func (e *stepExecutor) physicalVolumes(ctx context.Context, stderr io.Writer, devices ...string) ([]physicalVolume, error) {
	var output bytes.Buffer
	err := e.run(ctx, commandSpec{
		name:   "pvs",
		args:   append([]string{"--reportformat", "json", "-o", "pv_name,vg_name,vg_uuid"}, devices...),
		env:    baseEnvironment(),
		stdout: &output,
		stderr: stderr,
	})
	if errors.Is(err, exec.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list physical volumes: %w", err)
	}
	var listing struct {
		Report []struct {
			Volumes []physicalVolume `json:"pv"`
		} `json:"report"`
	}
	if err := json.Unmarshal(output.Bytes(), &listing); err != nil {
		return nil, fmt.Errorf("parse physical volumes: %w", err)
	}
	var volumes []physicalVolume
	for _, report := range listing.Report {
		volumes = append(volumes, report.Volumes...)
	}
	return volumes, nil
}

// eraseDevice removes every signature from a device whose content is known to
// be disposable. udev may activate LVM found on it at any moment, so the group
// is deactivated and the erase retried while the device is busy.
func (e *stepExecutor) eraseDevice(ctx context.Context, device string, stdout, stderr io.Writer) error {
	run := func(name string, args ...string) error {
		return e.run(ctx, commandSpec{name: name, args: args, env: baseEnvironment(), stdout: stdout, stderr: stderr})
	}
	var err error
	for attempt := range eraseAttempts {
		if attempt != 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(eraseRetryDelay):
			}
		}
		volumes, listErr := e.physicalVolumes(ctx, io.Discard, device)
		if listErr == nil {
			for _, volume := range volumes {
				if volume.GroupUUID != "" {
					_ = run("vgchange", "-an", "--select", "vg_uuid="+volume.GroupUUID)
				}
			}
		}
		if err = run("wipefs", "-a", device); err == nil {
			return nil
		}
	}
	return err
}

// erasePartitions clears signatures inside the partitions that exist before a
// disk is wiped. Wiping only the disk would leave them to reappear, for example
// as a stale array, when a new partition starts at the same offset.
func (e *stepExecutor) erasePartitions(ctx context.Context, disks []string, stdout, stderr io.Writer) error {
	for _, disk := range disks {
		partitions, err := e.partitionsOf(disk)
		if err != nil {
			return fmt.Errorf("inspect partitions of %s: %w", disk, err)
		}
		for _, partition := range partitions {
			node := e.deviceNode(partition)
			if err := e.run(ctx, commandSpec{
				name: "wipefs", args: []string{"-a", node}, env: baseEnvironment(), stdout: stdout, stderr: stderr,
			}); err != nil {
				return fmt.Errorf("erase old signatures on %s: %w", node, err)
			}
		}
	}
	return nil
}
