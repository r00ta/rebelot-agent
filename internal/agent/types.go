package agent

import "github.com/r00ta/rebelot-agent/api"

const RunAPIVersion = api.RunAPIVersion

type Stage = api.Stage

const (
	StageAgentStarted     = api.StageAgentStarted
	StageNetworkReady     = api.StageNetworkReady
	StageMetadataStarted  = api.StageMetadataStarted
	StageMetadataReceived = api.StageMetadataReceived
	StageRunStarted       = api.StageRunStarted
	StageRunReceived      = api.StageRunReceived
	StageStepStarted      = api.StageStepStarted
	StageStepFinished     = api.StageStepFinished
	StageCompleted        = api.StageCompleted
	StageRebooting        = api.StageRebooting
	StageIdle             = api.StageIdle
	StageFailed           = api.StageFailed
)

type MachineFacts = api.MachineFacts
type MetadataRequest = api.MetadataRequest
type MetadataResponse = api.MetadataResponse
type StatusReport = api.StatusReport
type Heartbeat = api.Heartbeat
type CompletionAction = api.CompletionAction

type Completion = api.Completion

const (
	CompletionIdle   = api.CompletionIdle
	CompletionReboot = api.CompletionReboot
)

type StepKind = api.StepKind

const (
	StepKindScript    = api.StepKindScript
	StepKindPartition = api.StepKindPartition
	StepKindFlash     = api.StepKindFlash
	StepKindChroot    = api.StepKindChroot
	StepKindBoot      = api.StepKindBoot
)

type ScriptStep = api.ScriptStep
type DiskIdentity = api.DiskIdentity
type DiskLayout = api.DiskLayout
type Partition = api.Partition
type RAIDArray = api.RAIDArray
type LogicalVolume = api.LogicalVolume
type VolumeGroup = api.VolumeGroup
type ESPBootEntry = api.ESPBootEntry
type Filesystem = api.Filesystem
type Mount = api.Mount
type PartitionStep = api.PartitionStep
type BootStep = api.BootStep
type FlashStep = api.FlashStep
type ChrootStep = api.ChrootStep
type Step = api.Step
type RunResponse = api.RunResponse
type StepState = api.StepState

const (
	StepPassed  = api.StepPassed
	StepFailed  = api.StepFailed
	StepTimeout = api.StepTimeout
)

type StepResult = api.StepResult
