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

	"github.com/openvibely/openvibely/internal/config"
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
	inst, err := Start(ctx, cfg, Options{GuestHTTPClient: fakeGuestHTTPClient(t)})
	if err != nil {
		t.Fatal(err)
	}
	inst.Shutdown()
	backend := teststores.OpenBackend(t, cfg.DatabasePath, nil)
	defer backend.Close()
	selected, err := backend.Stores().LLMConfigs.GetDefault(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if selected == nil || selected.Model != "test-free-model" || selected.OAuthAccessToken != "ovg_"+strings.Repeat("t", 43) {
		t.Fatal("startup did not persist the fake guest credential and select its free model")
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
	providers, err := backend.Stores().LLMConfigs.ListProviderConnections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 0 {
		t.Fatalf("disabled guest setup created %d providers", len(providers))
	}
}
