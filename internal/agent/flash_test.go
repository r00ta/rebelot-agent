package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type flashTestFile struct {
	name string
	data []byte
}

func flashTestRequireBinaries(t *testing.T) {
	t.Helper()
	for _, binary := range []string{"zstd", "tar"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s is not installed", binary)
		}
	}
}

func flashTestCompressedArchive(t *testing.T, files []flashTestFile) []byte {
	t.Helper()
	flashTestRequireBinaries(t)
	var uncompressed bytes.Buffer
	writer := tar.NewWriter(&uncompressed)
	for _, file := range files {
		if err := writer.WriteHeader(&tar.Header{
			Name: file.name,
			Mode: 0o640,
			Size: int64(len(file.data)),
		}); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := writer.Write(file.data); err != nil {
			t.Fatalf("write tar content: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close tar archive: %v", err)
	}
	command := exec.Command("zstd", "-q", "--stdout")
	command.Stdin = bytes.NewReader(uncompressed.Bytes())
	compressed, err := command.Output()
	if err != nil {
		t.Fatalf("compress test archive: %v", err)
	}
	return compressed
}

func flashTestDigest(archive []byte) string {
	digest := sha256.Sum256(archive)
	return hex.EncodeToString(digest[:])
}

func flashTestExecutor(t *testing.T) *stepExecutor {
	t.Helper()
	flashTestRequireBinaries(t)
	return newStepExecutor(t.TempDir(), 4096, time.Minute)
}

func flashTestMountInfoPath(t *testing.T, target string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	content := "0 0 0:1 / / rw,relatime - tmpfs tmpfs rw\n" +
		"36 25 8:0 / " + target + " rw,relatime shared:1 - ext4 /dev/test rw\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write test mountinfo: %v", err)
	}
	return path
}

func flashTestMountInfo(t *testing.T, executor *stepExecutor, target string) {
	t.Helper()
	executor.mountInfoPath = flashTestMountInfoPath(t, target)
}

func flashTestStep(target, digest string, sources ...string) Step {
	return Step{Kind: StepKindFlash, Flash: &FlashStep{
		Sources: sources,
		SHA256:  digest,
		Target:  target,
	}}
}

func TestAgentRunExecutesFlashStep(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{{name: "etc/os-release", data: []byte("ID=smoke\n")}})
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer imageServer.Close()
	target := t.TempDir()
	run := RunResponse{
		RunID: "flash-run",
		Steps: []Step{{
			ID: "write-rootfs", Kind: StepKindFlash,
			Flash: &FlashStep{Sources: []string{imageServer.URL}, SHA256: flashTestDigest(archive), Target: target},
		}},
		Completion: Completion{Action: CompletionIdle},
	}
	a, controller := newTestAgent(t, false, run)
	a.mountInfoPath = flashTestMountInfoPath(t, target)
	configPath := filepath.Join(target, "etc", "rebelot", "agent.json")
	wantConfig, err := json.Marshal(FileConfig{
		Controller: a.cfg.Controller,
		MachineID:  controller.machineID,
		AgentToken: controller.agentToken,
	})
	if err != nil {
		t.Fatalf("encode expected config: %v", err)
	}
	controller.onCompleted = func() {
		got, err := os.ReadFile(configPath)
		if err != nil {
			t.Errorf("installed config missing when completed was reported: %v", err)
			return
		}
		if !bytes.Equal(got, wantConfig) {
			t.Error("installed config differs from the exact expected JSON")
		}
		info, err := os.Lstat(configPath)
		if err != nil {
			t.Errorf("stat installed config when completed was reported: %v", err)
			return
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Errorf("installed config mode = %v, want regular file mode 0600", info.Mode())
		}
	}
	if err := runIdle(t, a, controller); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(controller.results) != 1 || controller.results[0].State != StepPassed || controller.results[0].Kind != StepKindFlash {
		t.Fatalf("flash result = %+v", controller.results)
	}
	content, err := os.ReadFile(filepath.Join(target, "etc/os-release"))
	if err != nil || string(content) != "ID=smoke\n" {
		t.Fatalf("agent-extracted os-release = %q, error = %v", content, err)
	}
	if controller.metadataCalls != 1 {
		t.Fatalf("metadata calls = %d, want bootstrap token exchange", controller.metadataCalls)
	}
}

