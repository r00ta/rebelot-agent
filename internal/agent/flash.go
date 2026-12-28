package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const flashIncompleteMarker = ".rebelot-incomplete"

type flashSynchronizedWriter struct {
	mu     *sync.Mutex
	writer io.Writer
}

func (w flashSynchronizedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(p)
}

func (e *stepExecutor) executeFlash(ctx context.Context, step Step, stdout, stderr io.Writer) error {
	if step.Flash == nil {
		return errors.New("flash step has no flash configuration")
	}
	flash := step.Flash
	if err := e.requireMountpoint(flash.Target); err != nil {
		return fmt.Errorf("refuse flash target: %w", err)
	}
	marker := filepath.Join(flash.Target, flashIncompleteMarker)
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create flash incomplete marker: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close flash incomplete marker: %w", err)
	}

	expected, err := hex.DecodeString(flash.SHA256)
	if err != nil || len(expected) != sha256.Size {
		return fmt.Errorf("flash step has an invalid sha256 %q", flash.SHA256)
	}

	var attemptErrors []error
	for _, source := range flash.Sources {
		started, err := e.executeFlashSource(ctx, source, flash.Target, expected, stdout, stderr)
		if err == nil {
			syscall.Sync()
			if err := os.Remove(marker); err != nil {
				return fmt.Errorf("remove flash incomplete marker: %w", err)
			}
			return nil
		}
		attemptErrors = append(attemptErrors, fmt.Errorf("source %q: %w", source, err))
		// Once extraction starts, another source could leave a mixture of two
		// archives. Fail dirty instead; the controller must start a fresh apply.
		if started || ctx.Err() != nil {
			break
		}
	}
	if len(attemptErrors) == 0 {
		return errors.New("flash step has no sources")
	}
	return fmt.Errorf("flash extraction failed: %w", errors.Join(attemptErrors...))
}

func (e *stepExecutor) executeFlashSource(ctx context.Context, source, target string, expected []byte, stdout, stderr io.Writer) (bool, error) {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, source, nil)
	if err != nil {
		return false, fmt.Errorf("create request: %w", err)
	}
	if request.URL.Scheme != "http" && request.URL.Scheme != "https" {
		return false, fmt.Errorf("unsupported URL scheme %q", request.URL.Scheme)
	}
	response, err := e.http.Do(request)
	if err != nil {
		return false, fmt.Errorf("download: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("download returned HTTP %s", response.Status)
	}

	compressedReader, compressedWriter := io.Pipe()
	decompressedReader, decompressedWriter := io.Pipe()
	var outputMu sync.Mutex
	synchronizedStderr := flashSynchronizedWriter{mu: &outputMu, writer: stderr}

	type commandResult struct {
		name string
		err  error
	}
	commandResults := make(chan commandResult, 2)
	results := make(chan commandResult, 2)
	go func() {
		for range 2 {
			result := <-commandResults
			if result.err != nil {
				cancel()
			}
			results <- result
		}
	}()
	go func() {
		err := e.run(attemptCtx, commandSpec{
			name:   "zstd",
			args:   []string{"-d", "--stdout"},
			env:    baseEnvironment(),
			stdin:  compressedReader,
			stdout: decompressedWriter,
			stderr: synchronizedStderr,
		})
		_ = compressedReader.CloseWithError(err)
		_ = decompressedWriter.CloseWithError(err)
		commandResults <- commandResult{name: "zstd", err: err}
	}()
	go func() {
		err := e.run(attemptCtx, commandSpec{
			name: "tar",
			args: []string{
				"--xattrs", "--xattrs-include=*", "--acls", "--numeric-owner",
				"-xpf", "-",
			},
			dir:    target,
			env:    baseEnvironment(),
			stdin:  decompressedReader,
			stdout: stdout,
			stderr: synchronizedStderr,
		})
		_ = decompressedReader.CloseWithError(err)
		commandResults <- commandResult{name: "tar", err: err}
	}()

	e.progress.start(response.ContentLength)
	hash := sha256.New()
	body := &stallReader{reader: response.Body, timeout: e.downloadTimeout, cancel: cancel}
	_, copyErr := io.Copy(io.MultiWriter(hash, compressedWriter, e.progress), body)
	_ = compressedWriter.CloseWithError(copyErr)
	if copyErr != nil {
		cancel()
	}

	var commandErrors []error
	for range 2 {
		result := <-results
		if result.err != nil {
			commandErrors = append(commandErrors, fmt.Errorf("%s: %w", result.name, result.err))
		}
	}
	if copyErr != nil {
		commandErrors = append(commandErrors, fmt.Errorf("transfer compressed stream: %w", copyErr))
	}
	if len(commandErrors) != 0 {
		return true, errors.Join(commandErrors...)
	}
	actual := hash.Sum(nil)
	if !equalFlashDigest(actual, expected) {
		return true, fmt.Errorf("compressed stream sha256 mismatch: got %x, want %x", actual, expected)
	}
	return true, nil
}

// stallReader aborts a download when one read produces no data for timeout.
// Only the network read is timed, so a slow disk does not count as a stall.
type stallReader struct {
	reader  io.Reader
	timeout time.Duration
	cancel  context.CancelFunc
}

func (r *stallReader) Read(p []byte) (int, error) {
	if r.timeout <= 0 {
		return r.reader.Read(p)
	}
	timer := time.AfterFunc(r.timeout, r.cancel)
	n, err := r.reader.Read(p)
	if !timer.Stop() && err != nil {
		err = fmt.Errorf("no data received for %s: %w", r.timeout, err)
	}
	return n, err
}

func equalFlashDigest(actual, expected []byte) bool {
	if len(actual) != len(expected) {
		return false
	}
	var difference byte
	for i := range actual {
		difference |= actual[i] ^ expected[i]
	}
	return difference == 0
}
