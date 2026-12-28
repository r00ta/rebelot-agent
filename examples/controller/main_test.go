package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/r00ta/rebelot-agent/api"
)

func request(t *testing.T, handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func TestRunIsServedToOneBootOnly(t *testing.T) {
	run, err := loadRun("../hello-run.json")
	if err != nil {
		t.Fatal(err)
	}
	handler := newController(run, "boot", "agent").handler()
	fetch := func(bootID string) api.RunResponse {
		response := request(t, handler, "GET", "/agent/v1/run?machine_id="+run.MachineID+"&boot_id="+bootID, "agent", "")
		var got api.RunResponse
		if err := json.Unmarshal(response.Body.Bytes(), &got); response.Code != http.StatusOK || err != nil {
			t.Fatalf("fetch run: HTTP %d, %v", response.Code, err)
		}
		return got
	}
	for range 2 { // a retry within the same boot returns the same run
		if got := fetch("first"); got.RunID != run.RunID || len(got.Steps) != len(run.Steps) {
			t.Fatalf("first boot received %+v", got)
		}
	}
	if got := fetch("second"); got.RunID == run.RunID || len(got.Steps) != 0 || got.Completion.Action != api.CompletionIdle {
		t.Fatalf("second boot received %+v, want an empty idle run", got)
	}
}

func TestTokensAreScoped(t *testing.T) {
	handler := newController(api.RunResponse{MachineID: "m"}, "boot", "agent").handler()
	for _, test := range []struct {
		method, path, token string
		want                int
	}{
		{"POST", "/agent/v1/metadata", "boot", http.StatusOK},
		{"POST", "/agent/v1/metadata", "agent", http.StatusUnauthorized},
		{"GET", "/agent/v1/run?machine_id=m&boot_id=b", "boot", http.StatusUnauthorized},
		{"GET", "/agent/v1/run?machine_id=other&boot_id=b", "agent", http.StatusBadRequest},
		{"POST", "/agent/v1/heartbeat", "agent", http.StatusNoContent},
		{"POST", "/agent/v1/heartbeat", "boot", http.StatusUnauthorized},
		{"POST", "/agent/v1/status", "wrong", http.StatusUnauthorized},
	} {
		if got := request(t, handler, test.method, test.path, test.token, "{}").Code; got != test.want {
			t.Errorf("%s %s with %q = %d, want %d", test.method, test.path, test.token, got, test.want)
		}
	}
}
