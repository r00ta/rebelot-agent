// Package api defines the versioned rebelot machine-agent wire contract.
package api

import "time"

const RunAPIVersion = "rebelot/v1alpha1"

// Stage identifies a meaningful point in the agent lifecycle.
type Stage string

const (
	StageAgentStarted     Stage = "agent_started"
	StageNetworkReady     Stage = "network_ready"
	StageMetadataStarted  Stage = "metadata_started"
	StageMetadataReceived Stage = "metadata_received"
	StageRunStarted       Stage = "run_started"
	StageRunReceived      Stage = "run_received"
	StageStepStarted      Stage = "step_started"
	StageStepFinished     Stage = "step_finished"
	StageCompleted        Stage = "completed"
	StageRebooting        Stage = "rebooting"
	StageIdle             Stage = "idle"
	StageFailed           Stage = "failed"
)

// MachineFacts identifies this boot to the controller. Hardware values are
// hints; the bootstrap token authorizes the metadata exchange.
type MachineFacts struct {
	Hostname     string   `json:"hostname"`
	BootID       string   `json:"boot_id"`
	MACAddresses []string `json:"mac_addresses"`
	SMBIOSUUID   string   `json:"smbios_uuid,omitempty"`
	Serial       string   `json:"serial,omitempty"`
}

// MetadataRequest is sent while authenticating with the bootstrap token.
type MetadataRequest struct {
	MachineFacts
}

// MetadataResponse exchanges the bootstrap token for a machine-scoped token.
type MetadataResponse struct {
	MachineID  string `json:"machine_id"`
	AgentToken string `json:"agent_token"`
}

// StatusReport describes a transition in the agent lifecycle. MachineID is
// empty only for pre-metadata reports authenticated by the bootstrap token.
type StatusReport struct {
	EventID    string    `json:"event_id"`
	MachineID  string    `json:"machine_id,omitempty"`
	BootID     string    `json:"boot_id"`
	Stage      Stage     `json:"stage"`
	OccurredAt time.Time `json:"occurred_at"`
	Message    string    `json:"message,omitempty"`
	RunID      string    `json:"run_id,omitempty"`
	StepID     string    `json:"step_id,omitempty"`
}

// Heartbeat reports that the agent is alive and what it is doing. It is best
// effort, never retried, and does not change the lifecycle: StatusReport is
// authoritative. The step fields are set only while a step is executing.
type Heartbeat struct {
	MachineID     string     `json:"machine_id"`
	BootID        string     `json:"boot_id"`
	OccurredAt    time.Time  `json:"occurred_at"`
	Stage         Stage      `json:"stage"`
	RunID         string     `json:"run_id,omitempty"`
	StepID        string     `json:"step_id,omitempty"`
	StepStartedAt *time.Time `json:"step_started_at,omitempty"`
	// BytesDone and BytesTotal count the compressed image during a flash step.
	// BytesTotal is omitted when the server does not announce a length.
	BytesDone  int64 `json:"bytes_done,omitempty"`
	BytesTotal int64 `json:"bytes_total,omitempty"`
}

// CompletionAction tells the agent what to do after every step succeeds.
type CompletionAction string

const (
	CompletionIdle   CompletionAction = "idle"
	CompletionReboot CompletionAction = "reboot"
)

// Completion controls the final action for one run.
type Completion struct {
	Action CompletionAction `json:"action"`
}

// StepKind selects exactly one step payload.
type StepKind string

const (
	StepKindScript    StepKind = "script"
	StepKindPartition StepKind = "partition"
	StepKindFlash     StepKind = "flash"
	StepKindChroot    StepKind = "chroot"
	StepKindBoot      StepKind = "boot"
)