func TestAgentConfigPersistenceFailurePreventsCompletion(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{{name: "etc/rebelot", data: []byte("not a directory")}})
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer imageServer.Close()
	target := t.TempDir()
	run := RunResponse{
		RunID: "config-failure-run",
		Steps: []Step{{
			ID: "write-rootfs", Kind: StepKindFlash,
			Flash: &FlashStep{Sources: []string{imageServer.URL}, SHA256: flashTestDigest(archive), Target: target},
		}},
		Completion: Completion{Action: CompletionIdle},
	}
	a, controller := newTestAgent(t, true, run)
	a.mountInfoPath = flashTestMountInfoPath(t, target)
	controller.onCompleted = func() { t.Error("run reported completed despite config persistence failure") }
	if err := runIdle(t, a, controller); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := stageList(controller); len(got) < 2 || got[len(got)-2] != StageFailed || got[len(got)-1] != StageIdle {
		t.Fatalf("final stages = %v, want failed then idle", got)
	}
	if _, err := os.Stat(filepath.Join(target, "etc", "rebelot", "agent.json")); err == nil {
		t.Fatal("installed config unexpectedly exists below non-directory parent")
	}
}

func TestAgentFailedFlashDoesNotPersistConfig(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{{name: "etc/os-release", data: []byte("ID=partial\n")}})
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer imageServer.Close()
	target := t.TempDir()
	run := RunResponse{
		RunID: "failed-flash-run",
		Steps: []Step{{
			ID: "write-rootfs", Kind: StepKindFlash,
			Flash: &FlashStep{Sources: []string{imageServer.URL}, SHA256: strings.Repeat("0", 64), Target: target},
		}},
		Completion: Completion{Action: CompletionReboot},
	}
	a, controller := newTestAgent(t, true, run)
	a.mountInfoPath = flashTestMountInfoPath(t, target)
	controller.onCompleted = func() { t.Error("failed flash run reported completed") }
	if err := runIdle(t, a, controller); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(controller.results) != 1 || controller.results[0].State != StepFailed {
		t.Fatalf("flash result = %+v, want failed", controller.results)
	}
	if _, err := os.Stat(filepath.Join(target, "etc", "rebelot", "agent.json")); err == nil {
		t.Fatal("failed partial flash persisted agent config")
	}
	if _, err := os.Stat(filepath.Join(target, flashIncompleteMarker)); err != nil {
		t.Fatalf("failed flash did not leave incomplete marker: %v", err)
	}
	if got := stageList(controller); len(got) < 2 || got[len(got)-2] != StageFailed || got[len(got)-1] != StageIdle {
		t.Fatalf("final stages = %v, want failed then idle", got)
	}
}

func TestAgentLaterStepFailureDoesNotPersistConfig(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{{name: "etc/os-release", data: []byte("ID=smoke\n")}})
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer imageServer.Close()
	target := t.TempDir()
	run := RunResponse{
		RunID: "later-step-failure-run",
		Steps: []Step{
			{
				ID: "write-rootfs", Kind: StepKindFlash,
				Flash: &FlashStep{Sources: []string{imageServer.URL}, SHA256: flashTestDigest(archive), Target: target},
			},
			testScript("fail-after-flash", "exit 3\n"),
		},
		Completion: Completion{Action: CompletionReboot},
	}
	a, controller := newTestAgent(t, true, run)
	a.mountInfoPath = flashTestMountInfoPath(t, target)
	controller.onCompleted = func() { t.Error("failed run reported completed") }
	if err := runIdle(t, a, controller); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(controller.results) != 2 || controller.results[0].State != StepPassed || controller.results[1].State != StepFailed {
		t.Fatalf("step results = %+v, want successful flash then failed script", controller.results)
	}
	if _, err := os.Stat(filepath.Join(target, "etc", "rebelot", "agent.json")); err == nil {
		t.Fatal("failed run persisted config after successful flash")
	}
	if got := stageList(controller); len(got) < 2 || got[len(got)-2] != StageFailed || got[len(got)-1] != StageIdle {
		t.Fatalf("final stages = %v, want failed then idle", got)
	}
}

