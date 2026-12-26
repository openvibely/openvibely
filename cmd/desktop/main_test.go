package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// TestEnsureDesktopPATHMakesGoLocatable reproduces the "bash: go: command not
// found" runtime issue: desktop GUI launches can inherit a minimal PATH that
// excludes paths initialized by the user's shell. After EnsureDesktopPATH runs
// at startup, `go` must be locatable when the user's shell adds it to PATH.
func TestEnsureDesktopPATHMakesGoLocatable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell PATH bootstrap is not used on windows")
	}

	tmp := t.TempDir()
	goBin := filepath.Join(tmp, "not-a-standard-location", "go", "bin")
	if err := os.MkdirAll(goBin, 0o755); err != nil {
		t.Fatalf("mkdir fake go bin: %v", err)
	}
	fakeGo := filepath.Join(goBin, "go")
	if err := os.WriteFile(fakeGo, []byte("#!/bin/sh\necho go version test\n"), 0o755); err != nil {
		t.Fatalf("write fake go: %v", err)
	}

	shell := filepath.Join(tmp, "shell")
	script := "#!/bin/sh\nPATH=\"" + goBin + ":$PATH\"\nfor arg do cmd=\"$arg\"; done\nexec /bin/sh -c \"$cmd\"\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatalf("write shell: %v", err)
	}

	// Simulate a Wails GUI launch with a restricted desktop-session PATH.
	// Use temp directories so the test is independent of runner image contents.
	minimalBin := filepath.Join(tmp, "minimal-bin")
	minimalSbin := filepath.Join(tmp, "minimal-sbin")
	if err := os.MkdirAll(minimalBin, 0o755); err != nil {
		t.Fatalf("mkdir minimal bin: %v", err)
	}
	if err := os.MkdirAll(minimalSbin, 0o755); err != nil {
		t.Fatalf("mkdir minimal sbin: %v", err)
	}
	minimal := minimalBin + string(os.PathListSeparator) + minimalSbin
	t.Setenv("PATH", minimal)
	t.Setenv("SHELL", shell)

	if found, err := exec.LookPath("go"); err == nil {
		t.Fatalf("test setup expected `go` to be unavailable before bootstrap, found %q", found)
	}

	// Run the desktop PATH bootstrap exactly as cmd/desktop/main.go does.
	newPATH := config.EnsureDesktopPATH()
	if !strings.HasPrefix(newPATH, goBin+string(os.PathListSeparator)) {
		t.Fatalf("expected EnsureDesktopPATH to use shell PATH with fake go dir first; got %q", newPATH)
	}
	if found, err := exec.LookPath("go"); err != nil {
		t.Fatalf("after EnsureDesktopPATH, expected `go` to be locatable; PATH=%q err=%v", os.Getenv("PATH"), err)
	} else if found != fakeGo {
		t.Fatalf("expected fake go at %q, got %q", fakeGo, found)
	}
}

func TestDesktopLinuxOptionsMatchDesktopEntryID(t *testing.T) {
	opts := desktopLinuxOptions()
	if opts.ApplicationID != "com.openvibely.desktop" {
		t.Fatalf("ApplicationID = %q, want com.openvibely.desktop (must match the .desktop filename and icon name or the Ubuntu/GNOME dock shows a generic gear)", opts.ApplicationID)
	}
	if opts.ProgramName != opts.ApplicationID {
		t.Fatalf("ProgramName = %q, want %q so the Wayland app_id matches the desktop entry", opts.ProgramName, opts.ApplicationID)
	}
	if desktopAppID != opts.ApplicationID {
		t.Fatalf("desktopAppID = %q, want %q", desktopAppID, opts.ApplicationID)
	}
}

func TestEnsureDesktopPluginRootUsesExternalApplicationData(t *testing.T) {
	t.Setenv("OPENVIBELY_PLUGIN_ROOT", "")
	appData := filepath.Join(t.TempDir(), "OpenVibely Data")
	if err := ensureDesktopPluginRoot(&config.Config{AppDataDir: appData}); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(appData, ".openvibely", "plugins")
	if got := os.Getenv("OPENVIBELY_PLUGIN_ROOT"); got != want {
		t.Fatalf("desktop plugin root = %q, want %q", got, want)
	}
}

