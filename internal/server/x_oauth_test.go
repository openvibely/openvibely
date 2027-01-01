package server

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func xTestConfig(t *testing.T) *config.Config {
	for _, key := range []string{"OV_X_GRANT_KEY", "OV_X_REDIRECT_URI", "APP_BASE_URL"} {
		t.Setenv(key, "")
	}
	t.Setenv(localBackendEnv, "on")
	t.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "true")
	return &config.Config{
		Mode: config.ModeDesktop, AuthMode: auth.AuthModeDisabled, Port: "0",
		AppDataDir: filepath.Join(t.TempDir(), "data"), Environment: "test",
		UpdateServiceURL: mockUpdateServiceURL(t),
	}
}

const xAccountsPath = "/channels/x/accounts?project_id=default"
const xStartPath = "/channels/x/oauth/start?project_id=default"

func xRequest(t *testing.T, inst *Instance, path string, status int, host, origin string) (http.Header, string) {
	t.Helper()
	method, body := http.MethodGet, ""
	if path == xStartPath {
		method, body = http.MethodPost, `{"Client":"fixture","AppCap":50,"Cap":25,"Estimate":1}`
	}
	req, err := http.NewRequestWithContext(t.Context(), method, inst.BaseURL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Host", "wrong.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	if host != "" {
		req.Host = host
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, status, res.StatusCode, string(b))
	return res.Header, string(b)
}

func TestStartXOnboarding(t *testing.T) {
	cfg := xTestConfig(t)
	inst, err := startTestServer(t, t.Context(), cfg)
	require.NoError(t, err)
	defer inst.Shutdown()
	_, page := xRequest(t, inst, "/channels?project_id="+models.AllProjectsID, 200, "", "")
	_, form, ok := strings.Cut(page, `data-x-form`)
	require.True(t, ok)
	form, _, _ = strings.Cut(form, "</form>")
	require.Contains(t, form, `type="hidden" name="project" value="`+models.AllProjectsID+`"`)
	require.Contains(t, form, `data-x-callback`)
	headers, b := xRequest(t, inst, xAccountsPath, 200, "", "")
	require.JSONEq(t, "[]", b)
	callback := inst.BaseURL + "/channels/x/oauth/callback"
	require.Equal(t, callback, headers.Get("X-OV-X-Callback"))
	require.Empty(t, headers.Get("X-OV-X-Setup-Error"))
	xRequest(t, inst, xStartPath, 403, "wrong.example", "")
	xRequest(t, inst, xStartPath, 403, "", "https://wrong.example")
	_, body := xRequest(t, inst, xStartPath, 200, "", inst.BaseURL)
	var reply struct{ URL string }
	require.NoError(t, json.Unmarshal([]byte(body), &reply))
	u, err := url.Parse(reply.URL)
	require.NoError(t, err)
	require.Equal(t, callback, u.Query().Get("redirect_uri"))
	require.NotEmpty(t, u.Query().Get("code_challenge"))
}

func TestStartXKeyPersistence(t *testing.T) {
	cfg := xTestConfig(t)
	inst, err := startTestServer(t, t.Context(), cfg)
	require.NoError(t, err)
	inst.Shutdown()
	path := filepath.Join(cfg.AppDataDir, xKeyFile)
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	key, err := os.ReadFile(path)
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(string(key))
	require.NoError(t, err)
	require.Len(t, raw, 32)
	// Install a disabled account so no network worker can contact X.
	backend := teststores.OpenBackend(t, cfg.DatabasePath, nil)
	db := backend.Stores().ChannelConnections.(persistence.XStore)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	block, err := aes.NewCipher(raw)
	require.NoError(t, err)
	vault, err := cipher.NewGCMWithRandomNonce(block)
	require.NoError(t, err)
	label := "app/" + models.DefaultOrgID + "/app"
	g := persistence.XGrant{
		C: channel.Connection{
			ID: "idle", Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID,
			Account: "11", DisplayName: "fixture", Config: `{"Scopes":["tweet.read"]}`,
		},
		App:    vault.Seal(nil, nil, []byte(`{}`), []byte(label)),
		Token:  vault.Seal(nil, nil, []byte(`{"access_token":"fixture-access","refresh_token":"fixture-refresh","Until":4102444800,"scope":"tweet.read"}`), []byte(label+"/idle/11")),
		AppCap: 500, Cap: 50, Estimate: 1,
	}
	require.NoError(t, db.XCommit(ctx, "default", g, false, false))
	require.NoError(t, db.XSwitch(ctx, "default", "idle", 1, "disable"))
	require.NoError(t, backend.Close())
	check := func(problem string) {
		t.Helper()
		inst, err := startTestServer(t, t.Context(), cfg)
		require.NoError(t, err)
		defer inst.Shutdown()
		h, b := xRequest(t, inst, xAccountsPath, 200, "", "")
		require.Contains(t, b, "fixture")
		require.NotContains(t, b, "fixture-access")
		if problem == "" {
			require.Empty(t, h.Get("X-OV-X-Setup-Error"))
			return
		}
		require.Contains(t, h.Get("X-OV-X-Setup-Error"), problem)
		_, msg := xRequest(t, inst, xStartPath, 503, "", "")
		require.Contains(t, msg, problem)
	}
	check("")
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, key, saved)
	require.NoError(t, os.WriteFile(path, []byte("broken"), 0600))
	check("Invalid X encryption key")
	saved, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "broken", string(saved))
	require.NoError(t, os.Remove(path))
	check("Restore x-grant.key")
	require.NoFileExists(t, path)
	t.Setenv("OV_X_GRANT_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	check("Cannot decrypt")
	t.Setenv("OV_X_GRANT_KEY", string(key))
	check("")
	require.NoFileExists(t, path)
	backend = teststores.OpenBackend(t, cfg.DatabasePath, nil)
	after, err := backend.Stores().ChannelConnections.(persistence.XStore).XLoad(ctx, "idle")
	require.NoError(t, err)
	require.Equal(t, g.App, after.App)
	require.Equal(t, g.Token, after.Token)
}