func TestExecuteFlashRefusesUnmountedTarget(t *testing.T) {
	flashTestRequireBinaries(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	executor.mountInfoPath = flashTestMountInfoPath(t, t.TempDir())
	target := t.TempDir()
	err := executor.executeFlash(context.Background(), flashTestStep(
		target, strings.Repeat("00", sha256.Size), server.URL,
	), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "distinct whole-filesystem") {
		t.Fatalf("unmounted target error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatal("image downloaded before staging mount validation")
	}
	if _, statErr := os.Stat(filepath.Join(target, flashIncompleteMarker)); !os.IsNotExist(statErr) {
		t.Fatalf("marker created for invalid target: %v", statErr)
	}
}

func TestExecuteFlashStreamsAndExtracts(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{
		{name: "etc/example.conf", data: []byte("streamed root filesystem\n")},
		{name: "empty", data: nil},
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zstd")
		_, _ = w.Write(archive)
	}))
	defer server.Close()

	target := t.TempDir()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	var stderr bytes.Buffer
	if err := executor.executeFlash(context.Background(), flashTestStep(
		target, flashTestDigest(archive), server.URL,
	), io.Discard, &stderr); err != nil {
		t.Fatalf("execute flash: %v; stderr: %s", err, stderr.String())
	}
	content, err := os.ReadFile(filepath.Join(target, "etc/example.conf"))
	if err != nil {
		t.Fatalf("read extracted file: %v", err)
	}
	if got, want := string(content), "streamed root filesystem\n"; got != want {
		t.Fatalf("extracted content = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(target, flashIncompleteMarker)); !os.IsNotExist(err) {
		t.Fatalf("incomplete marker still exists or stat failed: %v", err)
	}
}

func TestExecuteFlashBadDigestLeavesMarkerWithoutRetrying(t *testing.T) {
	badArchive := flashTestCompressedArchive(t, []flashTestFile{{name: "bad", data: []byte("bad")}})
	goodArchive := flashTestCompressedArchive(t, []flashTestFile{{name: "good", data: []byte("good")}})
	var badRequests atomic.Int32
	var goodRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			badRequests.Add(1)
			_, _ = w.Write(badArchive)
		case "/good":
			goodRequests.Add(1)
			_, _ = w.Write(goodArchive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	target := t.TempDir()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	err := executor.executeFlash(context.Background(), flashTestStep(
		target, flashTestDigest(goodArchive), server.URL+"/bad", server.URL+"/good",
	), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("bad digest error = %v, want sha256 mismatch", err)
	}
	if got := badRequests.Load(); got != 1 {
		t.Fatalf("bad source requests = %d, want 1", got)
	}
	if got := goodRequests.Load(); got != 0 {
		t.Fatalf("good source requests = %d, want no retry after extraction", got)
	}
	if _, statErr := os.Stat(filepath.Join(target, flashIncompleteMarker)); statErr != nil {
		t.Fatalf("bad digest did not leave incomplete marker: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(target, "good")); !os.IsNotExist(statErr) {
		t.Fatalf("good source was unexpectedly extracted: %v", statErr)
	}
}

func TestExecuteFlashFallsBackBeforeExtraction(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{{name: "root", data: []byte("good")}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	target := t.TempDir()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	if err := executor.executeFlash(context.Background(), flashTestStep(
		target, flashTestDigest(archive), server.URL+"/missing", server.URL+"/image",
	), io.Discard, io.Discard); err != nil {
		t.Fatalf("fallback before extraction: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(target, "root"))
	if err != nil || string(content) != "good" {
		t.Fatalf("fallback content = %q, error = %v", content, err)
	}
}

func TestExecuteFlashHTTPFailuresExhaustSources(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	target := t.TempDir()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	err := executor.executeFlash(context.Background(), flashTestStep(
		target, strings.Repeat("00", sha256.Size), server.URL+"/unavailable", server.URL+"/missing",
	), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("execute flash succeeded after HTTP failures")
	}
	if !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("error does not include each HTTP failure: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("HTTP requests = %d, want 2", got)
	}
	if _, statErr := os.Stat(filepath.Join(target, flashIncompleteMarker)); statErr != nil {
		t.Fatalf("HTTP failures did not leave incomplete marker: %v", statErr)
	}
}

func TestExecuteFlashDoesNotStageFullArchive(t *testing.T) {
	first := make([]byte, 512*1024)
	state := uint32(1)
	for i := range first {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		first[i] = byte(state)
	}
	archive := flashTestCompressedArchive(t, []flashTestFile{
		{name: "first", data: first},
		{name: "last", data: []byte("written after the first file")},
	})
	if len(archive) <= 64*1024 {
		t.Fatalf("test archive compressed too small to stream: %d bytes", len(archive))
	}
	target := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "response flushing unsupported", http.StatusInternalServerError)
			return
		}
		firstChunk := len(archive) / 2
		if _, err := w.Write(archive[:firstChunk]); err != nil {
			return
		}
		flusher.Flush()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			info, err := os.Stat(filepath.Join(target, "first"))
			if err == nil && info.Size() > 0 {
				_, _ = w.Write(archive[firstChunk:])
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		http.Error(w, "archive was staged instead of streamed", http.StatusInternalServerError)
	}))
	defer server.Close()

	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	result := make(chan error, 1)
	go func() {
		result <- executor.executeFlash(context.Background(), flashTestStep(
			target, flashTestDigest(archive), server.URL,
		), io.Discard, io.Discard)
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("streaming execute flash: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("streaming execute flash timed out")
	}
	content, err := os.ReadFile(filepath.Join(target, "last"))
	if err != nil || string(content) != "written after the first file" {
		t.Fatalf("last streamed file: content %q, error %v", content, err)
	}
}

func TestExecuteFlashCancellationTerminatesPipeline(t *testing.T) {
	archive := flashTestCompressedArchive(t, []flashTestFile{{name: "file", data: []byte("content")}})
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive[:1])
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	target := t.TempDir()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- executor.executeFlash(ctx, flashTestStep(
			target, flashTestDigest(archive), server.URL,
		), io.Discard, io.Discard)
	}()
	<-started
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("cancelled execute flash succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled execute flash did not terminate")
	}
	if _, statErr := os.Stat(filepath.Join(target, flashIncompleteMarker)); statErr != nil {
		t.Fatalf("cancellation did not leave incomplete marker: %v", statErr)
	}
}

func TestExecuteFlashFailureIncludesPipelineCommand(t *testing.T) {
	flashTestRequireBinaries(t)
	invalid := []byte("not a zstd archive")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(invalid)
	}))
	defer server.Close()
	target := t.TempDir()
	executor := flashTestExecutor(t)
	executor.http = server.Client()
	flashTestMountInfo(t, executor, target)
	var stderr bytes.Buffer
	err := executor.executeFlash(context.Background(), flashTestStep(
		target, flashTestDigest(invalid), server.URL,
	), io.Discard, &stderr)
	if err == nil || !strings.Contains(err.Error(), "zstd") {
		t.Fatalf("invalid compressed stream error = %v, stderr %s", err, stderr.String())
	}
	if _, statErr := os.Stat(filepath.Join(target, flashIncompleteMarker)); statErr != nil {
		t.Fatalf("pipeline failure did not leave incomplete marker: %v", statErr)
	}
}
