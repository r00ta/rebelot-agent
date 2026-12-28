package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// runWithHeartbeats runs one script step to idle and returns the heartbeats.
func runWithHeartbeats(t *testing.T, respond func(http.ResponseWriter, *http.Request)) []Heartbeat {
	t.Helper()
	var mu sync.Mutex
	var beats []Heartbeat
	idleBeat := make(chan struct{})
	var once sync.Once
	run := RunResponse{
		APIVersion: RunAPIVersion, RunID: "run-1", MachineID: "m", Completion: Completion{Action: CompletionIdle},
		Steps: []Step{testScript("slow", "sleep 0.3")},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			var beat Heartbeat
			if err := json.Unmarshal(body, &beat); err != nil || r.Header.Get("Authorization") != "Bearer t" {
				t.Errorf("bad heartbeat %s: %v", body, err)
			}
			mu.Lock()
			beats = append(beats, beat)
			mu.Unlock()
			if beat.Stage == StageIdle {
				once.Do(func() { close(idleBeat) })
			}
			respond(w, r)
		case strings.HasSuffix(r.URL.Path, "/run"):
			_ = json.NewEncoder(w).Encode(run)
		}
	}))
	defer server.Close()
	a, err := New(Config{
		Controller: server.URL, MachineID: "m", AgentToken: "t", WorkDir: t.TempDir(),
		RequestTimeout: 100 * time.Millisecond, HeartbeatInterval: 20 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-idleBeat:
	case <-time.After(10 * time.Second):
		t.Error("no heartbeat while idle")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return beats
}

func TestHeartbeatsDescribeCurrentStep(t *testing.T) {
	during := 0
	for _, beat := range runWithHeartbeats(t, func(http.ResponseWriter, *http.Request) {}) {
		if beat.MachineID != "m" || beat.OccurredAt.IsZero() {
			t.Fatalf("heartbeat lacks identity: %+v", beat)
		}
		if (beat.StepID != "") != (beat.StepStartedAt != nil) || (beat.Stage == StageIdle && beat.StepID != "") {
			t.Fatalf("inconsistent step fields: %+v", beat)
		}
		if beat.StepID == "slow" && beat.RunID == "run-1" && beat.Stage == StageStepStarted {
			during++
		}
	}
	if during < 2 {
		t.Fatalf("heartbeats during the step = %d, want several", during)
	}
}

func TestHeartbeatFailuresDoNotAffectRun(t *testing.T) {
	for name, respond := range map[string]func(http.ResponseWriter, *http.Request){
		"unsupported":  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"unauthorized": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"hanging":      func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) { runWithHeartbeats(t, respond) })
	}
}

func TestStepProgress(t *testing.T) {
	var state activity
	state.record(StatusReport{Stage: StageStepStarted, RunID: "r", StepID: "flash"})
	state.progress.start(10)
	_, _ = state.progress.Write([]byte("abcd"))
	if beat := state.heartbeat(); beat.BytesDone != 4 || beat.BytesTotal != 10 {
		t.Fatalf("progress = %d/%d, want 4/10", beat.BytesDone, beat.BytesTotal)
	}
	state.record(StatusReport{Stage: StageStepFinished, RunID: "r", StepID: "flash"})
	if beat := state.heartbeat(); beat.StepID != "" || beat.BytesDone != 0 {
		t.Fatalf("finished step still reported: %+v", beat)
	}
}