func TestStartXDeployment(t *testing.T) {
	cfg := xTestConfig(t)
	cfg.Mode = config.ModeServer
	cfg.AppBaseURL = "https://server.example/"
	t.Setenv("OV_X_GRANT_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	inst, err := startTestServer(t, t.Context(), cfg)
	require.NoError(t, err)
	defer inst.Shutdown()
	h, _ := xRequest(t, inst, xAccountsPath, 200, "", "")
	require.Equal(t, "https://server.example/channels/x/oauth/callback", h.Get("X-OV-X-Callback"))
	xRequest(t, inst, xStartPath, 403, "server.example", "https://server.example")
	inst.Shutdown()
	cfg.AuthTrustedProxies = "127.0.0.1/32"
	t.Setenv("OV_X_REDIRECT_URI", "https://public.example:443/channels/x/oauth/callback")
	inst, err = startTestServer(t, t.Context(), cfg)
	require.NoError(t, err)
	defer inst.Shutdown()
	h, _ = xRequest(t, inst, xAccountsPath, 200, "", "")
	require.Equal(t, os.Getenv("OV_X_REDIRECT_URI"), h.Get("X-OV-X-Callback"))
	xRequest(t, inst, xStartPath, 403, "public.example:8443", "https://public.example")
	xRequest(t, inst, xStartPath, 403, "public.example", "https://public.example:8443")
	xRequest(t, inst, xStartPath, 403, "public.example", "https://public.example/")
	xRequest(t, inst, xStartPath, 200, "public.example:443", "https://public.example")
	_, body := xRequest(t, inst, xStartPath, 200, "public.example", "https://public.example")
	var reply struct{ URL string }
	require.NoError(t, json.Unmarshal([]byte(body), &reply))
	u, err := url.Parse(reply.URL)
	require.NoError(t, err)
	require.Equal(t, os.Getenv("OV_X_REDIRECT_URI"), u.Query().Get("redirect_uri"))
	require.NoFileExists(t, filepath.Join(cfg.AppDataDir, xKeyFile))
}

func TestStartXSetupProblems(t *testing.T) {
	for _, tc := range []struct{ name, env, value, problem string }{
		{"malformed key", "OV_X_GRANT_KEY", "invalid", "Invalid X encryption key"},
		{"insecure callback", "OV_X_REDIRECT_URI", "http://example.org/channels/x/oauth/callback", "OV_X_REDIRECT_URI"},
		{"paused", localBackendEnv, "off", "Local services are paused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := xTestConfig(t)
			t.Setenv(tc.env, tc.value)
			inst, err := startTestServer(t, t.Context(), cfg)
			require.NoError(t, err)
			defer inst.Shutdown()
			h, b := xRequest(t, inst, xAccountsPath, 200, "", "")
			require.JSONEq(t, "[]", b)
			require.Contains(t, h.Get("X-OV-X-Setup-Error"), tc.problem)
			_, msg := xRequest(t, inst, xStartPath, 503, "", "")
			require.Contains(t, msg, tc.problem)
		})
	}
}

func TestXGrantKeyConcurrentCreation(t *testing.T) {
	t.Setenv("OV_X_GRANT_KEY", "")
	dir := t.TempDir()
	type result struct {
		key string
		err error
	}
	results := make(chan result, 8)
	for range cap(results) {
		go func() { k, err := xGrantKey(dir, false); results <- result{k, err} }()
	}
	for range cap(results) {
		r := <-results
		require.NoError(t, r.err)
		saved, err := xGrantKey(dir, true)
		require.NoError(t, err)
		require.Equal(t, saved, r.key)
	}
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(filepath.Join(dir, xKeyFile), 0644))
		_, err = xGrantKey(dir, false)
		require.ErrorContains(t, err, "0600")
	}
}
