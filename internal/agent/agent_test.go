package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeController struct {
	t               *testing.T
	machineID       string
	bootstrapToken  string
	agentToken      string
	run             RunResponse
	failFirstStatus bool
	onCompleted     func()

	mu                sync.Mutex
	statuses          []StatusReport
	attemptedEventIDs []string
	results           []StepResult
	statusAttempts    int
	metadataCalls     int
	runCalls          int
}

func (f *fakeController) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/agent/v1/status":
			var report StatusReport
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				f.t.Errorf("decode status: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			expectedToken := f.agentToken
			if report.MachineID == "" {
				expectedToken = f.bootstrapToken
			}
			if r.Header.Get("Authorization") != "Bearer "+expectedToken {
				f.t.Errorf("status authorization = %q, want token %q", r.Header.Get("Authorization"), expectedToken)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			f.mu.Lock()
			f.statusAttempts++
			f.attemptedEventIDs = append(f.attemptedEventIDs, report.EventID)
			fail := f.failFirstStatus && f.statusAttempts == 1
			if !fail {
				f.statuses = append(f.statuses, report)
			}
			f.mu.Unlock()
			if !fail && report.Stage == StageCompleted && f.onCompleted != nil {
				f.onCompleted()
			}
			if fail {
				http.Error(w, "try again", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/agent/v1/metadata":
			if r.Header.Get("Authorization") != "Bearer "+f.bootstrapToken {
				f.t.Errorf("metadata authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var request MetadataRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				f.t.Errorf("decode metadata: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if request.Hostname == "" || request.BootID == "" || len(request.MACAddresses) == 0 {
				f.t.Errorf("incomplete metadata request: %+v", request)
			}
			f.mu.Lock()
			f.metadataCalls++
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(MetadataResponse{MachineID: f.machineID, AgentToken: f.agentToken})
		case r.Method == http.MethodGet && r.URL.Path == "/agent/v1/run":
			if r.Header.Get("Authorization") != "Bearer "+f.agentToken {
				f.t.Errorf("run authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("machine_id") != f.machineID || r.URL.Query().Get("boot_id") == "" {
				f.t.Errorf("unexpected run query: %s", r.URL.RawQuery)
			}
			f.mu.Lock()
			f.runCalls++
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(f.run)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/agent/v1/steps/") && strings.HasSuffix(r.URL.Path, "/result"):
			if r.Header.Get("Authorization") != "Bearer "+f.agentToken {
				f.t.Errorf("result authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var result StepResult
			if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
				f.t.Errorf("decode result: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.results = append(f.results, result)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			f.t.Errorf("unexpected controller request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
}

func testScript(id, content string) Step {
	digest := sha256.Sum256([]byte(content))
	return Step{
		ID: id, Kind: StepKindScript,
		Script: &ScriptStep{Content: content, SHA256: hex.EncodeToString(digest[:])},
	}
}

func newTestAgent(t *testing.T, persistent bool, run RunResponse) (*Agent, *fakeController) {
	t.Helper()
	run.APIVersion = RunAPIVersion
	run.MachineID = "machine-1"
	f := &fakeController{t: t, machineID: "machine-1", bootstrapToken: "bootstrap", agentToken: "agent", run: run}
	server := f.server()
	t.Cleanup(server.Close)
	cfg := Config{
		Controller:     server.URL,
		BootstrapToken: "bootstrap",
		WorkDir:        t.TempDir(),
		RetryInterval:  time.Millisecond,
		RequestTimeout: 2 * time.Second,
		StepTimeout:    2 * time.Second,
		OutputLimit:    64 << 10,
	}
	if persistent {
		cfg.BootstrapToken = ""
		cfg.MachineID = "machine-1"
		cfg.AgentToken = "agent"
	}
	a, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.facts = MachineFacts{Hostname: "host", BootID: "boot-1", MACAddresses: []string{"00:11:22:33:44:55"}}
	a.sync = func() {}
	a.reboot = func() error {
		t.Error("unexpected reboot")
		return nil
	}
	return a, f
}

func runIdle(t *testing.T, a *Agent, f *fakeController) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		idle := len(f.statuses) > 0 && f.statuses[len(f.statuses)-1].Stage == StageIdle
		f.mu.Unlock()
		if idle {
			time.Sleep(10 * time.Millisecond)
			cancel()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("agent returned before idle: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("agent did not become idle")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not stop after cancellation")
		return nil
	}
}

func stageList(f *fakeController) []Stage {
	f.mu.Lock()
	defer f.mu.Unlock()
	stages := make([]Stage, len(f.statuses))
	for i, report := range f.statuses {
		stages[i] = report.Stage
	}
	return stages
}

func TestAgentBootstrapExecutesStepsAndIdles(t *testing.T) {
	run := RunResponse{
		RunID: "run-1",
		Steps: []Step{
			testScript("first", "printf first; test \"$REBELOT_RUN_ID\" = run-1\n"),
			testScript("second", "printf second\n"),
		},
		Completion: Completion{Action: CompletionIdle},
	}
	a, f := newTestAgent(t, false, run)
	f.failFirstStatus = true
	if err := runIdle(t, a, f); err != nil {
		t.Fatalf("Run: %v", err)
	}
	wantStages := []Stage{
		StageAgentStarted, StageNetworkReady, StageMetadataStarted, StageMetadataReceived,
		StageRunStarted, StageRunReceived, StageStepStarted, StageStepFinished,
		StageStepStarted, StageStepFinished, StageCompleted, StageIdle,
	}
	if got := stageList(f); !reflect.DeepEqual(got, wantStages) {
		t.Fatalf("stages = %v, want %v", got, wantStages)
	}
	if len(f.results) != 2 || f.results[0].Stdout != "first" || f.results[1].Stdout != "second" {
		t.Fatalf("unexpected results: %+v", f.results)
	}
	for _, result := range f.results {
		if result.State != StepPassed || result.RunID != "run-1" || result.MachineID != "machine-1" || result.Kind != StepKindScript {
			t.Fatalf("invalid result identity or state: %+v", result)
		}
	}
	if f.metadataCalls != 1 || f.runCalls != 1 {
		t.Fatalf("metadata calls = %d, run calls = %d", f.metadataCalls, f.runCalls)
	}
	if f.statusAttempts != len(f.statuses)+1 {
		t.Fatalf("status attempts = %d, successful statuses = %d", f.statusAttempts, len(f.statuses))
	}
	if f.attemptedEventIDs[0] == "" || f.attemptedEventIDs[0] != f.attemptedEventIDs[1] {
		t.Fatalf("retried event ID changed: %q then %q", f.attemptedEventIDs[0], f.attemptedEventIDs[1])
	}
}

func TestAgentFailedStepStopsRunWithoutReboot(t *testing.T) {
	run := RunResponse{
		RunID: "run-1",
		Steps: []Step{
			testScript("fail", "printf output; printf problem >&2; exit 7\n"),
			testScript("must-not-run", "exit 0\n"),
		},
		Completion: Completion{Action: CompletionReboot},
	}
	a, f := newTestAgent(t, false, run)
	if err := runIdle(t, a, f); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.results) != 1 {
		t.Fatalf("results = %d, want only failed step", len(f.results))
	}
	result := f.results[0]
	if result.State != StepFailed || result.ExitCode != 7 || result.Stdout != "output" || result.Stderr != "problem" {
		t.Fatalf("unexpected failure result: %+v", result)
	}
	stages := stageList(f)
	if got := stages[len(stages)-2:]; !reflect.DeepEqual(got, []Stage{StageFailed, StageIdle}) {
		t.Fatalf("final stages = %v", got)
	}
	for _, report := range f.statuses {
		if report.Stage == StageStepStarted && report.StepID == "must-not-run" {
			t.Fatal("second step started after failure")
		}
		if report.Stage == StageCompleted || report.Stage == StageRebooting {
			t.Fatalf("failure reached completion stage %s", report.Stage)
		}
	}
}

func TestAgentStepTimeoutIsReported(t *testing.T) {
	run := RunResponse{
		RunID:      "run-1",
		Steps:      []Step{testScript("slow", "sleep 5\n")},
		Completion: Completion{Action: CompletionReboot},
	}
	a, f := newTestAgent(t, false, run)
	a.cfg.StepTimeout = 20 * time.Millisecond
	started := time.Now()
	if err := runIdle(t, a, f); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
	if len(f.results) != 1 || f.results[0].State != StepTimeout {
		t.Fatalf("unexpected timeout result: %+v", f.results)
	}
}

func TestAgentPersistentConfigRebootsAfterAcknowledgements(t *testing.T) {
	run := RunResponse{
		RunID:      "run-reboot",
		Steps:      []Step{testScript("pass", "exit 0\n")},
		Completion: Completion{Action: CompletionReboot},
	}
	a, f := newTestAgent(t, true, run)
	rebooted := false
	synced := false
	a.sync = func() { synced = true }
	a.reboot = func() error {
		if len(f.results) != 1 || stageList(f)[len(f.statuses)-1] != StageRebooting {
			t.Error("reboot happened before result and rebooting acknowledgement")
		}
		rebooted = true
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !synced || !rebooted {
		t.Fatalf("synced = %v, rebooted = %v", synced, rebooted)
	}
	if f.metadataCalls != 0 {
		t.Fatalf("persistent config fetched metadata %d times", f.metadataCalls)
	}
	wantStages := []Stage{
		StageAgentStarted, StageNetworkReady, StageRunStarted, StageRunReceived,
		StageStepStarted, StageStepFinished, StageCompleted, StageRebooting,
	}
	if got := stageList(f); !reflect.DeepEqual(got, wantStages) {
		t.Fatalf("stages = %v, want %v", got, wantStages)
	}
}

func TestAgentRebootFailureBecomesIdle(t *testing.T) {
	run := RunResponse{RunID: "run-1", Completion: Completion{Action: CompletionReboot}}
	a, f := newTestAgent(t, true, run)
	a.reboot = func() error { return errors.New("permission denied") }
	if err := runIdle(t, a, f); err != nil {
		t.Fatalf("Run: %v", err)
	}
	stages := stageList(f)
	want := []Stage{StageAgentStarted, StageNetworkReady, StageRunStarted, StageRunReceived, StageCompleted, StageRebooting, StageFailed, StageIdle}
	if !reflect.DeepEqual(stages, want) {
		t.Fatalf("stages = %v, want %v", stages, want)
	}
}

func TestAgentRejectsRunForAnotherMachine(t *testing.T) {
	run := RunResponse{RunID: "run-1", Completion: Completion{Action: CompletionReboot}}
	a, f := newTestAgent(t, true, run)
	f.run.MachineID = "machine-2"
	if err := runIdle(t, a, f); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.results) != 0 {
		t.Fatalf("executed steps for wrong machine: %+v", f.results)
	}
	stages := stageList(f)
	if got := stages[len(stages)-2:]; !reflect.DeepEqual(got, []Stage{StageFailed, StageIdle}) {
		t.Fatalf("final stages = %v", got)
	}
}

func TestAgentReportsCancelledStepResult(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "step-started")
	run := RunResponse{
		RunID:      "run-cancel",
		Steps:      []Step{testScript("slow", "touch '"+marker+"' && sleep 30\n")},
		Completion: Completion{Action: CompletionIdle},
	}
	a, controller := newTestAgent(t, true, run)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		controller.mu.Lock()
		started := len(controller.statuses) > 0 && controller.statuses[len(controller.statuses)-1].Stage == StageStepStarted
		controller.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("step did not start")
		}
		time.Sleep(time.Millisecond)
	}
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("step process did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not stop after cancellation")
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if len(controller.results) != 1 {
		t.Fatalf("cancelled step results = %+v, want one result", controller.results)
	}
	if controller.results[0].StepID != "slow" || controller.results[0].State != StepFailed {
		t.Fatalf("cancelled step result = %+v", controller.results[0])
	}
}

func TestTailBufferRetainsLatestBytes(t *testing.T) {
	buffer := newTailBuffer(4)
	_, _ = buffer.Write([]byte("ab"))
	_, _ = buffer.Write([]byte("cd"))
	_, _ = buffer.Write([]byte("ef"))
	if got := buffer.String(); got != "cdef" {
		t.Fatalf("tail = %q, want cdef", got)
	}
	if !buffer.truncated {
		t.Fatal("buffer did not report truncation")
	}
	buffer = newTailBuffer(4)
	_, _ = buffer.Write([]byte("0123456789"))
	if got := buffer.String(); got != "6789" {
		t.Fatalf("large write tail = %q, want 6789", got)
	}
}

func TestStepExecutorReturnsCapturedOutput(t *testing.T) {
	step := testScript("output", "printf 01234567890123456789\n")
	response := RunResponse{RunID: "run-1", Steps: []Step{step}, Completion: Completion{Action: CompletionIdle}}
	executor := newStepExecutor(t.TempDir(), 8, time.Second)
	result := executor.execute(context.Background(), response, 0, step, "machine", "boot")
	if result.State != StepPassed || result.Stdout != "23456789" || !result.StdoutTruncated {
		t.Fatalf("unexpected output result: %+v", result)
	}
}

func TestValidateRunRejectsBadScriptDigest(t *testing.T) {
	step := testScript("bad", "exit 0\n")
	step.Script.SHA256 = strings.Repeat("0", 64)
	response := RunResponse{
		APIVersion: RunAPIVersion, RunID: "run-1", MachineID: "machine-1",
		Steps: []Step{step}, Completion: Completion{Action: CompletionIdle},
	}
	if err := validateRun(response, "machine-1"); err == nil {
		t.Fatal("expected digest validation error")
	}
}
