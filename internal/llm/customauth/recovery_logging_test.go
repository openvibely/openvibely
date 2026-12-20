package customauth

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

type diagnosticTransport func(*http.Request) (*http.Response, error)

func (f diagnosticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRefreshDiagnosticsExcludeCredentials(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	client := &http.Client{Transport: diagnosticTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"sensitive-response"}`)), Header: make(http.Header)}, nil
	})}
	cfg := Config{RefreshURL: "https://example.com/token?private=secret-query"}
	agent := models.LLMConfig{ID: "config-example", OAuthConnectionID: "connection-example", OAuthRefreshToken: "secret-refresh", OAuthClientSecret: "secret-client"}
	_, err := RefreshForConfig(context.Background(), client, cfg, agent, "test")
	if err == nil {
		t.Fatal("expected refresh failure")
	}
	text := output.String()
	for _, expected := range []string{"config=config-example", "connection=connection-example", "status=400", "outcome=invalid_grant"} {
		if !strings.Contains(text, expected) {
			t.Errorf("missing diagnostic %q: %s", expected, text)
		}
	}
	for _, secret := range []string{"secret-query", "secret-refresh", "secret-client", "sensitive-response", "https://example.com"} {
		if strings.Contains(text, secret) {
			t.Errorf("diagnostics leaked %q", secret)
		}
	}
}
