package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// requireMountpoint refuses both ordinary host directories and bind mounts of
// host subdirectories. The target must be the root of a mounted filesystem
// distinct from the ephemeral host root.
func (e *stepExecutor) requireMountpoint(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve staging mountpoint %s: %w", path, err)
	}
	if resolved == "/" {
		return fmt.Errorf("staging target %s resolves to the host root", path)
	}
	data, err := os.ReadFile(e.mountInfoPath)
	if err != nil {
		return fmt.Errorf("read mount information: %w", err)
	}
	if !mountinfoHasFilesystemRoot(data, resolved) {
		return fmt.Errorf("staging target %s is not a distinct whole-filesystem staging root", path)
	}
	return nil
}

func linuxDeviceMajor(dev uint64) uint64 {
	return ((dev >> 8) & 0xfff) | ((dev >> 32) & 0xffffff)
}

func linuxDeviceMinor(dev uint64) uint64 {
	return (dev & 0xff) | ((dev >> 12) & 0xffffff00)
}

func mountinfoSourceForSource(data []byte, source string) (string, bool) {
	resolved, resolveErr := filepath.EvalSymlinks(source)
	var deviceID string
	var stat syscall.Stat_t
	if err := syscall.Stat(source, &stat); err == nil {
		deviceID = fmt.Sprintf("%d:%d", linuxDeviceMajor(stat.Rdev), linuxDeviceMinor(stat.Rdev))
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		separator := -1
		for i, field := range fields {
			if field == "-" {
				separator = i
				break
			}
		}
		if separator < 0 || separator+2 >= len(fields) {
			continue
		}
		mountSource := unescapeMountinfoPath(fields[separator+2])
		sourceMatches := mountSource == source
		if !sourceMatches && resolveErr == nil {
			resolvedMountSource, err := filepath.EvalSymlinks(mountSource)
			sourceMatches = err == nil && resolvedMountSource == resolved
		}
		if (deviceID != "" && fields[2] == deviceID) || sourceMatches {
			return unescapeMountinfoPath(fields[4]), true
		}
	}
	return "", false
}

func mountinfoHasFilesystemRoot(data []byte, target string) bool {
	type mount struct {
		device string
		root   string
	}
	mounts := make(map[string]mount)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		point := unescapeMountinfoPath(fields[4])
		mounts[point] = mount{device: fields[2], root: unescapeMountinfoPath(fields[3])}
	}
	hostRoot, hostExists := mounts["/"]
	targetMount, targetExists := mounts[target]
	return targetExists && targetMount.root == "/" && hostExists && targetMount.device != hostRoot.device
}

func unescapeMountinfoPath(path string) string {
	return strings.NewReplacer(
		`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`,
	).Replace(path)
}
