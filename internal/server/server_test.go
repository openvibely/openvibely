package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/update"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
)

type updateStarterProbe struct {
	recovery, checks int
}

func (p *updateStarterProbe) StartRecovery(context.Context) { p.recovery++ }
func (p *updateStarterProbe) StartChecks(context.Context)   { p.checks++ }

func mockUpdateServiceURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/updates/check" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"schema_version":1,"update_available":false}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestLogStartupOAuthWarningsPreservesWarningMatrix(t *testing.T) {
	cases := []struct {
		name     string
		baseURL  string
		presence persistence.OAuthProviderPresence
		env      map[string]string
		want     []string
		deny     []string
	}{
		{
			name:     "no OAuth models with missing APP_BASE_URL",
			presence: persistence.OAuthProviderPresence{},
			deny:     []string{"APP_BASE_URL is not set", "ANTHROPIC_OAUTH_CLIENT_ID", "OPENAI_OAUTH_CLIENT_ID", "app base url configured"},
		},
		{
			name:     "OpenAI-compatible OAuth only",
			baseURL:  "https://app.example.com",
			presence: persistence.OAuthProviderPresence{AnyOAuth: true},
			want:     []string{"app base url configured for OAuth callbacks: https://app.example.com"},
			deny:     []string{"ANTHROPIC_OAUTH_CLIENT_ID", "OPENAI_OAUTH_CLIENT_ID", "APP_BASE_URL is not set"},
		},
		{
			name:     "Anthropic OAuth without client id",
			baseURL:  "https://app.example.com",
			presence: persistence.OAuthProviderPresence{AnyOAuth: true, AnthropicOAuth: true},
			want:     []string{"app base url configured for OAuth callbacks: https://app.example.com", "warning: ANTHROPIC_OAUTH_CLIENT_ID not set"},
			deny:     []string{"OPENAI_OAUTH_CLIENT_ID not set", "APP_BASE_URL is not set"},
		},
		{
			name:     "OpenAI OAuth without client id",
			baseURL:  "https://app.example.com",
			presence: persistence.OAuthProviderPresence{AnyOAuth: true, OpenAIOAuth: true},
			want:     []string{"app base url configured for OAuth callbacks: https://app.example.com", "warning: OPENAI_OAUTH_CLIENT_ID not set"},
			deny:     []string{"ANTHROPIC_OAUTH_CLIENT_ID not set", "APP_BASE_URL is not set"},
		},
		{
			name:     "missing APP_BASE_URL with OAuth provider",
			presence: persistence.OAuthProviderPresence{AnyOAuth: true, AnthropicOAuth: true, OpenAIOAuth: true},
			want:     []string{"warning: APP_BASE_URL is not set while OAuth models are configured"},
			deny:     []string{"app base url configured", "ANTHROPIC_OAUTH_CLIENT_ID", "OPENAI_OAUTH_CLIENT_ID"},
		},
		{
			name:     "provider client ids suppress warnings",
			baseURL:  "https://app.example.com",
			presence: persistence.OAuthProviderPresence{AnyOAuth: true, AnthropicOAuth: true, OpenAIOAuth: true},
			env:      map[string]string{"ANTHROPIC_OAUTH_CLIENT_ID": "anthropic-client", "OPENAI_OAUTH_CLIENT_ID": "openai-client"},
			want:     []string{"app base url configured for OAuth callbacks: https://app.example.com"},
			deny:     []string{"ANTHROPIC_OAUTH_CLIENT_ID not set", "OPENAI_OAUTH_CLIENT_ID not set", "APP_BASE_URL is not set"},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			originalWriter := log.Writer()
			originalFlags := log.Flags()
			log.SetOutput(&output)
			log.SetFlags(0)
			t.Cleanup(func() {
				log.SetOutput(originalWriter)
				log.SetFlags(originalFlags)
			})
			getenv := func(key string) string { return tt.env[key] }

			logStartupOAuthWarnings(tt.baseURL, tt.presence, getenv)
			logged := output.String()
			for _, want := range tt.want {
				if !strings.Contains(logged, want) {
					t.Fatalf("log output missing %q: %s", want, logged)
				}
			}
			for _, denied := range tt.deny {
				if strings.Contains(logged, denied) {
					t.Fatalf("log output included %q: %s", denied, logged)
				}
			}
		})
	}
}