func TestDesktopCommandRoutesPackagedUpdateHelpers(t *testing.T) {
	tests := []struct {
		name          string
		command       string
		handled       bool
		errorContains string
	}{
		{name: "app-bundle update helper", command: update.AppBundleUpdateHelperCommand, handled: true, errorContains: "invalid app-bundle-update-helper arguments"},
		{name: "executable update helper", command: update.ExecutableUpdateHelperCommand, handled: true, errorContains: "unsupported executable-update-helper argument"},
		{name: "normal desktop launch", command: "serve", handled: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handled, err := runPackagedUpdateHelperCommand(context.Background(), []string{"openvibely-desktop", test.command, "--unsupported", "value"}, strings.NewReader(""))
			if handled != test.handled {
				t.Fatalf("handled = %t, want %t", handled, test.handled)
			}
			if test.handled && err == nil {
				t.Fatal("helper command unexpectedly accepted invalid arguments")
			}
			if test.errorContains != "" && !strings.Contains(err.Error(), test.errorContains) {
				t.Fatalf("helper command error = %q, want it to contain %q", err, test.errorContains)
			}
			if !test.handled && err != nil {
				t.Fatalf("normal desktop command returned error: %v", err)
			}
		})
	}
}

func TestDesktopPackagedUpdateHelperInvalidTimeoutsReturnBeforeHelper(t *testing.T) {
	tests := []struct {
		name    string
		command string
		envName string
		value   string
		want    string
	}{
		{name: "executable wait timeout", command: update.ExecutableUpdateHelperCommand, envName: "OPENVIBELY_UPDATE_INTEGRATION_WAIT_TIMEOUT_MS", value: "not-a-duration", want: "parse update integration wait timeout"},
		{name: "executable validation timeout", command: update.ExecutableUpdateHelperCommand, envName: "OPENVIBELY_UPDATE_INTEGRATION_VALIDATION_TIMEOUT_MS", value: "not-a-duration", want: "parse update integration validation timeout"},
		{name: "app-bundle wait timeout", command: update.AppBundleUpdateHelperCommand, envName: "OPENVIBELY_UPDATE_INTEGRATION_WAIT_TIMEOUT_MS", value: "not-a-duration", want: "parse update integration wait timeout"},
		{name: "app-bundle validation timeout", command: update.AppBundleUpdateHelperCommand, envName: "OPENVIBELY_UPDATE_INTEGRATION_VALIDATION_TIMEOUT_MS", value: "not-a-duration", want: "parse update integration validation timeout"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("OPENVIBELY_UPDATE_INTEGRATION_WAIT_TIMEOUT_MS", "")
			t.Setenv("OPENVIBELY_UPDATE_INTEGRATION_VALIDATION_TIMEOUT_MS", "")
			t.Setenv(test.envName, test.value)
			root := t.TempDir()
			metadata, err := json.Marshal(map[string]any{
				"arguments":           []string{"fixture"},
				"working_directory":   root,
				"executable_relative": "Contents/MacOS/OpenVibely",
			})
			if err != nil {
				t.Fatal(err)
			}
			current := filepath.Join(root, "current")
			args := []string{
				"openvibely-desktop", test.command,
				"--parent-pid", "99999999",
				"--current", current,
				"--staged", current + ".openvibely-new",
				"--backup", current + ".openvibely-backup",
				"--health-url", "http://127.0.0.1:1/health",
				"--expected-version", "0.6.0",
				"--previous-version", "0.5.0",
				"--outcome-id", "desktop-invalid-timeout",
			}
			handled, err := runPackagedUpdateHelperCommand(context.Background(), args, strings.NewReader(string(metadata)))
			if !handled {
				t.Fatal("packaged update helper command was not handled")
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("invalid timeout error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestDesktopProxyPreservesUnknownLengthPreferenceBody(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Pins []string `json:"pinned_project_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	proxy := desktopAssetProxy(target)
	for _, body := range []string{`{"pinned_project_ids":["remaining"]}`, `{"pinned_project_ids":[]}`} {
		req := httptest.NewRequest(http.MethodPost, "/ui/preferences", io.NopCloser(strings.NewReader(body)))
		// Wails constructs a streaming body with zero length when WebKit omits Content-Length.
		req.ContentLength = 0
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("save %s: status %d: %s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestDesktopStartupServesDocumentWithoutRedirect(t *testing.T) {
	// Read the actual window URL, rather than letting an HTTP client silently
	// follow the redirect that WebKit's native asset transport cannot handle.
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`URL:\s+"([^"]+)"`).FindSubmatch(source)
	if len(match) != 2 {
		t.Fatal("missing desktop startup URL")
	}
	updates := httptest.NewServer(http.NotFoundHandler())
	defer updates.Close()
	root := t.TempDir()
	backend, err := startDesktopBackend(context.Background(), &config.Config{
		Mode: config.ModeDesktop, Port: "0", Environment: "test",
		DatabasePath:     filepath.Join(root, "test.db"),
		ProjectRepoRoot:  filepath.Join(root, "repos"),
		AppDataDir:       filepath.Join(root, "appdata"),
		UpdateServiceURL: updates.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Shutdown()
	backendURL, err := url.Parse(backend.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := desktopAssetProxy(backendURL)
	// Exercise clearing the last pin through the real backend and desktop proxy.
	unpin := httptest.NewRequest(http.MethodPost, "/ui/preferences", io.NopCloser(strings.NewReader(`{"pinned_project_ids":[]}`)))
	unpin.ContentLength = 0
	unpin.Header.Set("Content-Type", "application/json")
	unpin.Header.Set("X-Preference-User-ID", models.BootstrapUserID)
	saved := httptest.NewRecorder()
	proxy.ServeHTTP(saved, unpin)
	if saved.Code != http.StatusNoContent {
		t.Fatalf("desktop unpin returned %d: %s", saved.Code, saved.Body.String())
	}
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "wails://localhost"+string(match[1]), nil))
	if response.Code != http.StatusOK {
		t.Fatalf("desktop startup returned %d (Location %q), want a document without a native-scheme redirect", response.Code, response.Header().Get("Location"))
	}
	body, err := io.ReadAll(response.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{`id="main-content"`, `id="desktop-project-titlebar"`, `/wails/runtime.js`} {
		if !strings.Contains(string(body), marker) {
			t.Errorf("startup document missing %s", marker)
		}
	}
	// Startup reserves the built-in provider independently of guest access.
	store := teststores.OpenBackend(t, filepath.Join(root, "test.db"), nil)
	defer store.Close()
	providers, err := store.Stores().LLMConfigs.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || !providers[0].Builtin || providers[0].Guest || providers[0].PresetSlug != "openvibely" {
		t.Fatalf("expected one built-in OpenVibely provider with guest access disabled: %+v", providers)
	}

}

func TestDesktopWindowProxiesEphemeralBackendWithPersistentStorage(t *testing.T) {
	content, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read desktop main.go: %v", err)
	}
	proxyContent, err := os.ReadFile("desktop_proxy.go")
	if err != nil {
		t.Fatalf("read desktop proxy: %v", err)
	}
	source := string(content) + "\n" + string(proxyContent)
	if !strings.Contains(source, `application.WebviewWindowOptions{`) || !strings.Contains(source, `URL:       "/tasks/new",`) || !strings.Contains(source, `httputil.NewSingleHostReverseProxy(backendURL)`) || !strings.Contains(source, `proxy.FlushInterval = -1`) {
		t.Fatal("desktop launcher must keep loading the server UI through a Wails WebView window")
	}
	for _, disallowed := range []string{`DataPath:`, `PrivateMode`, `Incognito`, `Ephemeral`, `ClearBrowsingData`} {
		if strings.Contains(source, disallowed) {
			t.Fatalf("desktop launcher appears to override persistent WebView storage with %s", disallowed)
		}
	}
}

func TestRegisterDesktopUpdaterBinding(t *testing.T) {
	tests := []struct {
		name            string
		goos            string
		wantApplication events.ApplicationEventType
		wantWindow      events.WindowEventType
	}{
		{name: "Windows waits for native WebView navigation", goos: "windows", wantWindow: events.Windows.WebViewNavigationCompleted},
		{name: "Linux binds during application startup", goos: "linux", wantApplication: events.Common.ApplicationStarted},
		{name: "macOS binds during application startup", goos: "darwin", wantApplication: events.Common.ApplicationStarted},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var gotApplication events.ApplicationEventType
			var gotWindow events.WindowEventType
			var applicationCallback func(*application.ApplicationEvent)
			var windowCallback func(*application.WindowEvent)
			var deferredBind func()
			binds := 0
			registerDesktopUpdaterBinding(
				test.goos,
				func(event events.ApplicationEventType, callback func(*application.ApplicationEvent)) func() {
					gotApplication, applicationCallback = event, callback
					return func() {}
				},
				func(event events.WindowEventType, callback func(*application.WindowEvent)) func() {
					gotWindow, windowCallback = event, callback
					return func() {}
				},
				func(callback func()) { deferredBind = callback },
				func() { binds++ },
			)
			if gotApplication != test.wantApplication || gotWindow != test.wantWindow {
				t.Fatalf("registered application event %d and window event %d, want %d and %d", gotApplication, gotWindow, test.wantApplication, test.wantWindow)
			}
			if applicationCallback != nil {
				applicationCallback(nil)
			}
			if windowCallback != nil {
				windowCallback(nil)
			}
			if test.goos == "windows" {
				if binds != 0 || deferredBind == nil {
					t.Fatalf("Windows bind ran before native callback deferral: binds=%d deferred=%v", binds, deferredBind != nil)
				}
				deferredBind()
			} else if deferredBind != nil {
				t.Fatal("non-Windows updater binding unexpectedly used native callback deferral")
			}
			if binds != 1 {
				t.Fatalf("updater bind callback count = %d, want 1", binds)
			}
		})
	}
}

func TestRunDesktopLaunchesNativeWindow(t *testing.T) {
	cfg := &config.Config{Mode: config.ModeDesktop}

	started := false
	launched := false
	shutdownCalled := false
	launchedURL := ""

	err := runDesktop(
		cfg,
		func(context.Context, *config.Config) (*desktopBackend, error) {
			started = true
			return &desktopBackend{
				BaseURL: "http://127.0.0.1:43210",
				Shutdown: func() {
					shutdownCalled = true
				},
			}, nil
		},
		func(url string, onShutdown func(), _ *update.Coordinator) error {
			launched = true
			launchedURL = url
			onShutdown()
			return nil
		},
	)
	if err != nil {
		t.Fatalf("runDesktop returned error: %v", err)
	}
	if !started {
		t.Fatalf("expected backend start to be called")
	}
	if !launched {
		t.Fatalf("expected native window launcher to be called")
	}
	if launchedURL != "http://127.0.0.1:43210" {
		t.Fatalf("expected launcher URL to be backend base URL, got %q", launchedURL)
	}
	if !shutdownCalled {
		t.Fatalf("expected backend shutdown to be called")
	}
}

func TestRunDesktopStartFailure(t *testing.T) {
	cfg := &config.Config{Mode: config.ModeDesktop}

	startErr := errors.New("boom")
	launched := false

	err := runDesktop(
		cfg,
		func(context.Context, *config.Config) (*desktopBackend, error) {
			return nil, startErr
		},
		func(string, func(), *update.Coordinator) error {
			launched = true
			return nil
		},
	)
	if !errors.Is(err, startErr) {
		t.Fatalf("expected start error, got %v", err)
	}
	if launched {
		t.Fatalf("expected launcher not to run when backend fails")
	}
}

func TestRunDesktopIgnoresNativeWindowErrorAfterUpdaterShutdown(t *testing.T) {
	cfg := &config.Config{Mode: config.ModeDesktop}
	launchErr := errors.New("webview stopped during initialization")
	shutdownCalled := false

	err := runDesktop(
		cfg,
		func(context.Context, *config.Config) (*desktopBackend, error) {
			return &desktopBackend{
				BaseURL: "http://127.0.0.1:43210",
				Shutdown: func() {
					shutdownCalled = true
				},
			}, nil
		},
		func(_ string, onShutdown func(), _ *update.Coordinator) error {
			onShutdown()
			return launchErr
		},
	)
	if err != nil {
		t.Fatalf("runDesktop returned an error after updater shutdown: %v", err)
	}
	if !shutdownCalled {
		t.Fatal("expected backend shutdown to be called")
	}
}

func TestRunDesktopReturnsNativeWindowErrorWithoutShutdown(t *testing.T) {
	cfg := &config.Config{Mode: config.ModeDesktop}
	launchErr := errors.New("webview failed")

	err := runDesktop(
		cfg,
		func(context.Context, *config.Config) (*desktopBackend, error) {
			return &desktopBackend{BaseURL: "http://127.0.0.1:43210"}, nil
		},
		func(string, func(), *update.Coordinator) error {
			return launchErr
		},
	)
	if !errors.Is(err, launchErr) {
		t.Fatalf("runDesktop error = %v, want native window error", err)
	}
}

func TestLoadDesktopConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.env"
	if err := os.WriteFile(path, []byte("OPENVIBELY_APP_DATA_DIR=/tmp/shared-openvibely\n"), 0o644); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	t.Setenv("OPENVIBELY_DESKTOP_CONFIG_FILE", path)
	unsetEnv(t, "OPENVIBELY_APP_DATA_DIR")

	loadDesktopConfigFile()

	if got := os.Getenv("OPENVIBELY_APP_DATA_DIR"); got != "/tmp/shared-openvibely" {
		t.Fatalf("OPENVIBELY_APP_DATA_DIR=%q", got)
	}
}

func TestSetDesktopOAuthDefaults(t *testing.T) {
	t.Run("defaults oauth redirect mode to auto when unset", func(t *testing.T) {
		unsetEnv(t, "OAUTH_REDIRECT_MODE")
		unsetEnv(t, "OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS")

		setDesktopOAuthDefaults()

		if got := os.Getenv("OAUTH_REDIRECT_MODE"); got != "auto" {
			t.Fatalf("expected OAUTH_REDIRECT_MODE=auto, got %q", got)
		}
		if got := os.Getenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS"); got != "true" {
			t.Fatalf("expected desktop private model endpoints to be enabled, got %q", got)
		}
	})

	t.Run("does not override explicitly configured oauth redirect mode", func(t *testing.T) {
		t.Setenv("OAUTH_REDIRECT_MODE", "hosted")
		t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "false")

		setDesktopOAuthDefaults()

		if got := os.Getenv("OAUTH_REDIRECT_MODE"); got != "hosted" {
			t.Fatalf("expected OAUTH_REDIRECT_MODE to stay hosted, got %q", got)
		}
		if got := os.Getenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS"); got != "false" {
			t.Fatalf("expected explicit private endpoint policy to remain false, got %q", got)
		}
	})
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	old, had := os.LookupEnv(key)
	if had {
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("failed to unset %s: %v", key, err)
		}
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
			return
		}
		_ = os.Unsetenv(key)
	})
}

