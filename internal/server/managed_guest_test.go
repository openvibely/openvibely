package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

// Tests opt in to guest setup individually, using a fake HTTP client.
func TestMain(m *testing.M) {
	if err := os.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "true"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

var errGuestTestClientRequired = errors.New("server tests must provide a fake GuestHTTPClient")

func init() {
	// Fail closed for any new startup test that forgets to inject the fake.
	// This override exists only in the test binary; it never opens a connection.
	defaultGuestHTTPClient = func() (*http.Client, error) {
		return nil, errGuestTestClientRequired
	}
}

type guestTestTransport func(*http.Request) (*http.Response, error)

func (f guestTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeGuestHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: guestTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		token := "ovg_" + strings.Repeat("t", 43)
		switch {
		case r.URL.String() == "https://openvibely.ai/inference/guest/token" && r.Method == http.MethodPost && r.Header.Get("Authorization") == "":
			body = fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":2592000}`, token)
		case r.URL.String() == "https://openvibely.ai/inference/v1/models" && r.Method == http.MethodGet && r.Header.Get("Authorization") == "Bearer "+token:
			body = `{"data":[{"id":"test-free-model","is_free":true,"supports_tools":true,"context_length":32768}]}`
		default:
			t.Errorf("unexpected guest request: %s %s", r.Method, r.URL)
			return nil, errors.New("unexpected guest request blocked")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func TestStart_RequiresFakeGuestClientInTests(t *testing.T) {
	t.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "false")
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	_, err := Start(context.Background(), &config.Config{})
	if !errors.Is(err, errGuestTestClientRequired) {
		t.Fatalf("expected missing test client error, got %v", err)
	}
}

func TestStart_GuestSetupUsesFakeService(t *testing.T) {
	t.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "false")
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	cfg := &config.Config{Mode: config.ModeServer, Port: "0", AppDataDir: filepath.Join(t.TempDir(), "appdata"), Environment: "test", UpdateServiceURL: mockUpdateServiceURL(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg.DatabaseDriver = teststores.Driver()
	// Hold issuance until Start returns, exercising setup that outlasts the
	// splash-screen wait without relying on machine speed.
	ready := make(chan struct{})
	client := fakeGuestHTTPClient(t)
	transport := client.Transport
	client.Transport = guestTestTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case <-ready:
			return transport.RoundTrip(r)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	inst, err := Start(ctx, cfg, Options{GuestHTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown()
	close(ready)
	backend := teststores.OpenBackend(t, cfg.DatabasePath, nil)
	defer backend.Close()
	waitCtx, stopWaiting := context.WithTimeout(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), 10*time.Second)
	defer stopWaiting()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		selected, err := backend.Stores().LLMConfigs.GetDefault(waitCtx)
		if err != nil {
			t.Fatalf("read guest setup state: %v", err)
		}
		if selected != nil && selected.Model == "test-free-model" && selected.OAuthAccessToken == "ovg_"+strings.Repeat("t", 43) {
			break
		}
		select {
		case <-ticker.C:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for the fake guest credential and default model to be saved")
		}
	}

}

// No client is supplied: the test-only factory would fail if startup tried
// to initialize guest networking despite the default test environment.
func TestStart_GuestSetupDisabled(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	cfg := &config.Config{Mode: config.ModeServer, Port: "0", AppDataDir: filepath.Join(t.TempDir(), "appdata"), Environment: "test", UpdateServiceURL: mockUpdateServiceURL(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inst, err := startTestServer(t, ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	inst.Shutdown()
	backend := teststores.OpenBackend(t, cfg.DatabasePath, nil)
	defer backend.Close()
	providers, err := backend.Stores().LLMConfigs.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || !providers[0].Builtin || providers[0].Guest {
		t.Fatalf("disabled guest setup must retain one non-guest built-in provider: %+v", providers)
	}
}

func assertBuiltinNonGuestProvider(t *testing.T, databasePath string) {
	t.Helper()
	backend := teststores.OpenBackend(t, databasePath, nil)
	defer backend.Close()
	repo := backend.Stores().LLMConfigs
	providers, err := repo.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || !providers[0].Builtin || providers[0].Guest {
		t.Fatalf("expected one permanent non-guest provider: %+v", providers)
	}
	if err := repo.DeleteProviderConnection(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), providers[0].ID); err == nil {
		t.Fatal("built-in provider was removable")
	}
}

func TestStart_WorkspaceProtectsBuiltinWithoutGuestSetup(t *testing.T) {
	t.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "false")
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "test-workspace-secret")
	cfg := &config.Config{Mode: config.ModeServer, Port: "0", AppDataDir: filepath.Join(t.TempDir(), "appdata"), Environment: "test", UpdateServiceURL: mockUpdateServiceURL(t)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inst, err := startTestServer(t, ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	inst.Shutdown()
	assertBuiltinNonGuestProvider(t, cfg.DatabasePath)
}