func TestMCPStartupAlert(t *testing.T) {
	env := teststores.New(t)
	projects := authz.NewProjectStore(env.Projects, &authz.Authorizer{Store: env.ProjectAccess})
	bc := events.NewBroadcaster()
	sub, err := bc.SubscribeProject("default")
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Unsubscribe(sub)
	alerts := service.NewAlertService(env.Alerts, bc)
	failure := errors.New("plugin server failed to start")
	createMCPStartupAlert(projects, alerts, failure)

	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	rows, err := alerts.ListByProject(owner, "default", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Title != "Plugin MCP startup warning" || rows[0].Message != failure.Error() {
		t.Fatalf("expected one startup warning, got %+v", rows)
	}
	select {
	case ev := <-sub:
		if ev.Type != events.AlertCreated || ev.AlertID != rows[0].ID {
			t.Fatalf("unexpected alert event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing startup alert event")
	}
}

func TestUpdateDrainCountsQueuedWorkAcrossOrganizations(t *testing.T) {
	stores := teststores.New(t)
	if err := stores.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID); err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{models.DefaultOrgID, "second"} {
		ctx := persistence.WithMaintenanceOrg(t.Context(), org)
		project := &models.Project{Name: org}
		if err := stores.Projects.Create(ctx, project); err != nil {
			t.Fatal(err)
		}
		task := &models.Task{ProjectID: project.ID, Title: "Waiting", Category: models.CategoryActive, Status: models.StatusQueued}
		if err := stores.Tasks.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	drain := newUpdateDrain(update.NewWorkTracker(), stores.Workers)
	if got := drain.Status().QueuedTotal; got != 2 {
		t.Fatalf("queued total = %d, want 2", got)
	}
}

func TestStartUpdateCoordinatorAlwaysRunsRecoveryAndChecks(t *testing.T) {
	probe := &updateStarterProbe{}
	startUpdateCoordinator(context.Background(), probe)
	if probe.recovery != 1 || probe.checks != 1 {
		t.Fatalf("recovery=%d checks=%d", probe.recovery, probe.checks)
	}
}

func TestDesktopUpdateProtectedPathsIncludeIndependentStorageOverrides(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OPENVIBELY_DESKTOP_CONFIG_FILE", filepath.Join(root, "config", "config.env"))
	t.Setenv("OPENVIBELY_PLUGIN_ROOT", filepath.Join(root, "plugins"))
	cfg := &config.Config{
		Mode:                config.ModeDesktop,
		AppDataDir:          filepath.Join(root, "app-data"),
		DatabasePath:        filepath.Join(root, "database", "openvibely.db"),
		ProjectRepoRoot:     filepath.Join(root, "projects"),
		UpdatePublicKeyFile: filepath.Join(root, "trust", "keys.json"),
	}
	paths, err := desktopUpdateProtectedPaths(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		cfg.AppDataDir,
		cfg.DatabasePath,
		cfg.ProjectRepoRoot,
		config.DesktopConfigFilePath(),
		os.Getenv("OPENVIBELY_PLUGIN_ROOT"),
		cfg.UpdatePublicKeyFile,
	} {
		expected, err = filepath.Abs(expected)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, path := range paths {
			if path == expected {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("protected paths %#v omit %q", paths, expected)
		}
	}
}

func TestRequestLoggerFailuresAndSlowResponses(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		contentType        string
		status             int
		latency            time.Duration
		err                error
		wantLog            bool
	}{
		{"fast poll", "GET", "/tasks/abc/detail-status", "", 200, time.Millisecond, nil, false},
		{"slow poll", "GET", "/tasks/abc/detail-status", "", 200, time.Second, nil, true},
		{"missing task", "GET", "/tasks/abc/detail-status", "", 404, time.Millisecond, nil, true},
		{"server failure", "GET", "/tasks/abc/detail-status", "", 500, time.Millisecond, nil, true},
		{"handler error", "GET", "/tasks/abc/detail-status", "", 200, time.Millisecond, errors.New("failed"), true},
		{"other endpoint", "GET", "/tasks/abc", "", 200, time.Millisecond, nil, false},
		{"other method", "POST", "/tasks/abc/detail-status", "", 200, time.Millisecond, nil, false},
		{"nested path", "GET", "/tasks/abc/other/detail-status", "", 200, time.Millisecond, nil, false},
		{"slow stream", "GET", "/events/live", "text/event-stream; charset=utf-8", 200, time.Hour, nil, false},
		{"failed stream", "GET", "/events/live", "text/event-stream", 500, time.Millisecond, nil, true},
		{"stream error", "GET", "/events/live", "text/event-stream", 200, time.Hour, errors.New("broken stream"), true},
		{"slow ordinary request", "POST", "/tasks", "text/html", 200, time.Second, nil, true},
		{"redirect", "GET", "/login", "", 302, time.Millisecond, nil, false},
		{"websocket", "GET", "/socket", "", 101, time.Hour, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			cfg := requestLoggerConfig(&output)
			c := echo.New().NewContext(httptest.NewRequest(tc.method, tc.path, nil), httptest.NewRecorder())
			c.Response().Header().Set(echo.HeaderContentType, tc.contentType)
			err := cfg.LogValuesFunc(c, middleware.RequestLoggerValues{
				Method: tc.method, URIPath: tc.path, Status: tc.status, Latency: tc.latency, Error: tc.err,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := output.Len() > 0; got != tc.wantLog {
				t.Fatalf("logged = %v, want %v; output: %s", got, tc.wantLog, output.String())
			}
		})
	}
}

func TestRequestLoggerMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stream       bool
		handlerError bool
		status       int
		wantLog      bool
	}{
		{"successful request", false, false, http.StatusOK, false},
		{"HTTP failure", false, false, http.StatusBadRequest, true},
		{"uncommitted handler error", false, true, http.StatusInternalServerError, true},
		{"successful stream", true, false, http.StatusOK, false},
		{"error after stream headers", true, true, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			e := echo.New()
			e.Use(middleware.RequestLoggerWithConfig(requestLoggerConfig(&output)))
			e.GET("/probe", func(c echo.Context) error {
				if tc.stream {
					c.Response().Header().Set(echo.HeaderContentType, "text/event-stream; charset=utf-8")
					c.Response().WriteHeader(http.StatusOK)
					c.Response().Flush()
				}
				if tc.handlerError {
					return errors.New("private-error-secret")
				}
				if tc.stream {
					return nil
				}
				return c.NoContent(tc.status)
			})
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/probe", nil))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			logged := output.String()
			if (logged != "") != tc.wantLog {
				t.Fatalf("unexpected log output: %q", logged)
			}
			if tc.wantLog && !strings.Contains(logged, "failed=true") {
				t.Fatalf("missing failure flag: %s", logged)
			}
			if tc.stream && tc.handlerError && !strings.Contains(logged, "status=200 failed=true") {
				t.Fatalf("committed stream failure not identified: %s", logged)
			}
			if strings.Contains(logged, "private-error-secret") {
				t.Fatalf("error details leaked: %s", logged)
			}
		})
	}
}

func TestRequestLoggerRedactsChannelCredentials(t *testing.T) {
	var output bytes.Buffer
	e := echo.New()
	e.Use(middleware.RequestLoggerWithConfig(requestLoggerConfig(&output)))
	deny := func(c echo.Context) error { return c.NoContent(http.StatusForbidden) }
	e.POST("/webhooks/inbound/:pathToken", deny)
	e.GET("/channels/x/oauth/callback", deny)
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/webhooks/inbound/synthetic-path-token", strings.NewReader("synthetic-body")),
		httptest.NewRequest(http.MethodPost, "/webhooks/inbound/synthetic-path-token/", nil),
		httptest.NewRequest(http.MethodGet, "/channels/x/oauth/callback?code=synthetic-code&state=synthetic-state", nil),
	} {
		req.Header.Set("X-Webhook-Secret", "synthetic-secret")
		e.ServeHTTP(httptest.NewRecorder(), req)
	}
	logged := output.String()
	if strings.Contains(logged, "synthetic-") || strings.Count(logged, "path=/webhooks/inbound/") != 2 || !strings.Contains(logged, "path=/channels/x/oauth/callback") {
		t.Fatalf("expected only channel routes without credentials or payloads, got %q", logged)
	}
}

