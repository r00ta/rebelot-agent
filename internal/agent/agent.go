package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"time"
)

// Agent executes one controller-provided run. A completed idle run waits for
// process termination rather than fetching and executing the same run again.
type Agent struct {
	cfg    Config
	client *controllerClient
	log    *slog.Logger
	facts  MachineFacts

	activity activity

	machineID     string
	token         string
	mountInfoPath string
	sync          func()
	reboot        func() error
}

// New validates configuration and constructs an agent.
func New(cfg Config, logger *slog.Logger) (*Agent, error) {
	if cfg.WorkDir == "" {
		cfg.WorkDir = "/run/rebelot"
	}
	if cfg.RetryInterval == 0 {
		cfg.RetryInterval = 5 * time.Second
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 30 * time.Second
	}
	if cfg.StepTimeout == 0 {
		cfg.StepTimeout = 5 * time.Minute
	}
	if cfg.RetryInterval < 0 || cfg.RequestTimeout < 0 || cfg.StepTimeout < 0 || cfg.HeartbeatInterval < 0 || cfg.OutputLimit < 0 {
		return nil, errors.New("durations and output limit must not be negative")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Agent{
		cfg:           cfg,
		client:        newControllerClient(cfg.Controller, cfg.RequestTimeout),
		log:           logger,
		facts:         collectMachineFacts(),
		machineID:     cfg.MachineID,
		token:         firstNonEmpty(cfg.AgentToken, cfg.BootstrapToken),
		mountInfoPath: "/proc/self/mountinfo",
		sync:          syscall.Sync,
		reboot: func() error {
			return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
		},
	}, nil
}

// Run bootstraps if necessary, executes one typed run and performs its
// controller-selected completion action.
func (a *Agent) Run(ctx context.Context) error {
	if err := os.MkdirAll(a.cfg.WorkDir, 0o700); err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}
	if err := a.report(ctx, StageAgentStarted, "", "", "agent process started"); err != nil {
		return err
	}
	if err := a.report(ctx, StageNetworkReady, "", "", "controller channel reachable"); err != nil {
		return err
	}

	if a.machineID == "" {
		if err := a.report(ctx, StageMetadataStarted, "", "", "requesting machine metadata"); err != nil {
			return err
		}
		var metadata MetadataResponse
		if err := a.retry(ctx, "fetch metadata", func() error {
			// Interfaces may have appeared since the agent started.
			a.facts.MACAddresses = collectMACAddresses()
			var err error
			metadata, err = a.client.metadata(ctx, a.token, MetadataRequest{MachineFacts: a.facts})
			return err
		}); err != nil {
			if rejected := (*responseError)(nil); errors.As(err, &rejected) {
				return a.failAndIdle(ctx, "", "", err.Error())
			}
			return err
		}
		if metadata.MachineID == "" || metadata.AgentToken == "" {
			return a.failAndIdle(ctx, "", "", "controller returned incomplete metadata")
		}
		a.machineID = metadata.MachineID
		a.token = metadata.AgentToken
		if err := a.report(ctx, StageMetadataReceived, "", "", "machine metadata received"); err != nil {
			return err
		}
	}

	defer a.startHeartbeats(ctx)()

	if err := a.report(ctx, StageRunStarted, "", "", "requesting run"); err != nil {
		return err
	}
	var run RunResponse
	if err := a.retry(ctx, "fetch run", func() error {
		var err error
		run, err = a.client.run(ctx, a.token, a.machineID, a.facts.BootID)
		return err
	}); err != nil {
		if rejected := (*responseError)(nil); errors.As(err, &rejected) {
			return a.failAndIdle(ctx, "", "", err.Error())
		}
		return err
	}
	if err := validateRun(run, a.machineID); err != nil {
		return a.failAndIdle(ctx, run.RunID, "", err.Error())
	}
	if err := a.report(ctx, StageRunReceived, run.RunID, "", fmt.Sprintf("received %d steps", len(run.Steps))); err != nil {
		return err
	}

	executor := newStepExecutor(a.cfg.WorkDir, a.cfg.OutputLimit, a.cfg.StepTimeout)
	executor.mountInfoPath = a.mountInfoPath
	executor.setDownloadTimeout(a.cfg.RequestTimeout)
	executor.progress = &a.activity.progress
	cleaned := false
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := executor.cleanupMounts(cleanupCtx, os.Stderr); err != nil {
			cleaned = false
			return err
		}
		cleaned = true
		return nil
	}
	defer func() {
		if !cleaned {
			_ = cleanup()
		}
	}()

	for index, step := range run.Steps {
		if err := a.report(ctx, StageStepStarted, run.RunID, step.ID, "executing "+string(step.Kind)); err != nil {
			return err
		}
		result := executor.execute(ctx, run, index, step, a.machineID, a.facts.BootID)
		if err := a.reportStepOutcome(ctx, run.RunID, step, result); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if result.State != StepPassed {
			message := "step did not pass; reboot suppressed"
			if err := cleanup(); err != nil {
				message += "; " + err.Error()
			}
			return a.failAndIdle(ctx, run.RunID, step.ID, message)
		}
	}
	var persistedFlashTargets map[string]struct{}
	for _, step := range run.Steps {
		if step.Kind != StepKindFlash {
			continue
		}
		target := step.Flash.Target
		if persistedFlashTargets == nil {
			persistedFlashTargets = make(map[string]struct{})
		}
		if _, ok := persistedFlashTargets[target]; ok {
			continue
		}
		persistedFlashTargets[target] = struct{}{}
		if err := persistInstalledConfig(target, FileConfig{
			Controller: a.cfg.Controller,
			MachineID:  a.machineID,
			AgentToken: a.token,
		}); err != nil {
			message := "persist installed agent config: " + err.Error()
			if cleanupErr := cleanup(); cleanupErr != nil {
				message += "; unmount target: " + cleanupErr.Error()
			}
			return a.failAndIdle(ctx, run.RunID, "", message)
		}
	}

	if err := cleanup(); err != nil {
		return a.failAndIdle(ctx, run.RunID, "", "unmount target: "+err.Error())
	}
	if err := a.report(ctx, StageCompleted, run.RunID, "", "all steps passed"); err != nil {
		return err
	}
	switch run.Completion.Action {
	case CompletionReboot:
		if err := a.report(ctx, StageRebooting, run.RunID, "", "controller requested reboot"); err != nil {
			return err
		}
		a.sync()
		if err := a.reboot(); err != nil {
			return a.failAndIdle(ctx, run.RunID, "", "reboot failed: "+err.Error())
		}
		return nil
	case CompletionIdle:
		return a.idle(ctx, run.RunID, "controller requested idle")
	default:
		panic("validated completion action changed")
	}
}

