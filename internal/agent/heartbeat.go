package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// stepProgress counts the bytes of the current download. The executor writes
// it while the heartbeat goroutine reads it. A nil receiver discards updates.
type stepProgress struct {
	done, total atomic.Int64
}

// start begins a new count; an unknown total is zero or negative.
func (p *stepProgress) start(total int64) {
	if p != nil {
		p.done.Store(0)
		p.total.Store(max(total, 0))
	}
}

func (p *stepProgress) Write(data []byte) (int, error) {
	if p != nil {
		p.done.Add(int64(len(data)))
	}
	return len(data), nil
}

// activity is what the agent is doing now, as acknowledged by the controller.
type activity struct {
	mu            sync.Mutex
	stage         Stage
	runID         string
	stepID        string
	stepStartedAt time.Time
	progress      stepProgress
}

func (s *activity) record(report StatusReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stage = report.Stage
	if report.RunID != "" {
		s.runID = report.RunID
	}
	if report.Stage == StageStepStarted {
		s.stepID, s.stepStartedAt = report.StepID, time.Now().UTC()
	} else {
		s.stepID, s.stepStartedAt = "", time.Time{}
	}
	s.progress.start(0)
}

func (s *activity) heartbeat() Heartbeat {
	s.mu.Lock()
	defer s.mu.Unlock()
	beat := Heartbeat{Stage: s.stage, RunID: s.runID, StepID: s.stepID, OccurredAt: time.Now().UTC()}
	if s.stepID != "" {
		startedAt := s.stepStartedAt
		beat.StepStartedAt = &startedAt
		beat.BytesDone = s.progress.done.Load()
		beat.BytesTotal = s.progress.total.Load()
	}
	return beat
}

// startHeartbeats reports liveness until the returned function is called.
// Heartbeats are best effort: they are never retried, and no failure affects
// the run. It must be called once the machine identity is known.
func (a *Agent) startHeartbeats(ctx context.Context) (stop func()) {
	if a.cfg.HeartbeatInterval <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	machineID, bootID, token := a.machineID, a.facts.BootID, a.token
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(a.cfg.HeartbeatInterval)
		defer ticker.Stop()
		failing := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			beat := a.activity.heartbeat()
			beat.MachineID, beat.BootID = machineID, bootID
			err := a.client.heartbeat(ctx, token, beat)
			if ctx.Err() != nil {
				return
			}
			// Log changes only, so that an outage does not flood the journal.
			if err != nil && !failing {
				a.log.Warn("heartbeat failed; continuing", "error", err)
			} else if err == nil && failing {
				a.log.Info("heartbeat restored")
			}
			failing = err != nil
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