func TestRequestLoggerOmitsSensitiveRequestData(t *testing.T) {

	var output bytes.Buffer
	e := echo.New()
	e.Use(middleware.RequestLoggerWithConfig(requestLoggerConfig(&output)))
	for _, path := range []string{"/login", "/auth/sso/start", "/auth/sso/callback"} {
		e.GET(path, func(c echo.Context) error {
			c.Response().Header().Set("Location", "https://secret.example/token-value")
			return c.NoContent(http.StatusBadRequest)
		})
	}
	requests := []string{
		"/login?next=encoded-next-secret",
		"/auth/sso/start?next=state-secret",
		"/auth/sso/callback?code=authorization-code-secret&state=callback-state-secret",
		"/auth/sso/callback?error=access_denied&error_description=provider-description-secret&state=callback-state-secret",
	}
	for _, target := range requests {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Cookie", "ov_session=cookie-secret")
		req.Header.Set("Authorization", "Bearer authorization-secret")
		req.Header.Set("X-Forwarded-For", "198.51.100.99")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
	}
	logged := output.String()
	for _, safePath := range []string{"/login", "/auth/sso/start", "/auth/sso/callback"} {
		if !strings.Contains(logged, safePath) {
			t.Fatalf("logger omitted safe path %q: %s", safePath, logged)
		}
	}
	for _, secret := range []string{"encoded-next-secret", "state-secret", "authorization-code-secret", "callback-state-secret", "provider-description-secret", "cookie-secret", "authorization-secret", "token-value", "198.51.100.99"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("logger exposed %q: %s", secret, logged)
		}
	}
}