func (a *Agent) report(ctx context.Context, stage Stage, runID, stepID, message string) error {
	eventID, err := newEventID()
	if err != nil {
		return fmt.Errorf("generate event ID: %w", err)
	}
	report := StatusReport{
		EventID:    eventID,
		MachineID:  a.machineID,
		BootID:     a.facts.BootID,
		Stage:      stage,
		OccurredAt: time.Now().UTC(),
		Message:    message,
		RunID:      runID,
		StepID:     stepID,
	}
	if err := a.retry(ctx, "report stage "+string(stage), func() error {
		return a.client.status(ctx, a.token, report)
	}); err != nil {
		return err
	}
	a.activity.record(report)
	return nil
}

func (a *Agent) retry(ctx context.Context, operation string, call func() error) error {
	for {
		err := call()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var httpError *HTTPError
		var rejected *responseError
		if (errors.As(err, &httpError) && !httpError.temporary()) || errors.As(err, &rejected) {
			return fmt.Errorf("%s: %w", operation, err)
		}
		a.log.Warn("controller call failed; retrying", "operation", operation, "error", err, "retry_in", a.cfg.RetryInterval)
		timer := time.NewTimer(a.cfg.RetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// reportStepOutcome reports step_finished and posts the step result. If the
// run is cancelled while a step is in flight, the outcome is still posted on a
// detached context: the controller ledger must not keep the step indeterminate
// because the agent received SIGTERM.
func (a *Agent) reportStepOutcome(ctx context.Context, runID string, step Step, result StepResult) error {
	detached := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	}
	stepCtx := ctx
	var cancel context.CancelFunc
	if ctx.Err() != nil {
		stepCtx, cancel = detached()
		defer cancel()
	}
	finished := false
	if err := a.report(stepCtx, StageStepFinished, runID, step.ID, string(result.State)); err == nil {
		finished = true
	} else if ctx.Err() == nil {
		return err
	}
	if !finished {
		stepCtx, cancel = detached()
		defer cancel()
		if err := a.report(stepCtx, StageStepFinished, runID, step.ID, string(result.State)); err != nil {
			return err
		}
	}
	post := func(reportCtx context.Context) error {
		return a.retry(reportCtx, "report step result", func() error {
			return a.client.result(reportCtx, a.token, step.ID, result)
		})
	}
	err := post(stepCtx)
	if err != nil && ctx.Err() != nil {
		finalCtx, finalCancel := detached()
		defer finalCancel()
		return post(finalCtx)
	}
	return err
}

func (a *Agent) failAndIdle(ctx context.Context, runID, stepID, message string) error {
	if err := a.report(ctx, StageFailed, runID, stepID, message); err != nil {
		return err
	}
	return a.idle(ctx, runID, message)
}

func (a *Agent) idle(ctx context.Context, runID, message string) error {
	if err := a.report(ctx, StageIdle, runID, "", message); err != nil {
		return err
	}
	a.log.Info("agent idle; machine remains running", "run_id", runID)
	<-ctx.Done()
	return nil
}

func newEventID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16]), nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
