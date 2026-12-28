// Command controller is a minimal example controller for one machine. It is
// for trying the agent and is not suitable for production: it speaks plain
// HTTP and keeps all state in memory.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/r00ta/rebelot-agent/api"
)

const maxRequestBytes = 1 << 20

type controller struct {
	run            api.RunResponse
	bootstrapToken string
	agentToken     string

	mu     sync.Mutex
	bootID string // the only boot that may receive run
}

func newController(run api.RunResponse, bootstrapToken, agentToken string) *controller {
	return &controller{run: run, bootstrapToken: bootstrapToken, agentToken: agentToken}
}

func (c *controller) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/v1/status", c.status)
	mux.HandleFunc("POST /agent/v1/heartbeat", c.heartbeat)
	mux.HandleFunc("POST /agent/v1/metadata", c.metadata)
	mux.HandleFunc("GET /agent/v1/run", c.getRun)
	mux.HandleFunc("POST /agent/v1/steps/{id}/result", c.result)
	return mux
}

func authorized(w http.ResponseWriter, r *http.Request, tokens ...string) bool {
	for _, token := range tokens {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1 {
			return true
		}
	}
	http.Error(w, "invalid token", http.StatusUnauthorized)
	return false
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(value); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return false
	}
	return true
}

func reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write response: %v", err)
	}
}

func (c *controller) status(w http.ResponseWriter, r *http.Request) {
	var report api.StatusReport
	if !authorized(w, r, c.bootstrapToken, c.agentToken) || !decode(w, r, &report) {
		return
	}
	log.Printf("stage=%s step=%q message=%q", report.Stage, report.StepID, report.Message)
	w.WriteHeader(http.StatusNoContent)
}

func (c *controller) heartbeat(w http.ResponseWriter, r *http.Request) {
	var beat api.Heartbeat
	if !authorized(w, r, c.agentToken) || !decode(w, r, &beat) {
		return
	}
	log.Printf("alive stage=%s step=%q bytes=%d/%d", beat.Stage, beat.StepID, beat.BytesDone, beat.BytesTotal)
	w.WriteHeader(http.StatusNoContent)
}

func (c *controller) metadata(w http.ResponseWriter, r *http.Request) {
	var request api.MetadataRequest
	if !authorized(w, r, c.bootstrapToken) || !decode(w, r, &request) {
		return
	}
	log.Printf("machine hostname=%q macs=%q", request.Hostname, request.MACAddresses)
	reply(w, api.MetadataResponse{MachineID: c.run.MachineID, AgentToken: c.agentToken})
}

// getRun gives the configured run to the first boot that asks for it. The agent
// installed by that run asks again after rebooting; any other boot receives an
// empty run, so that a machine is never wiped twice by the same intent.
func (c *controller) getRun(w http.ResponseWriter, r *http.Request) {
	if !authorized(w, r, c.agentToken) {
		return
	}
	bootID := r.URL.Query().Get("boot_id")
	if bootID == "" || r.URL.Query().Get("machine_id") != c.run.MachineID {
		http.Error(w, "unknown machine or missing boot_id", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	if c.bootID == "" {
		c.bootID = bootID
	}
	first := c.bootID == bootID
	c.mu.Unlock()
	if first {
		reply(w, c.run)
		return
	}
	reply(w, api.RunResponse{
		APIVersion: api.RunAPIVersion,
		RunID:      "idle-" + bootID,
		MachineID:  c.run.MachineID,
		Steps:      []api.Step{},
		Completion: api.Completion{Action: api.CompletionIdle},
	})
}

func (c *controller) result(w http.ResponseWriter, r *http.Request) {
	var result api.StepResult
	if !authorized(w, r, c.agentToken) || !decode(w, r, &result) {
		return
	}
	if result.StepID != r.PathValue("id") || result.MachineID != c.run.MachineID {
		http.Error(w, "result does not match this run", http.StatusBadRequest)
		return
	}
	log.Printf("result step=%q state=%s exit=%d error=%q\nstdout: %s\nstderr: %s",
		result.StepID, result.State, result.ExitCode, result.Error, result.Stdout, result.Stderr)
	w.WriteHeader(http.StatusNoContent)
}

func loadRun(path string) (api.RunResponse, error) {
	var run api.RunResponse
	file, err := os.Open(path)
	if err != nil {
		return run, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&run); err != nil {
		return run, fmt.Errorf("parse %s: %w", path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return run, fmt.Errorf("parse %s: unexpected data after the run", path)
	}
	if run.MachineID == "" {
		return run, fmt.Errorf("%s has no machine_id", path)
	}
	return run, nil
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to listen on")
	runPath := flag.String("run", "examples/hello-run.json", "run to serve, as specified in RUN_SPEC.md")
	bootstrap := flag.String("bootstrap-token", "", "bootstrap token (default: random)")
	flag.Parse()

	run, err := loadRun(*runPath)
	if err != nil {
		log.Fatal(err)
	}
	if *bootstrap == "" {
		*bootstrap = rand.Text()
	}
	server := &http.Server{
		Addr:              *listen,
		Handler:           newController(run, *bootstrap, rand.Text()).handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("serving run %q on http://%s; bootstrap token: %s", run.RunID, *listen, *bootstrap)
	log.Fatal(server.ListenAndServe())
}