func TestMoveCopyHelpersPreserveFilesAndDirectories(t *testing.T) {
	root := t.TempDir()
	srcFile := filepath.Join(root, "source.txt")
	dstFile := filepath.Join(root, "dest.txt")
	if err := os.WriteFile(srcFile, []byte("source-data"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(srcFile, dstFile, 0o640); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	if got, err := os.ReadFile(dstFile); err != nil || string(got) != "source-data" {
		t.Fatalf("copied file content=%q err=%v", got, err)
	}
	if err := copyFile(srcFile, dstFile, 0o640); err == nil {
		t.Fatal("copyFile should not overwrite an existing destination")
	}

	srcDir := filepath.Join(root, "tree")
	if err := os.MkdirAll(filepath.Join(srcDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "nested", "file.txt"), []byte("nested-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(root, "tree-copy")
	if err := copyDir(srcDir, dstDir); err != nil {
		t.Fatalf("copyDir: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "nested", "file.txt")); err != nil || string(got) != "nested-data" {
		t.Fatalf("copied directory content=%q err=%v", got, err)
	}

	moveSrc := filepath.Join(root, "move-me")
	moveDst := filepath.Join(root, "moved")
	if err := os.WriteFile(moveSrc, []byte("move-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := moveOrCopyPath(moveSrc, moveDst); err != nil {
		t.Fatalf("moveOrCopyPath: %v", err)
	}
	if _, err := os.Stat(moveSrc); !os.IsNotExist(err) {
		t.Fatalf("source should be removed after move, err=%v", err)
	}
	if got, err := os.ReadFile(moveDst); err != nil || string(got) != "move-data" {
		t.Fatalf("moved content=%q err=%v", got, err)
	}
	if isCrossDeviceRename(errors.New("permission denied")) {
		t.Fatal("ordinary errors should not be classified as cross-device renames")
	}
	if !isCrossDeviceRename(errors.New("invalid cross-device link")) || !isCrossDeviceRename(errors.New("cross-device rename")) {
		t.Fatal("expected cross-device rename errors to be detected")
	}
}

func TestMethodOverrideSkipsExactAuthenticationProtocolPaths(t *testing.T) {
	e := echo.New()
	configureMethodOverride(e)
	paths := []string{"/login", "/logout", "/auth/me", "/auth/sso/start", "/auth/sso/callback", "/logged-out"}
	for _, path := range paths {
		e.POST(path, func(c echo.Context) error { return c.NoContent(http.StatusCreated) })
		e.GET(path, func(c echo.Context) error { return c.NoContent(http.StatusAccepted) })
		e.PUT(path, func(c echo.Context) error { return c.NoContent(http.StatusAccepted) })
		e.PATCH(path, func(c echo.Context) error { return c.NoContent(http.StatusAccepted) })
		e.DELETE(path, func(c echo.Context) error { return c.NoContent(http.StatusAccepted) })
	}
	for _, path := range paths {
		for _, override := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, "ARBITRARY"} {
			req := httptest.NewRequest(http.MethodPost, path, nil)
			req.Header.Set("X-HTTP-Method-Override", override)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("path=%s override=%s status=%d", path, override, rec.Code)
			}
		}
	}
	e.DELETE("/unrelated", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodPost, "/unrelated", nil)
	req.Header.Set("X-HTTP-Method-Override", http.MethodDelete)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("unrelated method override status=%d", rec.Code)
	}
}

func TestStartRefreshesExpiringOAuthConfigsInBackground(t *testing.T) {
	tokenRequested := make(chan struct{}, 1)
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case tokenRequested <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"background-access","refresh_token":"background-refresh","expires_in":7200}`))
	}))
	defer tokenServer.Close()
	oldTokenURL := openaiclient.OpenAIOAuthTokenURL
	openaiclient.OpenAIOAuthTokenURL = tokenServer.URL
	defer func() { openaiclient.OpenAIOAuthTokenURL = oldTokenURL }()

	tmpDir := t.TempDir()
	databasePath := filepath.Join(tmpDir, "oauth-background.db")
	db := teststores.OpenBackend(t, databasePath, nil)
	repo := db.Stores().LLMConfigs
	cfg := &models.LLMConfig{Name: "Idle OpenAI", Provider: models.ProviderOpenAI, Model: "gpt", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "expired-access", OAuthRefreshToken: "old-refresh", OAuthExpiresAt: time.Now().Add(-time.Minute).UnixMilli()}
	if err := repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), cfg); err != nil {
		db.Close()
		t.Fatalf("create OAuth config: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close prepared database: %v", err)
	}

	serverCfg := &config.Config{
		Mode:                     config.ModeServer,
		Port:                     "0",
		DatabasePath:             databasePath,
		ProjectRepoRoot:          filepath.Join(tmpDir, "repos"),
		AppDataDir:               filepath.Join(tmpDir, "appdata"),
		Environment:              "production",
		EnvironmentExplicitlySet: true,
		UpdateServiceURL:         mockUpdateServiceURL(t),
	}
	instance, err := startTestServer(t, context.Background(), serverCfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer instance.Shutdown()
	select {
	case <-tokenRequested:
	case <-time.After(5 * time.Second):
		t.Fatal("background OAuth refresh did not run after startup")
	}

	readDB := teststores.OpenBackend(t, databasePath, nil)
	defer readDB.Close()
	readRepo := readDB.Stores().LLMConfigs
	deadline := time.Now().Add(5 * time.Second)
	for {
		loaded, loadErr := readRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), cfg.ID)
		if loadErr != nil {
			t.Fatalf("load refreshed config: %v", loadErr)
		}
		if loaded.OAuthAccessToken == "background-access" && loaded.OAuthRefreshToken == "background-refresh" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background refresh was not persisted: %#v", loaded)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStart_RejectsDirectHostedSSOAuthModeInDesktop(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{
		Mode:                     config.ModeDesktop,
		Port:                     "0",
		DatabasePath:             filepath.Join(tmpDir, "hosted.db"),
		ProjectRepoRoot:          filepath.Join(tmpDir, "repos"),
		AppDataDir:               filepath.Join(tmpDir, "appdata"),
		Environment:              "production",
		EnvironmentExplicitlySet: true,
		UpdateServiceURL:         mockUpdateServiceURL(t),
		AuthMode:                 auth.AuthModeHostedSSO,
		HostedSSOControlURL:      "https://openvibely.ai",
		HostedSSOInstanceID:      "instance-1",
		AppBaseURL:               "https://alice.openvibely.ai",
		AuthSessionSecret:        base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
	}
	instance, err := startTestServer(t, context.Background(), cfg)
	if instance != nil {
		instance.Shutdown()
	}
	if err == nil || !strings.Contains(err.Error(), "desktop mode") {
		t.Fatalf("Start instance=%#v error=%v, want desktop hosted SSO rejection", instance, err)
	}
}

func TestStart_HostedSSOWiringRedirectsDirectNavigation(t *testing.T) {
	t.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "false")
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	var providerConnections atomic.Int32
	provider := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	provider.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			providerConnections.Add(1)
		}
	}
	provider.StartTLS()
	defer provider.Close()

	tmpDir := t.TempDir()
	cfg := &config.Config{
		Mode:                     config.ModeServer,
		Port:                     "0",
		DatabasePath:             filepath.Join(tmpDir, "hosted.db"),
		ProjectRepoRoot:          filepath.Join(tmpDir, "repos"),
		AppDataDir:               filepath.Join(tmpDir, "appdata"),
		Environment:              "production",
		EnvironmentExplicitlySet: true,
		UpdateServiceURL:         mockUpdateServiceURL(t),
		AuthMode:                 auth.AuthModeHostedSSO,
		HostedSSOEnabled:         true,
		HostedSSOControlURL:      provider.URL,
		HostedSSOInstanceID:      "instance-1",
		AppBaseURL:               "https://alice.openvibely.ai",
		AuthSessionSecret:        base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	instance, err := startTestServer(t, ctx, cfg)
	if err != nil {
		t.Fatalf("Start hosted: %v", err)
	}
	defer instance.Shutdown()
	assertBuiltinNonGuestProvider(t, cfg.DatabasePath)
	backend := teststores.OpenBackend(t, cfg.DatabasePath, nil)
	owner, err := backend.Stores().Organizations.UserByID(ctx, models.BootstrapUserID)
	backend.Close()
	if err != nil || owner == nil || owner.Role != "owner" || owner.IsServerAdmin {
		t.Fatalf("unexpected hosted owner or server grant, lookup error %v", err)
	}
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	type authProtocolResponse struct {
		status    int
		allow     string
		location  string
		setCookie []string
	}
	requestAuthProtocol := func(path, override string) authProtocolResponse {
		t.Helper()
		req, requestErr := http.NewRequest(http.MethodPost, instance.BaseURL+path, nil)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		if override != "" {
			req.Header.Set("X-HTTP-Method-Override", override)
		}
		response, requestErr := client.Do(req)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		response.Body.Close()
		return authProtocolResponse{
			status: response.StatusCode, allow: response.Header.Get("Allow"), location: response.Header.Get("Location"),
			setCookie: response.Header.Values("Set-Cookie"),
		}
	}
	for _, path := range []string{"/login", "/logout", "/auth/me", "/auth/sso/start", "/auth/sso/callback", "/logged-out"} {
		baseline := requestAuthProtocol(path, "")
		for _, override := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, "ARBITRARY"} {
			got := requestAuthProtocol(path, override)
			if got.status != baseline.status || got.allow != baseline.allow || got.location != baseline.location || strings.Join(got.setCookie, "\n") != strings.Join(baseline.setCookie, "\n") {
				t.Fatalf("path=%s override=%s got=%#v baseline=%#v", path, override, got, baseline)
			}
		}
	}
	response, err := client.Get(instance.BaseURL + "/projects?tab=active")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusFound || !strings.HasPrefix(response.Header.Get("Location"), "/auth/sso/start?next=") {
		t.Fatalf("status=%d location=%q", response.StatusCode, response.Header.Get("Location"))
	}
	startResponse, err := client.Get(instance.BaseURL + response.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	startResponse.Body.Close()
	location, err := url.Parse(startResponse.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	providerOrigin, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	if startResponse.StatusCode != http.StatusFound || location.Scheme != "https" || location.Host != providerOrigin.Host || location.Path != "/sso/authorize" || location.Query().Get("redirect_uri") != "https://alice.openvibely.ai/auth/sso/callback" {
		t.Fatalf("start status=%d location=%q", startResponse.StatusCode, location.String())
	}
	var binding *http.Cookie
	for _, cookie := range startResponse.Cookies() {
		if cookie.Name == "ov_sso_browser" {
			binding = cookie
		}
	}
	if binding == nil {
		t.Fatal("hosted start did not set browser binding")
	}
	code := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("c", 32)))
	callbackURL := instance.BaseURL + "/auth/sso/callback?code=" + code + "&state=" + location.Query().Get("state")
	callbackRequest, err := http.NewRequest(http.MethodPost, callbackURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	callbackRequest.Header.Set("X-HTTP-Method-Override", http.MethodGet)
	callbackRequest.AddCookie(binding)
	callbackResponse, err := client.Do(callbackRequest)
	if err != nil {
		t.Fatal(err)
	}
	callbackResponse.Body.Close()
	if callbackResponse.StatusCode != http.StatusMethodNotAllowed || len(callbackResponse.Cookies()) != 0 || callbackResponse.Header.Get("Location") != "" {
		t.Fatalf("overridden callback status=%d cookies=%#v location=%q", callbackResponse.StatusCode, callbackResponse.Cookies(), callbackResponse.Header.Get("Location"))
	}
	if providerConnections.Load() != 0 {
		t.Fatalf("method-overridden callback contacted provider %d times", providerConnections.Load())
	}
}

type closeTrackingBackend struct {
	persistence.Backend
	closed bool
}

func (b *closeTrackingBackend) Close() error {
	b.closed = true
	return b.Backend.Close()
}

func TestStart_ClosesSplitDatabaseAfterConfirmationSecretFailure(t *testing.T) {
	originalOpenPersistence := openPersistence
	originalLoadAutomationConfirmationSecret := loadAutomationConfirmationSecret
	defer func() {
		openPersistence = originalOpenPersistence
		loadAutomationConfirmationSecret = originalLoadAutomationConfirmationSecret
	}()

	var opened *closeTrackingBackend
	openPersistence = func(cfg *config.Config, broadcaster *events.Broadcaster) (persistence.Backend, error) {
		backend := teststores.OpenBackend(t, cfg.DatabasePath, broadcaster)
		opened = &closeTrackingBackend{Backend: backend}
		return opened, nil
	}
	loadAutomationConfirmationSecret = func(context.Context, persistence.SettingsStore) ([]byte, error) {
		return nil, errors.New("forced confirmation secret failure")
	}

	root := t.TempDir()
	cfg := &config.Config{
		Mode:             config.ModeDesktop,
		Port:             "0",
		DatabasePath:     filepath.Join(root, "database.db"),
		ProjectRepoRoot:  filepath.Join(root, "repos"),
		AppDataDir:       filepath.Join(root, "appdata"),
		Environment:      "test",
		UpdateServiceURL: mockUpdateServiceURL(t),
	}
	instance, err := startTestServer(t, context.Background(), cfg)
	if instance != nil || err == nil || !strings.Contains(err.Error(), "initializing automation confirmation secret") {
		t.Fatalf("Start() = (%#v, %v), want confirmation secret failure", instance, err)
	}
	if opened == nil {
		t.Fatal("database backend was not opened")
	}
	if !opened.closed {
		t.Fatal("database backend remains open")
	}
	if _, err := opened.SchemaVersion(context.Background()); err == nil {
		t.Fatal("database connections remain usable after close")
	}
}

func TestStart_BootstrapAndShutdown(t *testing.T) {
	// Smoke-test: start the full server with an in-memory-style temp DB and
	// an ephemeral port, hit a core route, then shut down gracefully.
	tmpDir := t.TempDir()
	appDataDir := filepath.Join(tmpDir, "appdata")
	cfg := &config.Config{
		Mode:             config.ModeDesktop,
		Port:             "0", // ephemeral port
		DatabasePath:     tmpDir + "/test.db",
		ProjectRepoRoot:  tmpDir + "/repos",
		AppDataDir:       appDataDir,
		Environment:      "test",
		UpdateServiceURL: mockUpdateServiceURL(t),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inst, err := startTestServer(t, ctx, cfg)
	if err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer inst.Shutdown()

	if inst.BoundAddr == "" {
		t.Fatal("expected non-empty BoundAddr")
	}
	if inst.BaseURL == "" {
		t.Fatal("expected non-empty BaseURL")
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "agents", "AGENTS.md")); err != nil {
		t.Fatalf("expected built-in AGENTS.md at app data agents root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "agents", "skill_curator", "SKILLS.md")); err != nil {
		t.Fatalf("expected built-in skill_curator SKILLS.md at app data agents root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "agents", "agents", "AGENTS.md")); err == nil {
		t.Fatal("built-in index was written under appdata/agents/agents; expected appdata/agents")
	}

	// Hit a core route to verify the server is serving.
	client := &http.Client{Timeout: 5 * time.Second}

	// The root should redirect to /chat
	resp, err := client.Get(inst.BaseURL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	resp.Body.Close()
	// Accept redirect (302) or the final page (200).
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusFound {
		t.Fatalf("GET / returned %d, expected 200 or 302", resp.StatusCode)
	}

	// Swagger spec should be reachable.
	resp, err = client.Get(inst.BaseURL + "/swagger/doc.json")
	if err != nil {
		t.Fatalf("GET /swagger/doc.json failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /swagger/doc.json returned %d, expected 200", resp.StatusCode)
	}

	// Graceful shutdown.
	inst.Shutdown()
}

func TestStart_SeedsBuiltInSystemAgentsAndMaintenanceSchedulesOnFreshDB(t *testing.T) {
	appDataDir := filepath.Join(t.TempDir(), "fresh-appdata")
	cfg := &config.Config{
		Mode:             config.ModeServer,
		Port:             "0",
		AppDataDir:       appDataDir,
		Environment:      "test",
		UpdateServiceURL: mockUpdateServiceURL(t),
	}

	ctx, cancel := context.WithCancel(context.Background())
	inst, err := startTestServer(t, ctx, cfg)
	if err != nil {
		cancel()
		t.Fatalf("Start() fresh failed: %v", err)
	}
	inst.Shutdown()
	cancel()

	assertFreshSystemSeedState(t, cfg.DatabasePath)

	restartCtx, restartCancel := context.WithCancel(context.Background())
	restarted, err := startTestServer(t, restartCtx, cfg)
	if err != nil {
		restartCancel()
		t.Fatalf("Start() restart failed: %v", err)
	}
	restarted.Shutdown()
	restartCancel()

	assertFreshSystemSeedState(t, cfg.DatabasePath)
}

func assertFreshSystemSeedState(t *testing.T, dbPath string) {
	t.Helper()
	backend := teststores.OpenBackend(t, dbPath, nil)
	db := backend.Stores()
	defer backend.Close()

	assertSingleProtectedSystemAgent(t, db, "memory_curator")
	assertSingleProtectedSystemAgent(t, db, "skill_curator")
	assertSingleProtectedSystemAgent(t, db, "goal")
	assertSingleScheduledSystemTask(t, db, "System: Memory Consolidation", "memory_curator")
	assertSingleScheduledSystemTask(t, db, "System: Skill Library Maintenance", "skill_curator")

	maxWorkers, err := db.Workers.GetMaxWorkers(context.Background())
	if err != nil {
		t.Fatalf("read global worker limit after startup: %v", err)
	}
	if maxWorkers != 0 {
		t.Fatalf("global worker limit after startup = %d, want unlimited (0)", maxWorkers)
	}
}

func assertSingleProtectedSystemAgent(t *testing.T, stores persistence.Stores, systemKind string) {
	t.Helper()
	agents, err := stores.Agents.ListIncludingArchived(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, a := range agents {
		if a.SystemKind == systemKind && a.Key == systemKind && a.GeneratedStatus == "protected" && a.CreatedBy == "system" && a.Enabled && !a.SelectableAsPrimary {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected one protected %s agent, got %d", systemKind, count)
	}
}
func assertSingleScheduledSystemTask(t *testing.T, stores persistence.Stores, title, systemKind string) {
	t.Helper()
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	tasks, err := stores.Tasks.ListByProject(ctx, "default", "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, task := range tasks {
		if task.Title != title || task.AgentDefinitionID == nil {
			continue
		}
		agent, err := stores.Agents.GetByID(ctx, *task.AgentDefinitionID)
		if err != nil {
			t.Fatal(err)
		}
		if agent == nil || agent.SystemKind != systemKind {
			continue
		}
		schedules, err := stores.Schedules.ListByTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, schedule := range schedules {
			if schedule.RepeatType == models.RepeatDaily && schedule.RepeatInterval == 1 && schedule.Enabled && schedule.ClearContextOnStart {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected one scheduled system task %q for %s, got %d", title, systemKind, count)
	}
}

func TestStart_NormalizesAppStorageDefaults(t *testing.T) {
	for _, mode := range []config.RuntimeMode{config.ModeServer, config.ModeDesktop} {
		t.Run(string(mode), func(t *testing.T) {
			appDataDir := filepath.Join(t.TempDir(), "appdata")
			cfg := &config.Config{
				Mode:             mode,
				Port:             "0",
				AppDataDir:       appDataDir,
				Environment:      "test",
				UpdateServiceURL: mockUpdateServiceURL(t),
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			inst, err := startTestServer(t, ctx, cfg)
			if err != nil {
				t.Fatalf("Start() failed: %v", err)
			}
			defer inst.Shutdown()

			if cfg.AppDataDir == "" {
				t.Fatalf("expected Start to normalize %s AppDataDir", mode)
			}
			if cfg.DatabasePath != filepath.Join(cfg.AppDataDir, "openvibely.db") {
				t.Fatalf("DatabasePath=%q want app-data DB under %q", cfg.DatabasePath, cfg.AppDataDir)
			}
			if cfg.ProjectRepoRoot != filepath.Join(cfg.AppDataDir, "repos") {
				t.Fatalf("ProjectRepoRoot=%q want app-data repos under %q", cfg.ProjectRepoRoot, cfg.AppDataDir)
			}
			if _, err := os.Stat(filepath.Join(cfg.AppDataDir, "agents", "AGENTS.md")); err != nil {
				t.Fatalf("expected built-in agents index under normalized app data root: %v", err)
			}
		})
	}
}

func TestMigrateLegacyStorageMovesDefaultDatabaseSidecarsAndRepos(t *testing.T) {
	t.Setenv("DATABASE_PATH", "")
	t.Setenv("PROJECT_REPO_ROOT", "")
	t.Setenv("OPENVIBELY_APP_DATA_DIR", "")
	t.Setenv("OPENVIBELY_DISABLE_LEGACY_STORAGE_MIGRATION", "")
	tmpDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	for _, name := range []string{"openvibely.db", "openvibely.db-wal", "openvibely.db-shm", "openvibely.db-journal"} {
		if err := os.WriteFile(name, []byte(name), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.MkdirAll(filepath.Join("repos", "example"), 0o755); err != nil {
		t.Fatalf("mkdir repos: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("uploads", "tasks", "task-1"), 0o755); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	if err := os.WriteFile(filepath.Join("uploads", "tasks", "task-1", "file.txt"), []byte("upload"), 0o644); err != nil {
		t.Fatalf("write upload: %v", err)
	}

	appDataDir := filepath.Join(tmpDir, "appdata")
	cfg := &config.Config{
		AppDataDir:      appDataDir,
		DatabasePath:    filepath.Join(appDataDir, "openvibely.db"),
		ProjectRepoRoot: filepath.Join(appDataDir, "repos"),
	}
	if err := migrateLegacyStorage(cfg); err != nil {
		t.Fatalf("migrateLegacyStorage: %v", err)
	}

	for _, name := range []string{"openvibely.db", "openvibely.db-wal", "openvibely.db-shm", "openvibely.db-journal"} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("expected legacy %s to be moved, stat err=%v", name, err)
		}
		if data, err := os.ReadFile(filepath.Join(appDataDir, name)); err != nil || string(data) != name {
			t.Fatalf("expected migrated %s content, data=%q err=%v", name, string(data), err)
		}
	}
	if _, err := os.Stat(filepath.Join("repos", "example")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy repos directory to be moved, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "repos", "example")); err != nil {
		t.Fatalf("expected migrated repo directory: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(appDataDir, "uploads", "tasks", "task-1", "file.txt")); err != nil || string(data) != "upload" {
		t.Fatalf("expected migrated upload file, data=%q err=%v", string(data), err)
	}
}

func TestMigrateLegacyStoragePreservesExistingTargetDatabaseAndRepos(t *testing.T) {
	t.Setenv("DATABASE_PATH", "")
	t.Setenv("PROJECT_REPO_ROOT", "")
	t.Setenv("OPENVIBELY_APP_DATA_DIR", "")
	t.Setenv("OPENVIBELY_DISABLE_LEGACY_STORAGE_MIGRATION", "")
	tmpDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	for _, name := range []string{"openvibely.db", "openvibely.db-wal", "openvibely.db-shm", "openvibely.db-journal"} {
		if err := os.WriteFile(name, []byte("legacy-"+name), 0o644); err != nil {
			t.Fatalf("write legacy %s: %v", name, err)
		}
	}
	if err := os.MkdirAll(filepath.Join("repos", "real-project"), 0o755); err != nil {
		t.Fatalf("mkdir legacy repos: %v", err)
	}
	if err := os.WriteFile(filepath.Join("repos", "real-project", "README.md"), []byte("legacy repo"), 0o644); err != nil {
		t.Fatalf("write legacy repo file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("uploads", "chat", "legacy-exec"), 0o755); err != nil {
		t.Fatalf("mkdir legacy uploads: %v", err)
	}
	if err := os.WriteFile(filepath.Join("uploads", "chat", "legacy-exec", "image.png"), []byte("legacy upload"), 0o644); err != nil {
		t.Fatalf("write legacy upload file: %v", err)
	}

	appDataDir := filepath.Join(tmpDir, "appdata")
	if err := os.MkdirAll(filepath.Join(appDataDir, "repos", "empty-project"), 0o755); err != nil {
		t.Fatalf("mkdir target repos: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(appDataDir, "uploads", "chat", "target-exec"), 0o755); err != nil {
		t.Fatalf("mkdir target uploads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "uploads", "chat", "target-exec", "image.png"), []byte("target upload"), 0o644); err != nil {
		t.Fatalf("write target upload file: %v", err)
	}
	freshDB := "SQLite format 3\x00fresh-db"
	for _, name := range []string{"openvibely.db", "openvibely.db-wal", "openvibely.db-shm", "openvibely.db-journal"} {
		content := "fresh-" + name
		if name == "openvibely.db" {
			content = freshDB
		}
		if err := os.WriteFile(filepath.Join(appDataDir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write fresh target %s: %v", name, err)
		}
	}
	if err := os.Remove("openvibely.db-wal"); err != nil {
		t.Fatalf("remove legacy wal to verify stale target sidecar backup: %v", err)
	}

	cfg := &config.Config{
		AppDataDir:      appDataDir,
		DatabasePath:    filepath.Join(appDataDir, "openvibely.db"),
		ProjectRepoRoot: filepath.Join(appDataDir, "repos"),
	}
	if err := migrateLegacyStorage(cfg); err != nil {
		t.Fatalf("migrateLegacyStorage: %v", err)
	}

	for _, name := range []string{"openvibely.db", "openvibely.db-wal", "openvibely.db-shm", "openvibely.db-journal"} {
		want := "fresh-" + name
		if name == "openvibely.db" {
			want = freshDB
		}
		if data, err := os.ReadFile(filepath.Join(appDataDir, name)); err != nil || string(data) != want {
			t.Fatalf("expected fresh target %s content to be preserved, data=%q err=%v", name, string(data), err)
		}
	}
	for _, name := range []string{"openvibely.db", "openvibely.db-shm", "openvibely.db-journal"} {
		if data, err := os.ReadFile(name); err != nil || string(data) != "legacy-"+name {
			t.Fatalf("expected legacy %s to be left in place, data=%q err=%v", name, string(data), err)
		}
	}
	if _, err := os.Stat("openvibely.db-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected missing legacy wal to remain absent, stat err=%v", err)
	}
	for _, name := range []string{"openvibely.db", "openvibely.db-wal", "openvibely.db-shm", "openvibely.db-journal"} {
		if _, err := os.Stat(filepath.Join(appDataDir, name+".pre-appdata-migration-backup")); !os.IsNotExist(err) {
			t.Fatalf("expected no database backup for preserved target %s, stat err=%v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "repos", "empty-project")); err != nil {
		t.Fatalf("expected existing target repos to be preserved: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join("repos", "real-project", "README.md")); err != nil || string(data) != "legacy repo" {
		t.Fatalf("expected legacy repo to be left in place, data=%q err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "repos.pre-appdata-migration-backup")); !os.IsNotExist(err) {
		t.Fatalf("expected no repos backup for preserved target, stat err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(appDataDir, "uploads", "chat", "target-exec", "image.png")); err != nil || string(data) != "target upload" {
		t.Fatalf("expected existing target upload to be preserved, data=%q err=%v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join("uploads", "chat", "legacy-exec", "image.png")); err != nil || string(data) != "legacy upload" {
		t.Fatalf("expected legacy upload to be left in place, data=%q err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "uploads.pre-appdata-migration-backup")); !os.IsNotExist(err) {
		t.Fatalf("expected no uploads backup for preserved target, stat err=%v", err)
	}
}

func TestMigrateLegacyStorageMigratesOverEmptyOrInvalidTargets(t *testing.T) {
	t.Setenv("DATABASE_PATH", "")
	t.Setenv("PROJECT_REPO_ROOT", "")
	t.Setenv("OPENVIBELY_APP_DATA_DIR", "")
	t.Setenv("OPENVIBELY_DISABLE_LEGACY_STORAGE_MIGRATION", "")
	tmpDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	if err := os.WriteFile("openvibely.db", []byte("legacy-db"), 0o644); err != nil {
		t.Fatalf("write legacy db: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("repos", "real-project"), 0o755); err != nil {
		t.Fatalf("mkdir legacy repos: %v", err)
	}
	if err := os.WriteFile(filepath.Join("repos", "real-project", "README.md"), []byte("legacy repo"), 0o644); err != nil {
		t.Fatalf("write legacy repo file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("uploads", "chat", "exec-1"), 0o755); err != nil {
		t.Fatalf("mkdir legacy uploads: %v", err)
	}
	if err := os.WriteFile(filepath.Join("uploads", "chat", "exec-1", "image.png"), []byte("legacy upload"), 0o644); err != nil {
		t.Fatalf("write legacy upload file: %v", err)
	}

	appDataDir := filepath.Join(tmpDir, "appdata")
	if err := os.MkdirAll(filepath.Join(appDataDir, "repos"), 0o755); err != nil {
		t.Fatalf("mkdir empty target repos: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(appDataDir, "uploads"), 0o755); err != nil {
		t.Fatalf("mkdir empty target uploads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "openvibely.db"), []byte("not a sqlite database"), 0o644); err != nil {
		t.Fatalf("write invalid target db: %v", err)
	}

	cfg := &config.Config{
		AppDataDir:      appDataDir,
		DatabasePath:    filepath.Join(appDataDir, "openvibely.db"),
		ProjectRepoRoot: filepath.Join(appDataDir, "repos"),
	}
	if err := migrateLegacyStorage(cfg); err != nil {
		t.Fatalf("migrateLegacyStorage: %v", err)
	}

	if data, err := os.ReadFile(filepath.Join(appDataDir, "openvibely.db")); err != nil || string(data) != "legacy-db" {
		t.Fatalf("expected legacy db migrated over empty target, data=%q err=%v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(appDataDir, "repos", "real-project", "README.md")); err != nil || string(data) != "legacy repo" {
		t.Fatalf("expected legacy repo migrated over empty target, data=%q err=%v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(appDataDir, "uploads", "chat", "exec-1", "image.png")); err != nil || string(data) != "legacy upload" {
		t.Fatalf("expected legacy upload migrated over empty target, data=%q err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "openvibely.db.pre-appdata-migration-backup")); err != nil {
		t.Fatalf("expected invalid target db backup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "repos.pre-appdata-migration-backup")); err != nil {
		t.Fatalf("expected empty target repos backup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "uploads.pre-appdata-migration-backup")); err != nil {
		t.Fatalf("expected empty target uploads backup: %v", err)
	}
}

func TestMigrateLegacyStorageMovesUploadsIntoAppData(t *testing.T) {
	t.Setenv("DATABASE_PATH", "")
	t.Setenv("PROJECT_REPO_ROOT", "")
	t.Setenv("OPENVIBELY_APP_DATA_DIR", "")
	t.Setenv("OPENVIBELY_DISABLE_LEGACY_STORAGE_MIGRATION", "")
	tmpDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	if err := os.MkdirAll(filepath.Join("uploads", "chat", "exec-1"), 0o755); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	if err := os.WriteFile(filepath.Join("uploads", "chat", "exec-1", "image.png"), []byte("image"), 0o644); err != nil {
		t.Fatalf("write upload: %v", err)
	}
	appDataDir := filepath.Join(tmpDir, "appdata")

	cfg := &config.Config{
		AppDataDir:      appDataDir,
		DatabasePath:    filepath.Join(appDataDir, "openvibely.db"),
		ProjectRepoRoot: filepath.Join(appDataDir, "repos"),
	}
	if err := migrateLegacyStorage(cfg); err != nil {
		t.Fatalf("migrateLegacyStorage: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(appDataDir, "uploads", "chat", "exec-1", "image.png")); err != nil || string(data) != "image" {
		t.Fatalf("expected migrated upload, data=%q err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "uploads.pre-appdata-migration-backup")); !os.IsNotExist(err) {
		t.Fatalf("expected no target uploads backup when target was absent, stat err=%v", err)
	}
}

func TestMigrateLegacyStorageRespectsExplicitStorageEnv(t *testing.T) {
	tmpDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("DATABASE_PATH", filepath.Join(tmpDir, "custom.db"))
	t.Setenv("PROJECT_REPO_ROOT", filepath.Join(tmpDir, "custom-repos"))

	if err := os.WriteFile("openvibely.db", []byte("legacy"), 0o644); err != nil {
		t.Fatalf("write legacy db: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("repos", "example"), 0o755); err != nil {
		t.Fatalf("mkdir legacy repos: %v", err)
	}
	cfg := &config.Config{
		DatabasePath:    filepath.Join(tmpDir, "appdata", "openvibely.db"),
		ProjectRepoRoot: filepath.Join(tmpDir, "appdata", "repos"),
	}
	if err := migrateLegacyStorage(cfg); err != nil {
		t.Fatalf("migrateLegacyStorage: %v", err)
	}
	if _, err := os.Stat("openvibely.db"); err != nil {
		t.Fatalf("expected explicit env to leave legacy db alone: %v", err)
	}
	if _, err := os.Stat(filepath.Join("repos", "example")); err != nil {
		t.Fatalf("expected explicit env to leave legacy repos alone: %v", err)
	}
}

func TestMigrateLegacyStorageRespectsExplicitAppDataDir(t *testing.T) {
	tmpDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("DATABASE_PATH", "")
	t.Setenv("PROJECT_REPO_ROOT", "")
	t.Setenv("OPENVIBELY_APP_DATA_DIR", filepath.Join(tmpDir, "custom-appdata"))

	if err := os.WriteFile("openvibely.db", []byte("legacy"), 0o644); err != nil {
		t.Fatalf("write legacy db: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("repos", "example"), 0o755); err != nil {
		t.Fatalf("mkdir legacy repos: %v", err)
	}
	cfg := &config.Config{
		DatabasePath:    filepath.Join(tmpDir, "custom-appdata", "openvibely.db"),
		ProjectRepoRoot: filepath.Join(tmpDir, "custom-appdata", "repos"),
	}
	if err := migrateLegacyStorage(cfg); err != nil {
		t.Fatalf("migrateLegacyStorage: %v", err)
	}
	if _, err := os.Stat("openvibely.db"); err != nil {
		t.Fatalf("expected explicit app data dir to leave legacy db alone: %v", err)
	}
	if _, err := os.Stat(filepath.Join("repos", "example")); err != nil {
		t.Fatalf("expected explicit app data dir to leave legacy repos alone: %v", err)
	}
}

func TestStart_ServerModeDefaults(t *testing.T) {
	// Verify existing server mode still works with explicit port.
	tmpDir := t.TempDir()
	cfg := &config.Config{
		Mode:             config.ModeServer,
		Port:             "0",
		DatabasePath:     tmpDir + "/test.db",
		ProjectRepoRoot:  tmpDir + "/repos",
		AppDataDir:       tmpDir + "/appdata",
		Environment:      "test",
		UpdateServiceURL: mockUpdateServiceURL(t),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inst, err := startTestServer(t, ctx, cfg)
	if err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer inst.Shutdown()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(inst.BaseURL + "/models")
	if err != nil {
		t.Fatalf("GET /models failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /models returned %d, expected 200", resp.StatusCode)
	}
}

func TestOpenPersistence_RejectsUnsupportedDriver(t *testing.T) {
	cfg := &config.Config{DatabaseDriver: "postgres", DatabasePath: filepath.Join(t.TempDir(), "unused.db")}
	backend, err := openPersistence(cfg, events.NewBroadcaster())
	if err == nil {
		_ = backend.Close()
		t.Fatal("expected unsupported DATABASE_DRIVER error")
	}
	if !strings.Contains(err.Error(), `unsupported DATABASE_DRIVER "postgres"`) {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, statErr := os.Stat(cfg.DatabasePath); !os.IsNotExist(statErr) {
		t.Fatalf("unsupported driver must not create a SQLite file, stat err = %v", statErr)
	}
}

func TestOpenPersistence_SQLiteDriverOpensBackend(t *testing.T) {
	cfg := &config.Config{DatabaseDriver: config.DatabaseDriverSQLite, DatabasePath: filepath.Join(t.TempDir(), "app.db")}
	backend, err := openPersistence(cfg, events.NewBroadcaster())
	if err != nil {
		t.Fatalf("openPersistence: %v", err)
	}
	defer backend.Close()
	if backend.Stores().Tasks == nil {
		t.Fatal("sqlite backend returned no task store")
	}
}

func startTestServer(t *testing.T, ctx context.Context, cfg *config.Config) (*Instance, error) {
	t.Helper()
	cfg.DatabaseDriver = teststores.Driver()
	return Start(ctx, cfg)
}

func TestSyncBuiltinSkillsAcrossOrganizations(t *testing.T) {
	stores := teststores.New(t)
	if err := stores.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := syncBuiltinSkills(t.Context(), stores.Organizations, root); err != nil {
		t.Fatal(err)
	}
	second := service.AgentFileRoots(persistence.WithMaintenanceOrg(t.Context(), "second"), root, "").Global
	read := func(base, rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(base, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const skill = "skills/document_word/SKILL.md"
	if read(root, skill) != read(second, skill) {
		t.Fatal("bundled instructions differ")
	}
	const index = "skills/SKILLS.md"
	if err := os.WriteFile(filepath.Join(root, index), []byte(read(root, index)+"\n## private_example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncBuiltinSkills(t.Context(), stores.Organizations, root); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(root, index), "private_example") || strings.Contains(read(second, index), "private_example") {
		t.Fatal("standalone index should remain organization-specific")
	}
}
