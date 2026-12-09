package update

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPendingApprovalModelDiscoveryDoesNotAdvanceCompletion(t *testing.T) {
	f := &pendingApprovalE2E{}
	handler := f.modelHandler(t)
	discover := func() {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		var catalog struct {
			Data []struct{ ID string } `json:"data"`
		}
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("model discovery: status=%d headers=%v", response.Code, response.Header())
		}
		if err := json.Unmarshal(response.Body.Bytes(), &catalog); err != nil {
			t.Fatal(err)
		}
		if len(catalog.Data) != 1 || catalog.Data[0].ID != "fixture" {
			t.Fatalf("unexpected catalog: %s", response.Body.String())
		}
	}
	discover()
	if got := f.requests.Load(); got != 0 {
		t.Fatalf("discovery counted as completion: %d", got)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true}`)))
	if !strings.Contains(response.Body.String(), "call_update_wait") || f.requests.Load() != 1 {
		t.Fatalf("first completion did not request approval: %s", response.Body.String())
	}
	discover()
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true,"messages":[{"role":"tool","tool_call_id":"call_update_wait","content":"declined"}]}`)))
	if !strings.Contains(response.Body.String(), "UPDATE_APPROVAL_RESUMED") || f.requests.Load() != 2 {
		t.Fatalf("completion did not resume after discovery: %s", response.Body.String())
	}
}
