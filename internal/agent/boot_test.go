package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func bootTestMountInfo(t *testing.T, target, source, mountpoint string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	var stat syscall.Stat_t
	if err := syscall.Stat(source, &stat); err != nil {
		t.Fatalf("stat source fixture: %v", err)
	}
	major := uint64((stat.Rdev >> 8) & 0xfff)
	minor := uint64(stat.Rdev & 0xfff)
	content := "0 0 0:1 / / rw,relatime - tmpfs tmpfs rw\n" +
		fmt.Sprintf("36 25 %d:%d / %s rw,relatime - ext4 /dev/root rw\n", major, minor, target) +
		"36 27 253:1 / " + mountpoint + " rw,relatime - vfat /dev/vda1 rw\n"
	t.Logf("boot fixture: major=%d minor=%d target=%s mountpoint=%s", major, minor, target, mountpoint)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type bootFakeRunner struct {
	calls  []partitionRecordedCommand
	failAt int
	nvram  string
}

func (r *bootFakeRunner) Run(_ context.Context, command commandSpec) error {
	r.calls = append(r.calls, partitionRecordedCommand{name: command.name, args: append([]string(nil), command.args...)})
	if command.name == "efibootmgr" && len(command.args) == 1 && command.args[0] == "-v" {
		if command.stdout != nil {
			_, _ = io.WriteString(command.stdout, r.nvram)
		}
		return nil
	}
	if command.name == "mount" && len(command.args) == 3 && command.args[0] == "--bind" {
		if err := os.Remove(command.args[2]); err != nil {
			return err
		}
		return os.Symlink(command.args[1], command.args[2])
	}
	if command.name == "efibootmgr" && r.failAt == len(r.calls) {
		return fmt.Errorf("injected firmware write failure")
	}
	return nil
}

func TestMountinfoSourceForSourceFindsExistingMount(t *testing.T) {
	source := "/dev/zero"
	var stat syscall.Stat_t
	if err := syscall.Stat(source, &stat); err != nil {
		t.Fatal(err)
	}
	major := linuxDeviceMajor(stat.Rdev)
	minor := linuxDeviceMinor(stat.Rdev)
	info := fmt.Sprintf("0 0 0:1 / / rw,relatime - tmpfs tmpfs rw\n36 27 %d:%d / /mnt/esp rw,relatime - vfat %s rw\n", major, minor, source)
	if got, ok := mountinfoSourceForSource([]byte(info), source); !ok || got != "/mnt/esp" {
		t.Fatalf("mountinfoSourceForSource() = %q, %v, want /mnt/esp, true", got, ok)
	}
}

func TestMountinfoSourceForSourceMatchesCanonicalMountSource(t *testing.T) {
	source := "/dev/zero"
	info := "0 0 0:1 / / rw,relatime - tmpfs tmpfs rw\n36 27 8:99 / /mnt/esp rw,relatime - vfat /dev/zero rw\n"
	if got, ok := mountinfoSourceForSource([]byte(info), source); !ok || got != "/mnt/esp" {
		t.Fatalf("mountinfoSourceForSource() = %q, %v, want /mnt/esp, true", got, ok)
	}
}

func TestExecuteBootCopiesESPAndRegistersEntries(t *testing.T) {
	target := t.TempDir()
	primarySource := filepath.Join(target, ".primary-esp-source")
	if err := os.MkdirAll(filepath.Join(primarySource, "EFI/debian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primarySource, "EFI/debian/shimx64.efi"), []byte("shim"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &bootFakeRunner{}
	executor := &stepExecutor{
		commands: runner, mounts: &mountTracker{}, mountInfoPath: flashTestMountInfoPath(t, target),
		mountSource: func(_ context.Context, _, _ string) (string, bool, error) { return primarySource, true, nil },
	}
	step := Step{Kind: StepKindBoot, Boot: &BootStep{
		Target: target, PrimaryESP: "/dev/disk/by-partuuid/esp-a",
		Entries: []ESPBootEntry{
			{Source: "/dev/disk/by-partuuid/esp-a", Device: "/dev/disk/by-id/disk-a", Number: 1, Label: "rebelot-disk-a", Loader: "\\EFI\\debian\\shimx64.efi"},
			{Source: "/dev/disk/by-partuuid/esp-b", Device: "/dev/disk/by-id/disk-b", Number: 1, Label: "rebelot-disk-b", Loader: "\\EFI\\debian\\shimx64.efi"},
			{Source: "/dev/disk/by-partuuid/esp-c", Device: "/dev/disk/by-id/disk-c", Number: 2, Label: "rebelot-disk-c", Loader: "\\EFI\\debian\\shimx64.efi"},
		},
	}}
	if err := executor.executeBoot(context.Background(), step, io.Discard, io.Discard); err != nil {
		t.Fatalf("executeBoot() error = %v", err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(target, ".rebelot-boot-*")); len(leftovers) != 0 {
		t.Fatalf("mountpoints left in the installed system: %q", leftovers)
	}

	primaryMount := filepath.Join(target, ".rebelot-boot-primary")
	want := []partitionRecordedCommand{
		{name: "mount", args: []string{"--bind", primarySource, primaryMount}},
		{name: "mount", args: []string{"-o", "remount,ro,bind", primaryMount}},
		{name: "efibootmgr", args: []string{"-v"}},
	}
	for i, entry := range step.Boot.Entries[1:] {
		mountpoint := filepath.Join(target, fmt.Sprintf(".rebelot-boot-esp-%d", i+1))
		want = append(want,
			partitionRecordedCommand{name: "mount", args: []string{"-t", "vfat", entry.Source, mountpoint}},
			partitionRecordedCommand{name: "rsync", args: []string{"-r", "--delete", primaryMount + "/EFI/", mountpoint + "/EFI/"}},
		)
	}
	// Each created entry goes to the front of BootOrder, so the first ESP is last.
	for _, i := range []int{2, 1, 0} {
		entry := step.Boot.Entries[i]
		want = append(want, partitionRecordedCommand{name: "efibootmgr", args: []string{"--create", "--disk", entry.Device, "--part", fmt.Sprint(entry.Number), "--label", entry.Label, "--loader", entry.Loader}})
	}
	want = append(want,
		partitionRecordedCommand{name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, ".rebelot-boot-esp-2")}},
		partitionRecordedCommand{name: "umount", args: []string{"--verbose", "-R", filepath.Join(target, ".rebelot-boot-esp-1")}},
		partitionRecordedCommand{name: "umount", args: []string{"--verbose", "-R", primaryMount}},
	)
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("commands =\n%#v\nwant\n%#v", runner.calls, want)
	}
}

func TestExecuteBootReplacesDuplicateFirmwareEntries(t *testing.T) {
	target := t.TempDir()
	primarySource := filepath.Join(target, ".primary-esp-source")
	if err := os.MkdirAll(filepath.Join(primarySource, "EFI/debian"), 0o755); err != nil {
		t.Fatal(err)
	}
	nvram := "Boot000A* disk-a\tHD(1,GPT,esp-a,0x800,0x100000)/File(\\EFI\\debian\\shimx64.efi)\n" +
		"Boot000B* disk-a\tHD(1,GPT,esp-a,0x800,0x100000)/File(\\EFI\\debian\\shimx64.efi)\n" +
		"Boot000C* other\tHD(1,GPT,esp-c,0x800,0x100000)/File(\\EFI\\debian\\shimx64.efi)\n"
	runner := &bootFakeRunner{nvram: nvram}
	executor := &stepExecutor{
		commands: runner, mounts: &mountTracker{}, mountInfoPath: flashTestMountInfoPath(t, target),
		mountSource: func(_ context.Context, _, _ string) (string, bool, error) { return primarySource, true, nil },
	}
	step := Step{Boot: &BootStep{
		Target: target, PrimaryESP: "/dev/disk/by-partuuid/esp-a",
		Entries: []ESPBootEntry{{
			Source: "/dev/disk/by-partuuid/esp-a", Device: "/dev/disk/by-id/disk-a",
			Number: 1, Label: "disk-a", Loader: "\\EFI\\debian\\shimx64.efi",
		}},
	}}
	if err := executor.executeBoot(context.Background(), step, io.Discard, io.Discard); err != nil {
		t.Fatalf("executeBoot() error = %v", err)
	}
	primaryMount := filepath.Join(target, ".rebelot-boot-primary")
	want := []partitionRecordedCommand{
		{name: "mount", args: []string{"--bind", primarySource, primaryMount}},
		{name: "mount", args: []string{"-o", "remount,ro,bind", primaryMount}},
		{name: "efibootmgr", args: []string{"-v"}},
		{name: "efibootmgr", args: []string{"--bootnum", "000A", "--delete-bootnum"}},
		{name: "efibootmgr", args: []string{"--bootnum", "000B", "--delete-bootnum"}},
		{name: "efibootmgr", args: []string{"--create", "--disk", "/dev/disk/by-id/disk-a", "--part", "1", "--label", "disk-a", "--loader", "\\EFI\\debian\\shimx64.efi"}},
		{name: "umount", args: []string{"--verbose", "-R", primaryMount}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("commands =\n%#v\nwant\n%#v", runner.calls, want)
	}
}

func TestFirmwareEntryMatches(t *testing.T) {
	existingPartitions := t.TempDir()
	if err := os.WriteFile(filepath.Join(existingPartitions, "other-live"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	entry := ESPBootEntry{Label: "disk-a", Loader: "\\EFI\\debian\\shimx64.efi"}
	for _, test := range []struct {
		name, label, path, partitions string
		want                          bool
	}{
		{"old efibootmgr format", "disk-a", `HD(1,GPT,ESP-A,0x800,0x100000)/File(\EFI\debian\shimx64.efi)`, existingPartitions, true},
		{"new efibootmgr format", "disk-a", `HD(1,GPT,esp-a,0x800,0x80000)/\EFI\debian\shimx64.efi`, existingPartitions, true},
		{"partition from an earlier deployment", "disk-a", `HD(1,GPT,gone,0x800,0x80000)/\EFI\debian\shimx64.efi`, existingPartitions, true},
		{"another live partition", "disk-a", `HD(1,GPT,other-live,0x800,0x80000)/\EFI\debian\shimx64.efi`, existingPartitions, false},
		{"unknown partitions", "disk-a", `HD(1,GPT,gone,0x800,0x80000)/\EFI\debian\shimx64.efi`, filepath.Join(existingPartitions, "absent"), false},
		{"other label", "Ubuntu", `HD(1,GPT,esp-a,0x800,0x80000)/\EFI\debian\shimx64.efi`, existingPartitions, false},
		{"other loader", "disk-a", `HD(1,GPT,esp-a,0x800,0x80000)/\EFI\debian\grubx64.efi`, existingPartitions, false},
		{"loader suffix only", "disk-a", `HD(1,GPT,esp-a,0x800,0x80000)/\OLD\EFI\debian\shimx64.efi`, existingPartitions, false},
		{"not a disk entry", "disk-a", `PciRoot(0x0)/Pci(0x2,0x0)/\EFI\debian\shimx64.efi`, existingPartitions, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &stepExecutor{partUUIDPath: test.partitions}
			if got := executor.firmwareEntryMatches(firmwareEntry{label: test.label, path: test.path}, entry, "esp-a"); got != test.want {
				t.Fatalf("firmwareEntryMatches() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestValidateBootAcceptsCanonicalUEFILoaderPath(t *testing.T) {
	step := Step{Boot: &BootStep{Target: "/mnt/target", PrimaryESP: "/dev/disk/by-partuuid/esp-a", Entries: []ESPBootEntry{
		{Source: "/dev/disk/by-partuuid/esp-a", Device: "/dev/disk/by-id/disk-a", Number: 1, Label: "rebelot-primary", Loader: "\\EFI\\debian\\shimx64.efi"},
		{Source: "/dev/disk/by-partuuid/esp-b", Device: "/dev/disk/by-id/disk-b", Number: 1, Label: "rebelot", Loader: "\\EFI\\debian\\shimx64.efi"},
	}}}
	if err := validateBoot(step.Boot); err != nil {
		t.Fatalf("valid efibootmgr loader rejected: %v", err)
	}
	step.Boot.Entries[0].Loader = "\\\\EFI\\\\debian\\\\shimx64.efi"
	if err := validateBoot(step.Boot); err == nil {
		t.Fatal("double-leading-backslash loader accepted")
	}
	step.Boot.Entries[0].Loader = "EFI/debian/shimx64.efi"
	if err := validateBoot(step.Boot); err == nil {
		t.Fatal("loader without EFI namespace backslash accepted")
	}
}

func TestExecuteBootMountsPrimaryReadOnly(t *testing.T) {
	target := t.TempDir()
	primarySource := filepath.Join(target, "boot/efi")
	primaryTarget := filepath.Join(target, ".rebelot-boot-primary")
	if err := os.MkdirAll(filepath.Join(primarySource, "EFI"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &bootFakeRunner{}
	executor := &stepExecutor{
		commands: runner, mounts: &mountTracker{}, mountInfoPath: flashTestMountInfoPath(t, target),
		mountSource: func(_ context.Context, _, _ string) (string, bool, error) { return primarySource, true, nil },
	}
	step := Step{Boot: &BootStep{Target: target, PrimaryESP: "/dev/vda1"}}
	if err := executor.executeBoot(context.Background(), step, io.Discard, io.Discard); err != nil {
		t.Fatalf("executeBoot with no entries: %v", err)
	}
	want := [][]string{{"--bind", primarySource, primaryTarget}, {"-o", "remount,ro,bind", primaryTarget}, {"--verbose", "-R", primaryTarget}}
	if len(runner.calls) != len(want) {
		t.Fatalf("primary mount/remount calls = %#v, want %#v", runner.calls, want)
	}
	for i := range want {
		if !reflect.DeepEqual(runner.calls[i].args, want[i]) {
			t.Fatalf("command %d args = %#v, want %#v", i, runner.calls[i].args, want[i])
		}
	}
}

func TestExecuteBootStopsAfterFirmwareRegistrationFailure(t *testing.T) {
	target := t.TempDir()
	primary := filepath.Join(target, ".primary-esp-source")
	if err := os.MkdirAll(filepath.Join(primary, "EFI/debian"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &bootFakeRunner{failAt: 6}
	executor := &stepExecutor{
		commands: runner, mounts: &mountTracker{}, mountInfoPath: flashTestMountInfoPath(t, target),
		mountSource: func(_ context.Context, _, _ string) (string, bool, error) { return primary, true, nil },
	}
	step := Step{Boot: &BootStep{
		Target: target, PrimaryESP: "/dev/disk/by-partuuid/esp-a",
		Entries: []ESPBootEntry{
			{Source: "/dev/disk/by-partuuid/esp-a", Device: "/dev/disk/by-id/disk-a", Number: 1, Label: "disk-a", Loader: "\\EFI\\debian\\shimx64.efi"},
			{Source: "/dev/disk/by-partuuid/esp-b", Device: "/dev/disk/by-id/disk-b", Number: 1, Label: "disk-b", Loader: "\\EFI\\debian\\shimx64.efi"},
		},
	}}
	if err := executor.executeBoot(context.Background(), step, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "register UEFI entry") {
		t.Fatalf("firmware registration error = %v", err)
	}
	last := runner.calls[len(runner.calls)-1]
	if last.name != "umount" || last.args[len(last.args)-1] != filepath.Join(target, ".rebelot-boot-primary") {
		t.Fatalf("last command = %#v, want primary ESP unmount", last)
	}
}