// ScriptStep is a trusted controller-provided POSIX shell script.
type ScriptStep struct {
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

// DiskIdentity contains optional controller-inventory preconditions. If set,
// every supplied field must match the by-id target before partition writes.
type DiskIdentity struct {
	Serial string `json:"serial,omitempty"`
	WWN    string `json:"wwn,omitempty"`
}

// DiskLayout is a complete destructive GPT layout for one stable device path.
type DiskLayout struct {
	Path       string        `json:"path"`
	Identity   *DiskIdentity `json:"identity,omitempty"`
	Partitions []Partition   `json:"partitions"`
}

// Partition uses exact sectors computed by the controller. EndSector is
// inclusive, matching sgdisk. TypeGUID and UUID are canonical UUID strings.
type Partition struct {
	Number      int    `json:"number"`
	StartSector uint64 `json:"start_sector"`
	EndSector   uint64 `json:"end_sector"`
	TypeGUID    string `json:"type_guid"`
	UUID        string `json:"uuid"`
	Name        string `json:"name,omitempty"`
}

// RAIDArray defines one mdadm array whose members are declared partitions.
// Name is used for /dev/md/<name>; Level is one of 0, 1, 5, 6, or 10.
type RAIDArray struct {
	Name         string   `json:"name"`
	Level        int      `json:"level"`
	Members      []string `json:"members"`
	SpareMembers []string `json:"spare_members,omitempty"`
	Metadata     string   `json:"metadata,omitempty"`
	ChunkSizeKiB int      `json:"chunk_size_kib,omitempty"`
}

// LogicalVolume is a linear LVM2 logical volume. Exactly one of SizeBytes or
// SizePercent is required; SizePercent applies to the volume group's free space.
type LogicalVolume struct {
	Name        string `json:"name"`
	SizeBytes   uint64 `json:"size_bytes,omitempty"`
	SizePercent int    `json:"size_percent,omitempty"`
}

// VolumeGroup defines a group over partition or mdraid physical volumes and
// the logical volumes the controller computed for that group.
type VolumeGroup struct {
	Name            string          `json:"name"`
	PhysicalVolumes []string        `json:"physical_volumes"`
	LogicalVolumes  []LogicalVolume `json:"logical_volumes"`
}

// ESPBootEntry describes one physical ESP and its firmware entry. Device is
// the whole-disk by-id path and Number is the partition number on that disk.
// Loader is the EFI loader path relative to the ESP root using backslashes.
type ESPBootEntry struct {
	Source string `json:"source"`
	Device string `json:"device"`
	Number int    `json:"number"`
	Label  string `json:"label"`
	Loader string `json:"loader"`
}

// Filesystem describes one mkfs operation. Type is ext4, xfs, vfat, or swap.
type Filesystem struct {
	Source  string   `json:"source"`
	Type    string   `json:"type"`
	Label   string   `json:"label,omitempty"`
	Options []string `json:"options,omitempty"`
}

// Mount describes a mount beneath the partition step's target. Target is an
// absolute path in the installed system, for example / or /boot/efi.
type Mount struct {
	Source  string   `json:"source"`
	Target  string   `json:"target"`
	Type    string   `json:"type"`
	Options []string `json:"options,omitempty"`
}

// PartitionStep destroys and recreates the listed disks, assembles arrays,
// formats leaf devices, and mounts the resulting tree in controller order.
type PartitionStep struct {
	Disks       []DiskLayout  `json:"disks"`
	Arrays      []RAIDArray   `json:"arrays,omitempty"`
	Groups      []VolumeGroup `json:"volume_groups,omitempty"`
	Filesystems []Filesystem  `json:"filesystems"`
	Mounts      []Mount       `json:"mounts"`
	Target      string        `json:"target"`
}

// BootStep registers every listed ESP, copies the primary ESP's EFI tree to
// each secondary ESP, and creates their UEFI entries after target bootloader installation.
type BootStep struct {
	Target     string         `json:"target"`
	PrimaryESP string         `json:"primary_esp"`
	Entries    []ESPBootEntry `json:"entries"`
}

// FlashStep streams a compressed tar root filesystem into an already-mounted
// target. SHA256 authenticates the compressed bytes, not the extracted tree.
type FlashStep struct {
	Sources []string `json:"sources"`
	SHA256  string   `json:"sha256"`
	Target  string   `json:"target"`
}

// ChrootStep executes one argv command in an already-mounted target. Standard
// API/bind mounts are managed by the agent for the duration of the command.
type ChrootStep struct {
	Target      string   `json:"target"`
	Command     []string `json:"command"`
	Environment []string `json:"environment,omitempty"`
}

// Step is one typed operation. Exactly the payload selected by Kind is set.
type Step struct {
	ID             string         `json:"id"`
	Kind           StepKind       `json:"kind"`
	TimeoutSeconds int            `json:"timeout_seconds,omitempty"`
	Script         *ScriptStep    `json:"script,omitempty"`
	Partition      *PartitionStep `json:"partition,omitempty"`
	Flash          *FlashStep     `json:"flash,omitempty"`
	Chroot         *ChrootStep    `json:"chroot,omitempty"`
	Boot           *BootStep      `json:"boot,omitempty"`
}

// RunResponse is one immutable, controller-planned run. Steps execute in array
// order. MachineID binds destructive plans to the machine that fetched them.
type RunResponse struct {
	APIVersion string     `json:"api_version"`
	RunID      string     `json:"run_id"`
	MachineID  string     `json:"machine_id"`
	Steps      []Step     `json:"steps"`
	Completion Completion `json:"completion"`
}

// StepState is the controller-visible result of an execution.
type StepState string

const (
	StepPassed  StepState = "passed"
	StepFailed  StepState = "failed"
	StepTimeout StepState = "timeout"
)

// StepResult is reported exactly once per execution and retried until the
// controller acknowledges it. Output contains the tail when truncated.
type StepResult struct {
	RunID           string    `json:"run_id"`
	MachineID       string    `json:"machine_id"`
	BootID          string    `json:"boot_id"`
	StepID          string    `json:"step_id"`
	Kind            StepKind  `json:"kind"`
	State           StepState `json:"state"`
	ExitCode        int       `json:"exit_code"`
	StartedAt       time.Time `json:"started_at"`
	FinishedAt      time.Time `json:"finished_at"`
	Stdout          string    `json:"stdout"`
	Stderr          string    `json:"stderr"`
	StdoutTruncated bool      `json:"stdout_truncated"`
	StderrTruncated bool      `json:"stderr_truncated"`
	Error           string    `json:"error,omitempty"`
}
