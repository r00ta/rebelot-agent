package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 16 << 20

type controllerClient struct {
	baseURL string
	http    *http.Client
}

func newControllerClient(baseURL string, timeout time.Duration) *controllerClient {
	return &controllerClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: timeout},
	}
}

// HTTPError describes a non-2xx controller response.
type HTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("controller %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("controller %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

func (e *HTTPError) temporary() bool {
	return e.StatusCode == http.StatusRequestTimeout || e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// responseError is a complete response that the agent cannot accept. Asking
// again would return the same content, so it is not retried.
type responseError struct{ err error }

func (e *responseError) Error() string { return e.err.Error() }
func (e *responseError) Unwrap() error { return e.err }

func (c *controllerClient) doJSON(ctx context.Context, method, path, token string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode controller request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("create controller request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("controller %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4097))
		if len(data) > 4096 {
			data = append(data[:4096], "..."...)
		}
		return &HTTPError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(data))}
	}
	if output == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read controller response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return &responseError{fmt.Errorf("controller response exceeds %d bytes", maxResponseBytes)}
	}
	if raw, ok := output.(*json.RawMessage); ok {
		*raw = data
		return nil
	}
	if err := json.Unmarshal(data, output); err != nil {
		return &responseError{fmt.Errorf("decode controller response: %w", err)}
	}
	return nil
}

func (c *controllerClient) metadata(ctx context.Context, token string, input MetadataRequest) (MetadataResponse, error) {
	var output MetadataResponse
	err := c.doJSON(ctx, http.MethodPost, "/agent/v1/metadata", token, input, &output)
	return output, err
}

func (c *controllerClient) status(ctx context.Context, token string, report StatusReport) error {
	return c.doJSON(ctx, http.MethodPost, "/agent/v1/status", token, report, nil)
}

func (c *controllerClient) heartbeat(ctx context.Context, token string, beat Heartbeat) error {
	return c.doJSON(ctx, http.MethodPost, "/agent/v1/heartbeat", token, beat, nil)
}

func (c *controllerClient) run(ctx context.Context, token, machineID, bootID string) (RunResponse, error) {
	query := url.Values{"machine_id": {machineID}, "boot_id": {bootID}}
	var data json.RawMessage
	if err := c.doJSON(ctx, http.MethodGet, "/agent/v1/run?"+query.Encode(), token, nil, &data); err != nil {
		return RunResponse{}, err
	}
	run, err := decodeRun(data)
	if err != nil {
		return RunResponse{}, &responseError{fmt.Errorf("decode run: %w", err)}
	}
	return run, nil
}

// decodeRun rejects unknown fields: silently ignoring a misspelled optional
// safety field, such as a disk identity, could destroy the wrong disk.
func decodeRun(data []byte) (RunResponse, error) {
	var run RunResponse
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&run); err != nil {
		return RunResponse{}, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return RunResponse{}, errors.New("unexpected data after the run")
	}
	return run, nil
}

func (c *controllerClient) result(ctx context.Context, token, stepID string, result StepResult) error {
	return c.doJSON(ctx, http.MethodPost, "/agent/v1/steps/"+url.PathEscape(stepID)+"/result", token, result, nil)
}