func TestDesktopProxyMarksNativeWindowRequests(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.Header.Get("X-OpenVibely-Native-Window")))
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	proxy := desktopAssetProxy(target)
	for _, path := range []string{"/chat", "/alerts", "/tasks/example"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Body.String() != "1" {
			t.Fatalf("native request %s missing marker: %q", path, rec.Body.String())
		}
		if req.Header.Get("X-OpenVibely-Native-Window") != "" {
			t.Fatal("proxy mutated original request headers")
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/chat", nil)
	backend.Config.Handler.ServeHTTP(rec, req)
	if rec.Body.String() != "" {
		t.Fatal("direct browser request must not have native marker")
	}
}

func TestDesktopPackagedHelperInvalidMetadataReturns(t *testing.T) {
	for _, command := range []string{update.ExecutableUpdateHelperCommand, update.AppBundleUpdateHelperCommand} {
		t.Run(command, func(t *testing.T) {
			current := filepath.Join(t.TempDir(), "current")
			args := []string{"desktop", command, "--parent-pid", "99999999", "--current", current,
				"--staged", current + ".openvibely-new", "--backup", current + ".openvibely-backup",
				"--previous-version", "0.5.0", "--expected-version", "0.6.0", "--outcome-id", "invalid-metadata"}
			handled, err := runPackagedUpdateHelperCommand(context.Background(), args, strings.NewReader(`{}`))
			if !handled || err == nil || !strings.Contains(err.Error(), "relaunch metadata") {
				t.Fatalf("handled=%t err=%v", handled, err)
			}
		})
	}
	handled, err := runPackagedUpdateHelperCommand(context.Background(), []string{"desktop"}, nil)
	if handled || err != nil {
		t.Fatalf("normal startup: handled=%t err=%v", handled, err)
	}
}
