package service

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

type githubRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn githubRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestResolveRepoUsesUpstreamWhenOriginMissing(t *testing.T) {
	ctx := context.Background()
	repoDir := createTestGitRepo(t)
	cmd := exec.Command("git", "remote", "add", "upstream", "git@github.com:openvibely/openvibely.git")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("add upstream: %v\n%s", err, out)
	}

	svc := NewGitHubService(nil, "", "", "", "")
	got, err := svc.ResolveRepo(ctx, "", repoDir)
	if err != nil {
		t.Fatalf("ResolveRepo returned error: %v", err)
	}
	if got.FullName != "openvibely/openvibely" {
		t.Fatalf("expected upstream GitHub repo, got %+v", got)
	}
}

func TestResolveRepoFallsBackToFirstGitHubRemote(t *testing.T) {
	ctx := context.Background()
	repoDir := createTestGitRepo(t)
	cmd := exec.Command("git", "remote", "add", "mirror", "https://gitlab.com/example/not-this.git")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("add mirror: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "remote", "add", "fork", "https://github.com/example/fork.git")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("add fork: %v\n%s", err, out)
	}

	svc := NewGitHubService(nil, "", "", "", "")
	got, err := svc.ResolveRepo(ctx, "", repoDir)
	if err != nil {
		t.Fatalf("ResolveRepo returned error: %v", err)
	}
	if got.FullName != "example/fork" {
		t.Fatalf("expected fallback GitHub remote, got %+v", got)
	}
}

func TestParseGitHubRepoURL(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantOwner string
		wantRepo  string
		wantHTML  string
		wantErr   bool
	}{
		{name: "https", raw: "https://github.com/openvibely/openvibely", wantOwner: "openvibely", wantRepo: "openvibely"},
		{name: "https .git", raw: "https://github.com/openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely"},
		{name: "ssh short", raw: "git@github.com:openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely"},
		{name: "ssh url", raw: "ssh://git@github.com/openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely"},
		{name: "owner repo", raw: "openvibely/openvibely", wantOwner: "openvibely", wantRepo: "openvibely"},
		{name: "enterprise https", raw: "https://github.example.com/openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely", wantHTML: "https://github.example.com/openvibely/openvibely"},
		{name: "enterprise https default port", raw: "https://github.example.com:443/openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely", wantHTML: "https://github.example.com/openvibely/openvibely"},
		{name: "enterprise https non-default port", raw: "https://github.example.com:8443/openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely", wantHTML: "https://github.example.com:8443/openvibely/openvibely"},
		{name: "http custom port canonicalizes to https default authority", raw: "http://github.example.com:8080/openvibely/openvibely.git", wantOwner: "openvibely", wantRepo: "openvibely", wantHTML: "https://github.example.com/openvibely/openvibely"},
		{name: "invalid shape", raw: "https://github.com/openvibely", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseGitHubRepoURL(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tt.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.raw, err)
			}
			if got.Owner != tt.wantOwner || got.Name != tt.wantRepo {
				t.Fatalf("unexpected parse result: owner=%q repo=%q", got.Owner, got.Name)
			}
			wantHTML := tt.wantHTML
			if wantHTML == "" {
				wantHTML = "https://github.com/" + tt.wantOwner + "/" + tt.wantRepo
			}
			if got.HTMLURL != wantHTML {
				t.Fatalf("unexpected HTML URL: %s", got.HTMLURL)
			}
			if got.CloneURL != got.HTMLURL+".git" {
				t.Fatalf("unexpected clone URL: %s", got.CloneURL)
			}
		})
	}
}

func TestConfigureGitHubRepoEndpoint_DefaultAndExplicitOverride(t *testing.T) {
	publicRepo, err := ParseGitHubRepoURL("https://github.com/openvibely/openvibely")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGitHubRepoEndpoint(&publicRepo, ""); err != nil {
		t.Fatalf("blank endpoint: %v", err)
	}
	if got := githubAPIBaseURLForRepo(&publicRepo, defaultGitHubAPIBaseURL); got != defaultGitHubAPIBaseURL {
		t.Fatalf("blank endpoint resolved to %q", got)
	}

	if err := ConfigureGitHubRepoEndpoint(&publicRepo, "https://api.github.com/"); err != nil {
		t.Fatalf("explicit public endpoint: %v", err)
	}
	if publicRepo.APIBaseURL != "" {
		t.Fatalf("public endpoint should normalize to implicit default, got %q", publicRepo.APIBaseURL)
	}

	publicHostDefaultPort, err := ParseGitHubRepoURL("https://github.com:443/openvibely/openvibely")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGitHubRepoEndpoint(&publicHostDefaultPort, ""); err != nil {
		t.Fatalf("github.com on the default HTTPS port: %v", err)
	}

	publicHostCustomPort, err := ParseGitHubRepoURL("https://github.com:8443/openvibely/openvibely")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGitHubRepoEndpoint(&publicHostCustomPort, ""); err == nil {
		t.Fatal("github.com on a non-default port must not use the implicit public API endpoint")
	}

	enterpriseRepo, err := ParseGitHubRepoURL("https://github.example.com/acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGitHubRepoEndpoint(&enterpriseRepo, "https://github.example.com/api/v3/"); err != nil {
		t.Fatalf("enterprise endpoint: %v", err)
	}
	if enterpriseRepo.APIBaseURL != "https://github.example.com/api/v3" {
		t.Fatalf("normalized endpoint = %q", enterpriseRepo.APIBaseURL)
	}
	for _, endpoint := range []string{
		"http://github.example.com/api/v3",
		"https://token@github.example.com/api/v3",
		"https://other.example.com/api/v3",
		"https://github.example.com/api/v3?token=secret",
	} {
		if err := ConfigureGitHubRepoEndpoint(&enterpriseRepo, endpoint); err == nil {
			t.Fatalf("expected endpoint %q to be rejected", endpoint)
		}
	}
}

func TestConfigureGitHubRepoEndpointForProject_PreservesRepositoryPortScope(t *testing.T) {
	target, err := ParseGitHubRepoURL("https://github.example.com:8443/acme/sibling")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGitHubRepoEndpointForProject(&target, target.HTMLURL, "https://github.example.com:8443/acme/widgets", "https://github.example.com:8443/api/v3"); err != nil {
		t.Fatalf("same authority endpoint: %v", err)
	}
	if target.APIBaseURL != "https://github.example.com:8443/api/v3" {
		t.Fatalf("API endpoint = %q", target.APIBaseURL)
	}

	foreignPort, err := ParseGitHubRepoURL("https://github.example.com:9443/acme/sibling")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGitHubRepoEndpointForProject(&foreignPort, foreignPort.HTMLURL, "https://github.example.com:8443/acme/widgets", "https://github.example.com:8443/api/v3"); err == nil {
		t.Fatal("expected a different repository port to be rejected")
	}
}

func TestGitHubDefaultBranch_UsesRepositoryEndpointOverride(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer enterprise-pat" {
			t.Fatalf("unexpected authorization header %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
	}))
	defer server.Close()

	svc := newPATGitHubService(t, "https://api.github.com")
	if err := svc.settingsRepo.Set(ctx, GitHubSettingPAT, "enterprise-pat"); err != nil {
		t.Fatal(err)
	}
	repo := &GitHubRepoRef{Owner: "acme", Name: "widgets", APIBaseURL: server.URL + "/api/v3"}
	branch, err := svc.DefaultBranch(ctx, repo)
	if err != nil {
		t.Fatalf("DefaultBranch: %v", err)
	}
	if branch != "main" || gotPath != "/api/v3/repos/acme/widgets" {
		t.Fatalf("branch=%q path=%q", branch, gotPath)
	}
}

func TestNormalizeGitHubAuthMode(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "pat", want: GitHubAuthModePAT},
		{in: "PAT", want: GitHubAuthModePAT},
		{in: "app", want: GitHubAuthModeApp},
		{in: "APP", want: GitHubAuthModeApp},
		{in: "", want: GitHubAuthModePAT},
		{in: "unknown", want: GitHubAuthModePAT},
	}

	for _, tt := range tests {
		if got := NormalizeGitHubAuthMode(tt.in); got != tt.want {
			t.Fatalf("NormalizeGitHubAuthMode(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestGitHubTokenEnvForURL_ScopesCredentialToExplicitHost(t *testing.T) {
	env := gitHubTokenEnvForURL("enterprise-token", "https://github.example.com/acme/widgets.git")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "GIT_CONFIG_KEY_0=http.https://github.example.com/.extraheader") {
		t.Fatalf("credential scope missing Enterprise host: %s", joined)
	}
	if strings.Contains(joined, "http.https://github.com/.extraheader") {
		t.Fatalf("Enterprise token must not be scoped to public GitHub: %s", joined)
	}
}

func TestGitHubTokenEnv_UsesBasicAuthHeader(t *testing.T) {
	env := gitHubTokenEnvForURL("ghp_example", defaultGitHubWebBaseURL)
	var headerVal string
	for _, item := range env {
		if strings.HasPrefix(item, "GIT_CONFIG_VALUE_0=") {
			headerVal = strings.TrimPrefix(item, "GIT_CONFIG_VALUE_0=")
			break
		}
	}
	if headerVal == "" {
		t.Fatal("expected GIT_CONFIG_VALUE_0 to be set")
	}
	if !strings.HasPrefix(headerVal, "AUTHORIZATION: Basic ") {
		t.Fatalf("expected Basic auth header, got %q", headerVal)
	}
	encoded := strings.TrimPrefix(headerVal, "AUTHORIZATION: Basic ")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("failed decoding header token: %v", err)
	}
	if string(raw) != "x-access-token:ghp_example" {
		t.Fatalf("unexpected decoded auth payload: %q", string(raw))
	}
}

func TestGitAuthEnvForRepo_PATMode(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_repo_scoped"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	cmd := exec.Command("git", "remote", "add", "origin", "https://github.com/openvibely/openvibely.git")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add origin failed: %v\n%s", err, out)
	}

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	env := svc.GitAuthEnvForRepo(ctx, repoDir)
	if len(env) == 0 {
		t.Fatal("expected auth env for github repo in PAT mode")
	}

	var headerVal string
	for _, item := range env {
		if strings.HasPrefix(item, "GIT_CONFIG_VALUE_0=") {
			headerVal = strings.TrimPrefix(item, "GIT_CONFIG_VALUE_0=")
			break
		}
	}
	if !strings.Contains(headerVal, "Basic ") {
		t.Fatalf("expected Basic header, got %q", headerVal)
	}
}

func TestEnsureGitSSLConfig(t *testing.T) {
	t.Run("already configured with GIT_SSL_CAINFO", func(t *testing.T) {
		env := []string{"GIT_SSL_CAINFO=/custom/ca.pem", "OTHER=value"}
		result := ensureGitSSLConfig(env)
		if len(result) != 2 {
			t.Fatalf("expected env unchanged when GIT_SSL_CAINFO already set, got %d items", len(result))
		}
		if result[0] != "GIT_SSL_CAINFO=/custom/ca.pem" {
			t.Fatalf("expected GIT_SSL_CAINFO preserved")
		}
	})

	t.Run("already configured with SSL_CERT_FILE", func(t *testing.T) {
		env := []string{"SSL_CERT_FILE=/custom/cert.pem"}
		result := ensureGitSSLConfig(env)
		if len(result) != 1 {
			t.Fatalf("expected env unchanged when SSL_CERT_FILE already set")
		}
	})

	t.Run("adds CA bundle if found or falls back to no-verify", func(t *testing.T) {
		env := []string{"PATH=/usr/bin"}
		result := ensureGitSSLConfig(env)
		// Should either add GIT_SSL_CAINFO or GIT_SSL_NO_VERIFY
		// We can't predict which CA bundle exists on the test system
		foundCAInfo := false
		foundNoVerify := false
		for _, e := range result {
			if strings.HasPrefix(e, "GIT_SSL_CAINFO=") {
				foundCAInfo = true
			}
			if strings.HasPrefix(e, "GIT_SSL_NO_VERIFY=") {
				foundNoVerify = true
			}
		}
		// One of them must be set
		if !foundCAInfo && !foundNoVerify {
			t.Fatal("expected either GIT_SSL_CAINFO or GIT_SSL_NO_VERIFY to be set")
		}
		if foundCAInfo {
			t.Logf("CA bundle found and configured: %v", result)
		} else {
			t.Logf("No CA bundle found, falling back to GIT_SSL_NO_VERIFY")
		}
	})

	t.Run("respects existing GIT_SSL_NO_VERIFY in env", func(t *testing.T) {
		env := []string{"GIT_SSL_NO_VERIFY=false"}
		result := ensureGitSSLConfig(env)
		if len(result) != 1 {
			t.Fatalf("expected env unchanged when GIT_SSL_NO_VERIFY already set")
		}
		if result[0] != "GIT_SSL_NO_VERIFY=false" {
			t.Fatalf("expected GIT_SSL_NO_VERIFY preserved")
		}
	})
}

func TestFormatGitHubAPIError(t *testing.T) {
	t.Run("formats message and nested errors", func(t *testing.T) {
		body := []byte(`{"message":"Validation Failed","errors":[{"resource":"PullRequest","field":"head","code":"invalid","message":"A pull request already exists for openvibely:task/x."}]}`)
		got := formatGitHubAPIError(body)
		if !strings.Contains(got, "Validation Failed") {
			t.Fatalf("expected top-level message, got %q", got)
		}
		if !strings.Contains(got, "A pull request already exists") {
			t.Fatalf("expected nested error detail, got %q", got)
		}
	})

	t.Run("falls back to raw body when not json", func(t *testing.T) {
		got := formatGitHubAPIError([]byte("plain-text-error"))
		if got != "plain-text-error" {
			t.Fatalf("expected raw body fallback, got %q", got)
		}
	})

	t.Run("formats structured error without message", func(t *testing.T) {
		body := []byte(`{"errors":[{"resource":"Reference","field":"ref","code":"already_exists"}]}`)
		if got := formatGitHubAPIError(body); got != "Reference ref already_exists" {
			t.Fatalf("expected synthesized error detail, got %q", got)
		}
	})

	t.Run("falls back to docs url", func(t *testing.T) {
		body := []byte(`{"documentation_url":"https://docs.github.com/rest"}`)
		if got := formatGitHubAPIError(body); got != "https://docs.github.com/rest" {
			t.Fatalf("expected documentation url fallback, got %q", got)
		}
	})

	t.Run("truncates long raw body", func(t *testing.T) {
		body := []byte(strings.Repeat("x", 350))
		got := formatGitHubAPIError(body)
		if len(got) != 303 || !strings.HasSuffix(got, "...") {
			t.Fatalf("expected truncated raw body, got len=%d value=%q", len(got), got)
		}
	})
}

func TestGitHubServiceLowLevelHelpers(t *testing.T) {
	base := t.TempDir()
	inside := filepath.Join(base, "child", "repo")
	outside := filepath.Join(t.TempDir(), "repo")

	if ok, err := isPathWithin(base, inside); err != nil || !ok {
		t.Fatalf("isPathWithin inside = %v, %v", ok, err)
	}
	if ok, err := isPathWithin(base, base); err != nil || !ok {
		t.Fatalf("isPathWithin same path = %v, %v", ok, err)
	}
	if ok, err := isPathWithin(base, outside); err != nil || ok {
		t.Fatalf("isPathWithin outside = %v, %v", ok, err)
	}
	if ok, err := isPathWithin("", inside); err != nil || ok {
		t.Fatalf("isPathWithin blank = %v, %v", ok, err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pemValue := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	escaped := strings.ReplaceAll(pemValue, "\n", `\\n`)
	if parsed, err := parseGitHubAppPrivateKey(escaped); err != nil || parsed.N.Cmp(key.N) != 0 {
		t.Fatalf("parse escaped rsa key = %#v, %v", parsed, err)
	}
	if _, err := parseGitHubAppPrivateKey(""); err == nil {
		t.Fatal("expected empty private key to fail")
	}
	if _, err := parseGitHubAppPrivateKey("not pem"); err == nil {
		t.Fatal("expected invalid PEM to fail")
	}

	svc := NewGitHubService(nil, "1", "slug", pemValue, "")
	if !svc.isConfigured() {
		t.Fatal("expected service app config to be configured")
	}
	partial := NewGitHubService(nil, "1", "", pemValue, "")
	if partial.isConfigured() {
		t.Fatal("expected partial service app config to be incomplete")
	}
}

func TestGitHubServiceConnectionStatusConnectCallbackAndDisconnect(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings

	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingPAT, " ghp_token "))
	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingPATUserLogin, "octocat"))
	patSvc := NewGitHubService(settingsRepo, "", "", "", "")
	status, err := patSvc.GetConnectionStatus(ctx)
	requireNoError(t, err)
	if !status.Configured || !status.Connected || !status.HasPAT || status.AuthMode != GitHubAuthModePAT || status.AccountLogin != "octocat" || status.AccountType != "User" {
		t.Fatalf("unexpected PAT status: %+v", status)
	}
	if _, err := patSvc.ConnectURL(ctx); err == nil || !strings.Contains(err.Error(), "Advanced mode") {
		t.Fatalf("expected PAT connect URL to reject app flow, got %v", err)
	}
	requireNoError(t, patSvc.Disconnect(ctx))
	status, err = patSvc.GetConnectionStatus(ctx)
	requireNoError(t, err)
	if status.Connected || status.HasPAT || status.AccountLogin != "" {
		t.Fatalf("expected PAT disconnect to clear token/login, got %+v", status)
	}

	privateKey, err := rsa.GenerateKey(rand.Reader, 1024)
	requireNoError(t, err)
	privateKeyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/12345" {
			t.Fatalf("unexpected GitHub API path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ") {
			t.Fatalf("missing app JWT auth header %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"account":{"login":"openvibely","type":"Organization"}}`))
	}))
	defer server.Close()

	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModeApp))
	appSvc := NewGitHubService(settingsRepo, "42", "openvibely-app", privateKeyPEM, "")
	appSvc.apiBaseURL = server.URL
	connectURL, err := appSvc.ConnectURL(ctx)
	requireNoError(t, err)
	if connectURL != "https://github.com/apps/openvibely-app/installations/new" {
		t.Fatalf("unexpected connect URL %q", connectURL)
	}
	if err := appSvc.HandleInstallCallback(ctx, "not-a-number"); err == nil || !strings.Contains(err.Error(), "invalid installation id") {
		t.Fatalf("expected invalid installation id error, got %v", err)
	}
	requireNoError(t, appSvc.HandleInstallCallback(ctx, "12345"))
	status, err = appSvc.GetConnectionStatus(ctx)
	requireNoError(t, err)
	if !status.Configured || !status.Connected || status.InstallationID != "12345" || status.AccountLogin != "openvibely" || status.AccountType != "Organization" {
		t.Fatalf("unexpected app status after install: %+v", status)
	}
	requireNoError(t, appSvc.Disconnect(ctx))
	status, err = appSvc.GetConnectionStatus(ctx)
	requireNoError(t, err)
	if status.Connected || status.InstallationID != "" || status.AccountLogin != "" || status.AccountType != "" {
		t.Fatalf("expected app disconnect to clear installation metadata, got %+v", status)
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCloneProjectRepo_NoPATFallsBackToLocalGitCLI(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	root := t.TempDir()
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}

	svc := NewGitHubService(settingsRepo, "", "", "", root)
	var calls []struct {
		env  []string
		args []string
	}
	svc.runGit = func(_ context.Context, _ string, extraEnv []string, args ...string) ([]byte, error) {
		calls = append(calls, struct {
			env  []string
			args []string
		}{append([]string(nil), extraEnv...), append([]string(nil), args...)})
		return nil, nil
	}

	clonedPath, normalizedURL, err := svc.CloneProjectRepo(ctx, "project-1", "https://github.com/openvibely/openvibely")
	if err != nil {
		t.Fatalf("CloneProjectRepo returned error: %v", err)
	}
	if clonedPath == "" || !strings.HasSuffix(clonedPath, "project-1") {
		t.Fatalf("expected managed clone destination for project id, got %q", clonedPath)
	}
	if normalizedURL != "https://github.com/openvibely/openvibely" {
		t.Fatalf("unexpected normalized URL: %q", normalizedURL)
	}
	if len(calls) != 1 {
		t.Fatalf("expected one local git clone call, got %d", len(calls))
	}
	if got := strings.Join(calls[0].args, " "); got != "clone https://github.com/openvibely/openvibely "+clonedPath {
		t.Fatalf("unexpected git args: %q", got)
	}
	if envContainsPrefix(calls[0].env, "GIT_CONFIG_VALUE_0=") {
		t.Fatalf("local fallback should not inject GitHub auth header, got env %v", calls[0].env)
	}
	assertLocalGitCloneEnv(t, calls[0].env)
}

func TestCloneProjectRepo_NoPATFallbackPreservesSSHCloneURL(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	root := t.TempDir()
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}

	svc := NewGitHubService(settingsRepo, "", "", "", root)
	var gotArgs []string
	var gotEnv []string
	svc.runGit = func(_ context.Context, _ string, extraEnv []string, args ...string) ([]byte, error) {
		gotEnv = append([]string(nil), extraEnv...)
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}

	_, normalizedURL, err := svc.CloneProjectRepo(ctx, "project-ssh", "git@github.com:openvibely/openvibely.git")
	if err != nil {
		t.Fatalf("CloneProjectRepo returned error: %v", err)
	}
	if normalizedURL != "https://github.com/openvibely/openvibely" {
		t.Fatalf("unexpected normalized URL: %q", normalizedURL)
	}
	if len(gotArgs) < 2 || gotArgs[0] != "clone" || gotArgs[1] != "git@github.com:openvibely/openvibely.git" {
		t.Fatalf("expected local fallback to preserve SSH clone URL, got args %v", gotArgs)
	}
	assertLocalGitCloneEnv(t, gotEnv)
}

func TestCloneProjectRepo_PATConfiguredUsesTokenClone(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	root := t.TempDir()
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_configured"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	svc := NewGitHubService(settingsRepo, "", "", "", root)
	var gotEnv []string
	svc.runGit = func(_ context.Context, _ string, extraEnv []string, args ...string) ([]byte, error) {
		gotEnv = append([]string(nil), extraEnv...)
		if len(args) == 0 || args[0] != "clone" {
			t.Fatalf("expected git clone, got %v", args)
		}
		return nil, nil
	}

	if _, _, err := svc.CloneProjectRepo(ctx, "project-token", "https://github.com/openvibely/openvibely"); err != nil {
		t.Fatalf("CloneProjectRepo returned error: %v", err)
	}
	if !envContainsPrefix(gotEnv, "GIT_CONFIG_VALUE_0=AUTHORIZATION: Basic ") {
		t.Fatalf("expected token auth header env, got %v", gotEnv)
	}
}

func TestCloneProjectRepoWithEndpoint_ScopesPATToEnterpriseHost(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatal(err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "enterprise-pat"); err != nil {
		t.Fatal(err)
	}
	svc := NewGitHubService(settingsRepo, "", "", "", t.TempDir())
	var gotEnv []string
	var gotArgs []string
	svc.runGit = func(_ context.Context, _ string, env []string, args ...string) ([]byte, error) {
		gotEnv = append([]string(nil), env...)
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}
	_, normalizedURL, err := svc.CloneProjectRepoWithEndpoint(ctx, "enterprise-project", "https://github.example.com:8443/acme/widgets", "https://github.example.com:8443/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	if normalizedURL != "https://github.example.com:8443/acme/widgets" || len(gotArgs) < 2 || gotArgs[1] != "https://github.example.com:8443/acme/widgets.git" {
		t.Fatalf("url=%q args=%v", normalizedURL, gotArgs)
	}
	joined := strings.Join(gotEnv, "\n")
	if !strings.Contains(joined, "GIT_CONFIG_KEY_0=http.https://github.example.com:8443/.extraheader") || strings.Contains(joined, "http.https://github.example.com/.extraheader") || strings.Contains(joined, "http.https://github.com/.extraheader") {
		t.Fatalf("unexpected credential scope: %s", joined)
	}
}

func TestRecloneProjectRepoAndSaveReplacesManagedCheckout(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingPAT, "pat"))
	root := t.TempDir()
	current := filepath.Join(root, "old-managed")
	requireNoError(t, os.MkdirAll(current, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(current, "old.txt"), []byte("old"), 0o644))
	dest := filepath.Join(root, "project-reclone")
	requireNoError(t, os.MkdirAll(dest, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(dest, "stale.txt"), []byte("stale"), 0o644))

	svc := NewGitHubService(settingsRepo, "", "", "", root)
	svc.nowFn = func() time.Time { return time.Unix(123, 456) }
	var cloneDest string
	svc.runGit = func(_ context.Context, _ string, _ []string, args ...string) ([]byte, error) {
		if len(args) != 3 || args[0] != "clone" {
			t.Fatalf("expected git clone, got %v", args)
		}
		cloneDest = args[2]
		requireNoError(t, os.MkdirAll(cloneDest, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(cloneDest, "fresh.txt"), []byte("fresh"), 0o644))
		return nil, nil
	}

	requireNoError(t, settingsRepo.Set(ctx, GitHubSettingAPIEndpoint, "https://github.example.com/api/v3"))
	var newPath, normalizedURL string
	err := svc.RecloneProjectRepoAndSave(ctx, "project-reclone", current, "https://github.example.com/acme/widgets", func(path, url string) error {
		newPath, normalizedURL = path, url
		return nil
	})
	requireNoError(t, err)
	if newPath != dest || normalizedURL != "https://github.example.com/acme/widgets" {
		t.Fatalf("newPath=%q normalizedURL=%q", newPath, normalizedURL)
	}
	if cloneDest == "" || !strings.Contains(cloneDest, filepath.Join(root, ".tmp")) {
		t.Fatalf("expected clone into temporary root, got %q", cloneDest)
	}
	if _, err := os.Stat(filepath.Join(dest, "fresh.txt")); err != nil {
		t.Fatalf("expected fresh checkout at destination: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected stale checkout to be replaced, err=%v", err)
	}
	if _, err := os.Stat(current); !os.IsNotExist(err) {
		t.Fatalf("expected old managed checkout to be removed, err=%v", err)
	}
}

func TestCloneProjectRepo_LocalGitFallbackFailureIncludesGitFailure(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	root := t.TempDir()
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}

	svc := NewGitHubService(settingsRepo, "", "", "", root)
	svc.runGit = func(_ context.Context, _ string, _ []string, _ ...string) ([]byte, error) {
		return nil, fmt.Errorf("git clone failed: authentication required")
	}

	_, _, err := svc.CloneProjectRepo(ctx, "project-fail", "https://github.com/openvibely/openvibely")
	if err == nil {
		t.Fatal("expected clone error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "GitHub auth was unavailable") {
		t.Fatalf("expected auth fallback context in error, got %q", msg)
	}
	if !strings.Contains(msg, "github personal access token is not configured") {
		t.Fatalf("expected missing PAT context in error, got %q", msg)
	}
	if !strings.Contains(msg, "local git clone failed") || !strings.Contains(msg, "authentication required") {
		t.Fatalf("expected underlying local git failure in error, got %q", msg)
	}
}

func TestCloneProjectRepo_LocalGitNonCredentialFailureOmitsPATContext(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	root := t.TempDir()
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}

	svc := NewGitHubService(settingsRepo, "", "", "", root)
	svc.runGit = func(_ context.Context, _ string, _ []string, _ ...string) ([]byte, error) {
		return nil, fmt.Errorf("git clone failed: unable to access remote: connection timed out")
	}

	_, _, err := svc.CloneProjectRepo(ctx, "project-network-fail", "https://github.com/openvibely/openvibely")
	if err == nil {
		t.Fatal("expected clone error")
	}
	msg := err.Error()
	if strings.Contains(msg, "github personal access token is not configured") {
		t.Fatalf("non-credential local git failure should not surface missing PAT context, got %q", msg)
	}
	if !strings.Contains(msg, "local git clone failed") || !strings.Contains(msg, "connection timed out") {
		t.Fatalf("expected underlying local git failure in error, got %q", msg)
	}
}

func assertLocalGitCloneEnv(t *testing.T, env []string) {
	t.Helper()
	for _, value := range []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true"} {
		if !envContainsValue(env, value) {
			t.Fatalf("expected non-interactive local git fallback env %q, got %v", value, env)
		}
	}
}

func envContainsPrefix(env []string, prefix string) bool {
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return true
		}
	}
	return false
}

func envContainsValue(env []string, value string) bool {
	for _, item := range env {
		if item == value {
			return true
		}
	}
	return false
}

func TestGetPullRequestReturnsHeadRefAndMergedStateFromResolvedRepository(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/openvibely/openvibely-hosted/pulls/4" {
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected configured PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":4,"html_url":"https://github.com/openvibely/openvibely-hosted/pull/4","body":"Existing review notes","state":"closed","merged":true,"head":{"ref":"task/clean-history","repo":{"full_name":"openvibely/openvibely-hosted"}}}`))
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	pr, err := svc.GetPullRequest(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely-hosted"}, 4)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.Number != 4 || pr.Body != "Existing review notes" || pr.State != "closed" || !pr.Merged || pr.HeadRef != "task/clean-history" || pr.HeadRepoFullName != "openvibely/openvibely-hosted" {
		t.Fatalf("unexpected pull request: %#v", pr)
	}
}

func TestGitHubPullRequestJSONOmitsBody(t *testing.T) {
	payload, err := json.Marshal(GitHubPullRequest{Number: 4, Body: "untrusted pull request text"})
	if err != nil {
		t.Fatalf("marshal pull request: %v", err)
	}
	if strings.Contains(string(payload), "untrusted pull request text") || strings.Contains(string(payload), `"Body"`) {
		t.Fatalf("pull request body leaked into JSON: %s", payload)
	}
}

func TestGetPullRequestRetriesTransientGitHubFailures(t *testing.T) {
	svc := newPATGitHubService(t, "https://api.github.test")
	svc.retryPolicy.After = func(time.Duration) <-chan time.Time {
		ready := make(chan time.Time)
		close(ready)
		return ready
	}
	var attempts atomic.Int32
	svc.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch attempts.Add(1) {
		case 1:
			return nil, errors.New("dial tcp: lookup api.github.test: no such host")
		case 2:
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"message":"temporarily unavailable"}`)),
				Request:    req,
			}, nil
		case 3:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"number":4,"state":"open","head":{"ref":"task/retry","sha":"abc123","repo":{"full_name":"openvibely/openvibely"}}}`)),
				Request:    req,
			}, nil
		}
	})}

	pr, err := svc.GetPullRequest(testOrgContext(t), &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, 4)
	if err != nil {
		t.Fatalf("GetPullRequest after transient failures: %v", err)
	}
	if pr.Number != 4 || pr.HeadSHA != "abc123" {
		t.Fatalf("unexpected pull request after retry: %#v", pr)
	}
	if got := attempts.Load(); got != 4 {
		t.Fatalf("GitHub API attempts = %d, want 4", got)
	}
}

func TestPaginatedGitHubJSONRetriesEachPage(t *testing.T) {
	var attempts atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempt := attempts.Add(1)
		if attempt == 1 {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if req.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"id":2}]`))
			return
		}
		w.Header().Set("Link", "<"+server.URL+"/items?page=2>; rel=\"next\"")
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer server.Close()

	svc := NewGitHubService(nil, "", "", "", "")
	svc.retryPolicy.After = func(time.Duration) <-chan time.Time {
		ready := make(chan time.Time)
		close(ready)
		return ready
	}
	items, err := getPaginatedGitHubJSON[struct {
		ID int `json:"id"`
	}](t.Context(), svc, "token", server.URL+"/items", "")
	if err != nil {
		t.Fatalf("getPaginatedGitHubJSON after transient failure: %v", err)
	}
	if len(items) != 2 || items[0].ID != 1 || items[1].ID != 2 {
		t.Fatalf("paginated items = %#v", items)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("paginated GitHub API attempts = %d, want 3", got)
	}
}

func TestCreatePullRequestDoesNotRetryWithoutReplayPermission(t *testing.T) {
	svc := newPATGitHubService(t, "https://api.github.test")
	svc.retryPolicy.After = func(time.Duration) <-chan time.Time {
		ready := make(chan time.Time)
		close(ready)
		return ready
	}
	var attempts atomic.Int32
	svc.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"message":"temporarily unavailable"}`)),
			Request:    req,
		}, nil
	})}

	_, err := svc.CreatePullRequest(testOrgContext(t), &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubCreatePullRequestRequest{
		Title: "Retry safety", Head: "task/retry-safety", Base: "main", Body: "body",
	})
	if err == nil {
		t.Fatal("CreatePullRequest accepted a failed GitHub response")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("GitHub POST attempts = %d, want 1", got)
	}
}

func TestDefaultGitHubSDLCLabelsDoNotUseProductPrefix(t *testing.T) {
	for _, label := range DefaultGitHubSDLCLabels {
		if strings.HasPrefix(label, "openvibely:") {
			t.Fatalf("default GitHub SDLC label must not use openvibely prefix: %q", label)
		}
	}
}

func TestListPullRequestFeedbackFetchesSourcesConcurrentlyAndContinuesPagination(t *testing.T) {
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	var server *httptest.Server
	var active atomic.Int32
	var maxActive atomic.Int32
	entered := make(chan string, 3)
	releaseFirstPages := make(chan struct{})
	otherFirstPagesDone := make(chan struct{}, 2)
	secondPageEntered := make(chan struct{}, 1)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if page == "" {
			current := active.Add(1)
			defer active.Add(-1)
			for {
				maximum := maxActive.Load()
				if current <= maximum || maxActive.CompareAndSwap(maximum, current) {
					break
				}
			}
			entered <- r.URL.Path
			select {
			case <-releaseFirstPages:
			case <-r.Context().Done():
				return
			}
			if r.URL.Path != "/repos/openvibely/openvibely/issues/17/comments" {
				defer func() { otherFirstPagesDone <- struct{}{} }()
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path + ":" + page {
		case "/repos/openvibely/openvibely/issues/17/comments:":
			for range 2 {
				<-otherFirstPagesDone
			}
			w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2&per_page=100>; rel=\"next\"", server.URL, r.URL.Path))
			_, _ = w.Write([]byte(`[{"id":101,"body":"page one","created_at":"2026-01-01T01:00:00Z"}]`))
		case "/repos/openvibely/openvibely/issues/17/comments:2":
			secondPageEntered <- struct{}{}
			_, _ = w.Write([]byte(`[{"id":102,"body":"page two","created_at":"2026-01-01T04:00:00Z"}]`))
		case "/repos/openvibely/openvibely/pulls/17/reviews:":
			_, _ = w.Write([]byte(`[{"id":201,"state":"APPROVED","submitted_at":"2026-01-01T02:00:00Z"}]`))
		case "/repos/openvibely/openvibely/pulls/17/comments:":
			_, _ = w.Write([]byte(`[{"id":301,"body":"review comment","created_at":"2026-01-01T03:00:00Z"}]`))
		default:
			t.Errorf("unexpected GitHub API request: %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer func() {
		cancel()
		server.Close()
	}()

	type result struct {
		feedback []GitHubPullRequestFeedback
		err      error
	}
	resultCh := make(chan result, 1)
	svc := newPATGitHubService(t, server.URL)
	go func() {
		feedback, err := svc.ListPullRequestFeedback(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, 17)
		resultCh <- result{feedback: feedback, err: err}
	}()

	seen := make(map[string]bool, 3)
	for len(seen) < 3 {
		select {
		case path := <-entered:
			seen[path] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for all feedback sources to overlap; entered=%v max_concurrency=%d", seen, maxActive.Load())
		}
	}
	if got := maxActive.Load(); got <= 1 || got > 3 {
		t.Fatalf("maximum source concurrency = %d, want greater than one and no more than three", got)
	}
	close(releaseFirstPages)

	select {
	case <-secondPageEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("paginated feedback source did not continue to its second page")
	}

	select {
	case got := <-resultCh:
		if got.err != nil {
			t.Fatalf("ListPullRequestFeedback: %v", got.err)
		}
		wantIDs := []string{"101", "201", "301", "102"}
		if len(got.feedback) != len(wantIDs) {
			t.Fatalf("feedback length = %d, want %d: %#v", len(got.feedback), len(wantIDs), got.feedback)
		}
		for i, wantID := range wantIDs {
			if got.feedback[i].ID != wantID {
				t.Fatalf("feedback[%d] ID = %q, want %q", i, got.feedback[i].ID, wantID)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListPullRequestFeedback did not return")
	}
}

func TestListPullRequestFeedbackCancelsOutstandingSourcesOnError(t *testing.T) {
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	// Record initial source requests and every retry without blocking handlers.
	entered := make(chan string, 3+httpretry.DefaultMaxRetries)
	returnError := make(chan struct{})
	canceled := make(chan string, 2)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- r.URL.Path
		if strings.HasSuffix(r.URL.Path, "/reviews") {
			<-returnError
			http.Error(w, `{"message":"reviews unavailable"}`, http.StatusInternalServerError)
			return
		}
		<-r.Context().Done()
		canceled <- r.URL.Path
	}))
	defer func() {
		cancel()
		server.Close()
	}()

	type result struct {
		feedback []GitHubPullRequestFeedback
		err      error
	}
	resultCh := make(chan result, 1)
	svc := newPATGitHubService(t, server.URL)
	svc.retryPolicy.After = func(time.Duration) <-chan time.Time {
		ready := make(chan time.Time)
		close(ready)
		return ready
	}
	go func() {
		feedback, err := svc.ListPullRequestFeedback(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, 17)
		resultCh <- result{feedback: feedback, err: err}
	}()

	seen := make(map[string]bool, 3)
	for len(seen) < 3 {
		select {
		case path := <-entered:
			seen[path] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for all feedback sources; entered=%v", seen)
		}
	}
	close(returnError)

	select {
	case got := <-resultCh:
		if got.err == nil || !strings.Contains(got.err.Error(), "reviews unavailable") {
			t.Fatalf("expected reviews API error, got %v", got.err)
		}
		if got.feedback != nil {
			t.Fatalf("expected no partial feedback, got %#v", got.feedback)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListPullRequestFeedback did not return after source error")
	}

	canceledSources := make(map[string]bool, 2)
	for len(canceledSources) < 2 {
		select {
		case path := <-canceled:
			canceledSources[path] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("outstanding sources did not observe cancellation: %v", canceledSources)
		}
	}
}

func TestListPullRequestFeedbackTraversesAllPagesAndSortsMergedSources(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var server *httptest.Server
	var requestsMu sync.Mutex
	requests := map[string]int{}
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected configured PAT bearer auth, got %q", got)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != githubAPIVersionHeaderValue {
			t.Fatalf("expected GitHub API version header, got %q", got)
		}
		page := r.URL.Query().Get("page")
		key := r.URL.Path + ":" + page
		requestsMu.Lock()
		requests[key]++
		requestsMu.Unlock()
		if page == "" {
			w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2&per_page=100>; rel=\"next\", <%s%s?page=2&per_page=100>; rel=\"last\"", server.URL, r.URL.Path, server.URL, r.URL.Path))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path + ":" + page {
		case "/repos/openvibely/openvibely/issues/9/comments:":
			_, _ = w.Write([]byte(`[{"id":101,"body":"issue page one","created_at":"2026-01-01T05:00:00Z"}]`))
		case "/repos/openvibely/openvibely/issues/9/comments:2":
			_, _ = w.Write([]byte(`[{"id":102,"body":"issue page two","created_at":"2026-01-01T01:00:00Z"}]`))
		case "/repos/openvibely/openvibely/pulls/9/reviews:":
			_, _ = w.Write([]byte(`[{"id":201,"body":" ","state":" ","submitted_at":"2026-01-01T02:00:00Z"}]`))
		case "/repos/openvibely/openvibely/pulls/9/reviews:2":
			_, _ = w.Write([]byte(`[{"id":202,"state":"APPROVED","submitted_at":"2026-01-01T04:00:00Z"}]`))
		case "/repos/openvibely/openvibely/pulls/9/comments:":
			_, _ = w.Write([]byte(`[{"id":301,"body":"review comment page one","created_at":"2026-01-01T03:00:00Z"}]`))
		case "/repos/openvibely/openvibely/pulls/9/comments:2":
			_, _ = w.Write([]byte(`[{"id":302,"body":"review comment page two","created_at":"2026-01-01T06:00:00Z"}]`))
		default:
			t.Fatalf("unexpected GitHub API request: %s", r.URL.String())
		}
	}))
	defer server.Close()

	svc := newPATGitHubService(t, server.URL)
	feedback, err := svc.ListPullRequestFeedback(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, 9)
	if err != nil {
		t.Fatalf("ListPullRequestFeedback: %v", err)
	}
	wantIDs := []string{"102", "301", "202", "101", "302"}
	if len(feedback) != len(wantIDs) {
		t.Fatalf("expected %d non-empty feedback items, got %d: %#v", len(wantIDs), len(feedback), feedback)
	}
	for i, wantID := range wantIDs {
		if feedback[i].ID != wantID {
			t.Fatalf("feedback[%d] ID = %q, want %q; feedback=%#v", i, feedback[i].ID, wantID, feedback)
		}
	}
	requestsMu.Lock()
	defer requestsMu.Unlock()
	for _, path := range []string{
		"/repos/openvibely/openvibely/issues/9/comments",
		"/repos/openvibely/openvibely/pulls/9/reviews",
		"/repos/openvibely/openvibely/pulls/9/comments",
	} {
		if requests[path+":"] != 1 || requests[path+":2"] != 1 {
			t.Fatalf("expected one request for both pages of %s, got %#v", path, requests)
		}
	}
}

func TestDevInboxAssignedIssueScanSkipsDetailFetchesForCompleteListEntries(t *testing.T) {
	ctx := testOrgContext(t)
	var listRequests, detailRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/openvibely/openvibely/issues":
			listRequests.Add(1)
			if got := r.URL.Query().Get("assignee"); got != "dev-bot" {
				t.Fatalf("expected assignee dev-bot, got %q", got)
			}
			issues := make([]string, 0, 100)
			for i := 1; i <= 100; i++ {
				issues = append(issues, fmt.Sprintf(`{"number":%d,"html_url":"https://github.com/openvibely/openvibely/issues/%d","title":"Issue %d","body":"Acceptance notes for issue %d","state":"open","user":{"login":"reporter"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"performance"}]}`, i, i, i, i))
			}
			_, _ = w.Write([]byte("[" + strings.Join(issues, ",") + "]"))
		case strings.HasPrefix(r.URL.Path, "/repos/openvibely/openvibely/issues/"):
			detailRequests.Add(1)
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/openvibely/openvibely/issues/42","title":"Explicit read","body":"Explicit body","state":"open"}`))
		default:
			t.Fatalf("unexpected GitHub API path: %s", r.URL.String())
		}
	}))
	defer server.Close()

	handlers := newDevInboxGitHubRuntimeHandlers(t, server.URL)
	out, err := handlers["github_list_assigned_issues"](ctx, json.RawMessage(`{"assignee":"dev-bot","repo_url":"https://github.com/openvibely/openvibely"}`))
	if err != nil {
		t.Fatalf("github_list_assigned_issues: %v", err)
	}
	if got := listRequests.Load(); got != 1 {
		t.Fatalf("assigned issue list requests = %d, want 1", got)
	}
	if got := detailRequests.Load(); got != 0 {
		t.Fatalf("issue detail requests during default list scan = %d, want 0", got)
	}
	if !strings.Contains(out, `"number":100`) || !strings.Contains(out, `"labels":["performance"]`) || !strings.Contains(out, `"assignees":["dev-bot"]`) || !strings.Contains(out, `"detail_required":true`) || !strings.Contains(out, `"complete_for_task_creation":false`) || strings.Contains(out, "Acceptance notes for issue 100") || strings.Contains(out, "body_excerpt") {
		t.Fatalf("compact assigned issue output should be body-free while retaining candidate fields: %s", out)
	}

	_, err = handlers["github_get_issue"](ctx, json.RawMessage(`{"issue_number":42,"repo_url":"https://github.com/openvibely/openvibely"}`))
	if err != nil {
		t.Fatalf("explicit github_get_issue: %v", err)
	}
	if got := detailRequests.Load(); got != 1 {
		t.Fatalf("explicit github_get_issue detail requests = %d, want 1", got)
	}
}

func TestDevInboxAssignedIssueScanDoesNotHydrateListEntries(t *testing.T) {
	ctx := testOrgContext(t)
	var listRequests, detailRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"pat-owner"}`))
		case "/repos/openvibely/openvibely/issues":
			listRequests.Add(1)
			switch r.URL.Query().Get("assignee") {
			case "dev-bot":
				_, _ = w.Write([]byte(`[
					{"number":1,"html_url":"https://github.com/openvibely/openvibely/issues/1","title":"Complete one","body":"Body one","state":"open","assignees":[{"login":"dev-bot"}],"labels":[{"name":"bug"}]},
					{"number":2,"html_url":"https://github.com/openvibely/openvibely/issues/2","title":"Partial two","state":"open","assignees":[{"login":"dev-bot"}],"labels":[{"name":"performance"}]},
					{"number":3,"html_url":"https://github.com/openvibely/openvibely/issues/3","title":"Complete three","body":"Body three","state":"open","assignees":[{"login":"dev-bot"}],"labels":[{"name":"feature"}]}
				]`))
			case "other-bot":
				_, _ = w.Write([]byte(`[
					{"number":2,"html_url":"https://github.com/openvibely/openvibely/issues/2","title":"Partial two again","state":"open","assignees":[{"login":"other-bot"}],"labels":[{"name":"performance"}]},
					{"number":4,"html_url":"https://github.com/openvibely/openvibely/issues/4","title":"Complete four","body":"Body four","state":"open","assignees":[{"login":"other-bot"}],"labels":[{"name":"bug"}]}
				]`))
			case "pat-owner":
				_, _ = w.Write([]byte(`[
					{"number":2,"html_url":"https://github.com/openvibely/openvibely/issues/2","title":"Partial two from PAT scan","state":"open","assignees":[{"login":"pat-owner"}],"labels":[{"name":"performance"}]},
					{"number":5,"html_url":"https://github.com/openvibely/openvibely/issues/5","title":"Complete five","body":"Body five","state":"open","assignees":[{"login":"pat-owner"}],"labels":[{"name":"feature"}]}
				]`))
			default:
				t.Fatalf("unexpected assignee query: %q", r.URL.Query().Get("assignee"))
			}
		case "/repos/openvibely/openvibely/issues/2":
			detailRequests.Add(1)
			_, _ = w.Write([]byte(`{"number":2,"html_url":"https://github.com/openvibely/openvibely/issues/2","title":"Hydrated two","body":"Hydrated acceptance notes","state":"open","assignees":[{"login":"dev-bot"}],"labels":[{"name":"performance"}]}`))
		default:
			t.Fatalf("unexpected GitHub API path: %s", r.URL.String())
		}
	}))
	defer server.Close()

	handlers := newDevInboxGitHubRuntimeHandlers(t, server.URL)
	out, err := handlers["github_list_assigned_issues"](ctx, json.RawMessage(`{"assignee":"dev-bot","repo_url":"https://github.com/openvibely/openvibely"}`))
	if err != nil {
		t.Fatalf("github_list_assigned_issues: %v", err)
	}
	if got := listRequests.Load(); got != 1 {
		t.Fatalf("assigned issue list requests = %d, want 1", got)
	}
	if got := detailRequests.Load(); got != 0 {
		t.Fatalf("issue detail requests during assigned list scan = %d, want 0", got)
	}
	if !strings.Contains(out, `"title":"Partial two"`) || !strings.Contains(out, `"title":"Complete three"`) || strings.Contains(out, "Hydrated acceptance notes") || strings.Contains(out, "Body three") || strings.Contains(out, "body_excerpt") {
		t.Fatalf("compact assigned issue output should retain listed candidate metadata without body text or hydration: %s", out)
	}

	out, err = handlers["github_list_assigned_issues"](ctx, json.RawMessage(`{"assignee":"other-bot","repo_url":"https://github.com/openvibely/openvibely"}`))
	if err != nil {
		t.Fatalf("github_list_assigned_issues for second assignee: %v", err)
	}
	if !strings.Contains(out, `"title":"Partial two again"`) || !strings.Contains(out, `"title":"Complete four"`) || strings.Contains(out, "Body four") {
		t.Fatalf("second assignee output should use listed metadata without body text: %s", out)
	}
	out, err = handlers["github_list_my_assigned_issues"](ctx, json.RawMessage(`{"repo_url":"https://github.com/openvibely/openvibely"}`))
	if err != nil {
		t.Fatalf("github_list_my_assigned_issues: %v", err)
	}
	if !strings.Contains(out, `"title":"Partial two from PAT scan"`) || !strings.Contains(out, `"title":"Complete five"`) || !strings.Contains(out, `"login":"pat-owner"`) || strings.Contains(out, "Body five") {
		t.Fatalf("PAT-owner output should use listed metadata without body text: %s", out)
	}
	if got := listRequests.Load(); got != 3 {
		t.Fatalf("assigned issue list requests after multiple scans = %d, want 3", got)
	}
	if got := detailRequests.Load(); got != 0 {
		t.Fatalf("issue detail requests after assigned list scans = %d, want 0", got)
	}
}

func newDevInboxGitHubRuntimeHandlers(t *testing.T, apiBaseURL string) map[string]chatcontrol.RuntimeActionHandler {
	t.Helper()
	storeEnv := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := storeEnv.Stores.Projects
	project := &models.Project{Name: "Dev Inbox GitHub Runtime", RepoURL: "https://github.com/openvibely/openvibely"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	githubAuthRepo := storeEnv.Stores.GitHubAuth
	for _, login := range []string{"dev-bot", "other-bot"} {
		if err := githubAuthRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: login}); err != nil {
			t.Fatalf("authorize github actor %s: %v", login, err)
		}
	}
	return buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{
		ProjectID:      project.ID,
		ProjectRepo:    projectRepo,
		GitHubAuthRepo: githubAuthRepo,
		GitHub:         newPATGitHubService(t, apiBaseURL),
	})
}

func TestListAssignedIssuesTraversesAllPagesAndFiltersPullRequests(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2&per_page=100>; rel=\"next\"", server.URL, r.URL.Path))
			_, _ = w.Write([]byte(`[{"number":1,"title":"page one issue"},{"number":2,"title":"page one PR","pull_request":{}}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"number":3,"title":"page two PR","pull_request":{}},{"number":4,"title":"page two issue"}]`))
	}))
	defer server.Close()

	issues, err := newPATGitHubService(t, server.URL).ListAssignedIssues(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, "dev-bot")
	if err != nil {
		t.Fatalf("ListAssignedIssues: %v", err)
	}
	if len(issues) != 2 || issues[0].Number != 1 || issues[1].Number != 4 {
		t.Fatalf("expected non-PR issues from both pages, got %#v", issues)
	}
}

func TestFindPullRequestForIssueFindsCrossReferenceOnSecondPage(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2&per_page=100>; rel=\"next\"", server.URL, r.URL.Path))
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"source":{"issue":{"number":42,"html_url":"https://github.com/openvibely/openvibely/pull/42","state":"open","pull_request":{}}}}]`))
	}))
	defer server.Close()

	pr, err := newPATGitHubService(t, server.URL).FindPullRequestForIssue(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, 9)
	if err != nil {
		t.Fatalf("FindPullRequestForIssue: %v", err)
	}
	if pr == nil || pr.Number != 42 {
		t.Fatalf("expected PR #42 from page two, got %#v", pr)
	}
}

func TestPaginatedGitHubGetReturnsSecondPageAPIErrorWithoutPartialResults(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var server *httptest.Server
	var secondPageRequests atomic.Int32
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2&per_page=100>; rel=\"next\"", server.URL, r.URL.Path))
			_, _ = w.Write([]byte(`[{"number":1,"title":"partial issue"}]`))
			return
		}
		secondPageRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"page two exploded"}`))
	}))
	defer server.Close()

	svc := newPATGitHubService(t, server.URL)
	immediate := make(chan time.Time)
	close(immediate)
	svc.retryPolicy.After = func(time.Duration) <-chan time.Time { return immediate }
	issues, err := svc.ListAssignedIssues(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, "dev-bot")
	if err == nil || !strings.Contains(err.Error(), "page two exploded") {
		t.Fatalf("expected decoded page-two API error, got issues=%#v err=%v", issues, err)
	}
	if issues != nil {
		t.Fatalf("expected no partial results after page-two error, got %#v", issues)
	}
	if got, want := secondPageRequests.Load(), int32(httpretry.DefaultMaxRetries+1); got != want {
		t.Fatalf("second-page requests = %d, want initial request plus %d retries", got, httpretry.DefaultMaxRetries)
	}
}

func TestGitHubServicePullRequestAndIssueHTTPActions(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var seenMu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		seenMu.Unlock()
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
			t.Fatalf("missing authorization header for %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/acme/widgets/pull/7","body":"Fetched body","state":"open","merged":true,"head":{"ref":"feature","sha":"abc123","repo":{"full_name":"acme/widgets"}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			if r.URL.Query().Get("state") != "all" || r.URL.Query().Get("head") != "acme:feature" {
				t.Fatalf("unexpected pull list query %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`[{"number":6,"html_url":"https://github.com/acme/widgets/pull/6","state":"closed","head":{"ref":"feature","sha":"old","repo":{"full_name":"acme/widgets"}}},{"number":8,"html_url":"https://github.com/acme/widgets/pull/8","body":"Found body","state":"open","head":{"ref":"feature","sha":"new","repo":{"full_name":"acme/widgets"}}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			var payload map[string]any
			requireNoError(t, json.NewDecoder(r.Body).Decode(&payload))
			if payload["title"] != "Open coverage PR" || payload["head"] != "feature" || payload["base"] != "main" || payload["draft"] != true {
				t.Fatalf("unexpected create pull payload %#v", payload)
			}
			_, _ = w.Write([]byte(`{"number":9,"html_url":"https://github.com/acme/widgets/pull/9","state":"open","head":{"ref":"feature","sha":"created","repo":{"full_name":"acme/widgets"}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/issues":
			var payload map[string]any
			requireNoError(t, json.NewDecoder(r.Body).Decode(&payload))
			if payload["title"] != "Write coverage notes" || payload["body"] != "body" {
				t.Fatalf("unexpected create issue payload %#v", payload)
			}
			labels, _ := payload["labels"].([]any)
			assignees, _ := payload["assignees"].([]any)
			if len(labels) != 2 || len(assignees) != 1 {
				t.Fatalf("expected cleaned labels and assignees, got %#v", payload)
			}
			_, _ = w.Write([]byte(`{"number":10,"html_url":"https://github.com/acme/widgets/issues/10","title":"Write coverage notes","body":"body","state":"open","user":{"login":"octo"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"bug"},{"name":"approved"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/issues/10":
			_, _ = w.Write([]byte(`{"number":10,"html_url":"https://github.com/acme/widgets/issues/10","title":"Write coverage notes","body":"body","state":"open","user":{"login":"octo"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"bug"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/issues/10/comments":
			var payload map[string]string
			requireNoError(t, json.NewDecoder(r.Body).Decode(&payload))
			if payload["body"] != "coverage comment" {
				t.Fatalf("unexpected comment payload %#v", payload)
			}
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/issues/10/labels":
			var payload map[string][]string
			requireNoError(t, json.NewDecoder(r.Body).Decode(&payload))
			if len(payload["labels"]) != 2 || payload["labels"][0] != "bug" || payload["labels"][1] != "approved" {
				t.Fatalf("unexpected labels payload %#v", payload)
			}
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/issues/9/comments":
			_, _ = w.Write([]byte(`[{"id":101,"node_id":"IC_kw","html_url":"https://github.com/acme/widgets/pull/9#issuecomment-101","body":"issue feedback","created_at":"2026-08-16T00:00:01Z","user":{"login":"reviewer","type":"User"}}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/9/reviews":
			_, _ = w.Write([]byte(`[{"id":202,"node_id":"PRR_kw","html_url":"https://github.com/acme/widgets/pull/9#pullrequestreview-202","body":"approved with comment","state":"APPROVED","submitted_at":"2026-08-16T00:00:02Z","user":{"login":"maintainer","type":"User"}},{"id":203,"node_id":"empty","html_url":"https://github.com/acme/widgets/pull/9#pullrequestreview-203","body":"","state":"","submitted_at":"2026-08-16T00:00:03Z","user":{"login":"bot","type":"Bot"}}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/9/comments":
			_, _ = w.Write([]byte(`[{"id":303,"node_id":"PRRC_kw","html_url":"https://github.com/acme/widgets/pull/9#discussion_r303","body":"line feedback","path":"internal/service/github_service.go","line":42,"created_at":"2026-08-16T00:00:03Z","user":{"login":"reviewer","type":"User"}}]`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/widgets/issues/11":
			var payload map[string]string
			requireNoError(t, json.NewDecoder(r.Body).Decode(&payload))
			if payload["state"] != "closed" {
				t.Fatalf("unexpected close issue payload %#v", payload)
			}
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Fatalf("unexpected GitHub API request %s %s", r.Method, r.URL.RequestURI())
		}
	}))
	defer server.Close()

	svc := newPATGitHubService(t, server.URL)
	repo := &GitHubRepoRef{Owner: "acme", Name: "widgets"}
	pr, err := svc.GetPullRequest(ctx, repo, 7)
	requireNoError(t, err)
	if pr.Number != 7 || pr.Body != "Fetched body" || !pr.Merged || pr.HeadRef != "feature" || pr.HeadSHA != "abc123" {
		t.Fatalf("unexpected pull request: %+v", pr)
	}
	found, err := svc.FindPullRequestByBranch(ctx, repo, " feature ")
	requireNoError(t, err)
	if found == nil || found.Number != 8 || found.Body != "Found body" || found.HeadSHA != "new" {
		t.Fatalf("expected open PR to be selected, got %+v", found)
	}
	created, err := svc.CreatePullRequest(ctx, repo, GitHubCreatePullRequestRequest{Title: "Open coverage PR", Head: "feature", Base: "main", Body: "body", Draft: true})
	requireNoError(t, err)
	if created.Number != 9 || created.HeadSHA != "created" {
		t.Fatalf("unexpected created PR: %+v", created)
	}
	issue, err := svc.CreateIssue(ctx, repo, GitHubCreateIssueRequest{Title: " Write coverage notes ", Body: "body", Labels: []string{"bug", "", "approved", "bug"}, Assignees: []string{"dev-bot", "dev-bot", ""}})
	requireNoError(t, err)
	if issue.Number != 10 || issue.Title != "Write coverage notes" || len(issue.Labels) != 2 || len(issue.Assignees) != 1 {
		t.Fatalf("unexpected created issue: %+v", issue)
	}
	gotIssue, err := svc.GetIssue(ctx, repo, 10)
	requireNoError(t, err)
	if gotIssue.Number != 10 || gotIssue.UserLogin != "octo" || len(gotIssue.Labels) != 1 {
		t.Fatalf("unexpected fetched issue: %+v", gotIssue)
	}
	requireNoError(t, svc.CommentOnIssue(ctx, repo, 10, " coverage comment "))
	requireNoError(t, svc.AddLabelsToIssue(ctx, repo, 10, []string{"bug", "approved", "bug"}))
	feedback, err := svc.ListPullRequestFeedback(ctx, repo, 9)
	requireNoError(t, err)
	if len(feedback) != 3 || feedback[0].Kind != "issue_comment" || feedback[1].Kind != "review" || feedback[2].Path != "internal/service/github_service.go" {
		t.Fatalf("unexpected feedback ordering/content: %+v", feedback)
	}
	requireNoError(t, svc.CloseIssue(ctx, repo, 11))
	seenMu.Lock()
	seenSnapshot := append([]string(nil), seen...)
	seenMu.Unlock()
	if len(seenSnapshot) != 11 {
		t.Fatalf("expected eleven API requests, got %d: %v", len(seenSnapshot), seenSnapshot)
	}

	if _, err := svc.GetPullRequest(ctx, nil, 7); err == nil {
		t.Fatal("expected nil repo GetPullRequest error")
	}
	if _, err := svc.GetIssue(ctx, repo, 0); err == nil {
		t.Fatal("expected invalid GetIssue error")
	}
	if _, err := svc.CreateIssue(ctx, repo, GitHubCreateIssueRequest{}); err == nil {
		t.Fatal("expected missing title CreateIssue error")
	}
	if err := svc.CommentOnIssue(ctx, repo, 10, " "); err == nil {
		t.Fatal("expected empty CommentOnIssue error")
	}
	if err := svc.AddLabelsToIssue(ctx, repo, 10, []string{"openvibely:internal"}); err == nil {
		t.Fatal("expected reserved label prefix error")
	}
	if _, err := svc.ListPullRequestFeedback(ctx, repo, 0); err == nil {
		t.Fatal("expected invalid ListPullRequestFeedback error")
	}
	if _, err := svc.FindPullRequestByBranch(ctx, repo, " "); err == nil {
		t.Fatal("expected empty branch FindPullRequestByBranch error")
	}
	if _, err := svc.CreatePullRequest(ctx, repo, GitHubCreatePullRequestRequest{}); err == nil {
		t.Fatal("expected incomplete CreatePullRequest error")
	}
	if err := svc.CloseIssue(ctx, repo, 0); err == nil {
		t.Fatal("expected invalid CloseIssue error")
	}
}

func TestGitHubServiceUpdatePullRequestBody(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var seenPayload map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/repos/acme/widgets/pulls/22" {
			t.Fatalf("unexpected pull request body update request: %s %s", r.Method, r.URL.RequestURI())
		}
		if err := json.NewDecoder(r.Body).Decode(&seenPayload); err != nil {
			t.Fatalf("decode body update payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	svc := newPATGitHubService(t, server.URL)
	repo := &GitHubRepoRef{Owner: "acme", Name: "widgets"}
	if err := svc.UpdatePullRequestBody(ctx, repo, 22, " refreshed body "); err != nil {
		t.Fatalf("UpdatePullRequestBody: %v", err)
	}
	if seenPayload["body"] != "refreshed body" {
		t.Fatalf("unexpected body update payload: %#v", seenPayload)
	}
	if err := svc.UpdatePullRequestBody(ctx, repo, 0, "body"); err == nil {
		t.Fatal("expected invalid pull request number error")
	}
	if err := svc.UpdatePullRequestBody(ctx, repo, 22, " "); err == nil {
		t.Fatal("expected empty pull request body error")
	}
	if err := svc.UpdatePullRequestBody(ctx, nil, 22, "body"); err == nil {
		t.Fatal("expected nil repository error")
	}
}
func newPATGitHubService(t *testing.T, apiBaseURL string) *GitHubService {
	t.Helper()
	settingsRepo := teststores.New(t).Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set PAT: %v", err)
	}
	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = apiBaseURL
	return svc
}

func TestListAssignedIssuesWithPullRequestsSkipsIssuesWithoutAssociatedPR(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	var issueListPath string
	var timelinePaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/openvibely/openvibely/issues":
			issueListPath = r.URL.RawQuery
			if r.URL.Query().Get("assignee") != "dev-bot" {
				t.Fatalf("expected assignee query dev-bot, got %q", r.URL.Query().Get("assignee"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"number":1,"html_url":"https://github.com/openvibely/openvibely/issues/1","title":"No PR","state":"open","user":{"login":"alice"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"bug"}]},
				{"number":2,"html_url":"https://github.com/openvibely/openvibely/issues/2","title":"Has PR","state":"open","user":{"login":"alice"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"approved"}]},
				{"number":3,"html_url":"https://github.com/openvibely/openvibely/pull/3","title":"PR issue object","state":"open","pull_request":{}}
			]`))
		case "/repos/openvibely/openvibely/issues/1/timeline":
			timelinePaths = append(timelinePaths, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/repos/openvibely/openvibely/issues/2/timeline":
			timelinePaths = append(timelinePaths, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"source":{"issue":{"number":42,"html_url":"https://github.com/openvibely/openvibely/pull/42","state":"open","pull_request":{}}}}
			]`))
		default:
			t.Fatalf("unexpected GitHub API path: %s", r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}

	items, err := svc.ListAssignedIssuesWithPullRequests(ctx, repo, "dev-bot")
	if err != nil {
		t.Fatalf("ListAssignedIssuesWithPullRequests returned error: %v", err)
	}
	if issueListPath == "" {
		t.Fatal("expected assigned issues endpoint to be called")
	}
	if len(timelinePaths) != 2 {
		t.Fatalf("expected timeline lookup only for two non-PR issues, got %d paths %v", len(timelinePaths), timelinePaths)
	}
	if len(items) != 1 {
		t.Fatalf("expected only issues with associated PRs, got %d: %#v", len(items), items)
	}
	if items[0].Issue.Number != 2 {
		t.Fatalf("expected issue 2 to be returned, got issue %d", items[0].Issue.Number)
	}
	if items[0].PullRequest.Number != 42 {
		t.Fatalf("expected associated PR #42, got #%d", items[0].PullRequest.Number)
	}
}

func TestListAuthenticatedAssignedIssuesUsesConfiguredTokenUser(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	var sawUser bool
	var issueListQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			sawUser = true
			if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
				t.Fatalf("expected PAT bearer auth for /user, got %q", got)
			}
			_, _ = w.Write([]byte(`{"login":"channel-user"}`))
		case "/repos/openvibely/openvibely/issues":
			issueListQuery = r.URL.RawQuery
			if got := r.URL.Query().Get("assignee"); got != "channel-user" {
				t.Fatalf("expected authenticated channel user assignee, got %q", got)
			}
			if got := r.URL.Query().Get("state"); got != "open" {
				t.Fatalf("expected open issue query, got state=%q", got)
			}
			_, _ = w.Write([]byte(`[
				{"number":5,"html_url":"https://github.com/openvibely/openvibely/issues/5","title":"Testing","state":"open","user":{"login":"alice"},"assignees":[{"login":"channel-user"}],"labels":[{"name":"bug"}]},
				{"number":6,"html_url":"https://github.com/openvibely/openvibely/pull/6","title":"PR object","state":"open","pull_request":{}}
			]`))
		default:
			t.Fatalf("unexpected GitHub API path: %s", r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}

	user, issues, err := svc.ListAuthenticatedAssignedIssues(ctx, repo)
	if err != nil {
		t.Fatalf("ListAuthenticatedAssignedIssues returned error: %v", err)
	}
	if !sawUser || issueListQuery == "" {
		t.Fatalf("expected /user and assigned issues endpoints, sawUser=%v query=%q", sawUser, issueListQuery)
	}
	if user == nil || user.Login != "channel-user" || user.Source != GitHubAuthModePAT {
		t.Fatalf("unexpected authenticated user: %#v", user)
	}
	if len(issues) != 1 || issues[0].Number != 5 || issues[0].Title != "Testing" {
		t.Fatalf("expected only real open issue assigned to token user, got %#v", issues)
	}
	cachedLogin, err := settingsRepo.Get(ctx, GitHubSettingPATUserLogin)
	if err != nil {
		t.Fatalf("get cached PAT login: %v", err)
	}
	if cachedLogin != "channel-user" {
		t.Fatalf("expected PAT login cache to be updated, got %q", cachedLogin)
	}
}

func TestListAuthenticatedCreatedIssuesUsesConfiguredTokenCreator(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	var sawUser bool
	var issueListQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			sawUser = true
			_, _ = w.Write([]byte(`{"login":"automation-bot"}`))
		case "/repos/openvibely/openvibely/issues":
			issueListQuery = r.URL.RawQuery
			if got := r.URL.Query().Get("creator"); got != "automation-bot" {
				t.Fatalf("expected authenticated creator filter, got %q", got)
			}
			if got := r.URL.Query().Get("state"); got != "all" {
				t.Fatalf("expected all issue query, got state=%q", got)
			}
			if got := r.URL.Query().Get("sort"); got != "created" {
				t.Fatalf("expected created sort, got %q", got)
			}
			_, _ = w.Write([]byte(`[
				{"number":9,"html_url":"https://github.com/openvibely/openvibely/issues/9","title":"Prior automation issue","body":"body","state":"closed","user":{"login":"automation-bot"},"assignees":[],"labels":[{"name":"bug"}]},
				{"number":10,"html_url":"https://github.com/openvibely/openvibely/pull/10","title":"PR object","state":"open","pull_request":{}}
			]`))
		default:
			t.Fatalf("unexpected GitHub API path: %s", r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}

	user, issues, err := svc.ListAuthenticatedCreatedIssues(ctx, repo)
	if err != nil {
		t.Fatalf("ListAuthenticatedCreatedIssues returned error: %v", err)
	}
	if !sawUser || issueListQuery == "" {
		t.Fatalf("expected /user and creator issues endpoints, sawUser=%v query=%q", sawUser, issueListQuery)
	}
	if user == nil || user.Login != "automation-bot" || user.Source != GitHubAuthModePAT {
		t.Fatalf("unexpected authenticated user: %#v", user)
	}
	if len(issues) != 1 || issues[0].Number != 9 || issues[0].Title != "Prior automation issue" || issues[0].Body != "body" {
		t.Fatalf("expected only real issue created by token user, got %#v", issues)
	}
}

func TestGetAuthenticatedUserForEnterpriseRepoBypassesGlobalPATLoginCache(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatal(err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "enterprise-pat"); err != nil {
		t.Fatal(err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPATUserLogin, "public-user"); err != nil {
		t.Fatal(err)
	}

	var userRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userRequests++
		if r.URL.Path != "/api/v3/user" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer enterprise-pat" {
			t.Fatalf("unexpected auth header %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"enterprise-user"}`))
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	repo := &GitHubRepoRef{Owner: "acme", Name: "widgets", APIBaseURL: server.URL + "/api/v3"}
	user, err := svc.GetAuthenticatedUserForRepo(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if user.Login != "enterprise-user" || user.Source != GitHubAuthModePAT {
		t.Fatalf("unexpected authenticated user: %#v", user)
	}
	if userRequests != 1 {
		t.Fatalf("expected one Enterprise /user request, got %d", userRequests)
	}
	cachedLogin, err := settingsRepo.Get(ctx, GitHubSettingPATUserLogin)
	if err != nil {
		t.Fatal(err)
	}
	if cachedLogin != "public-user" {
		t.Fatalf("global PAT login cache changed to %q", cachedLogin)
	}
	publicUser, err := svc.GetAuthenticatedUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if publicUser.Login != "public-user" || publicUser.Source != GitHubAuthModePAT {
		t.Fatalf("unexpected cached public user: %#v", publicUser)
	}
	if userRequests != 1 {
		t.Fatalf("public cached lookup contacted Enterprise; request count = %d", userRequests)
	}
}

func TestGetAuthenticatedUserForEnterpriseRepoBypassesGlobalGitHubAppLoginCache(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})
	for key, value := range map[string]string{
		GitHubSettingAuthMode:       GitHubAuthModeApp,
		githubSettingInstallationID: "123",
		githubSettingAccountLogin:   "public-installation",
		githubSettingAccountType:    "Organization",
	} {
		if err := settingsRepo.Set(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}

	var metadataRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metadataRequests++
		if r.URL.Path != "/api/v3/app/installations/123" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ") || len(strings.TrimPrefix(got, "Bearer ")) < 20 {
			t.Fatalf("expected app JWT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"account":{"login":"enterprise-installation","type":"Organization"}}`))
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "1", "test-app", string(privateKeyPEM), "")
	repo := &GitHubRepoRef{Owner: "acme", Name: "widgets", APIBaseURL: server.URL + "/api/v3"}
	user, err := svc.GetAuthenticatedUserForRepo(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if user.Login != "enterprise-installation" || user.Source != GitHubAuthModeApp {
		t.Fatalf("unexpected authenticated user: %#v", user)
	}
	if metadataRequests != 1 {
		t.Fatalf("expected one Enterprise installation metadata request, got %d", metadataRequests)
	}
	cachedLogin, err := settingsRepo.Get(ctx, githubSettingAccountLogin)
	if err != nil {
		t.Fatal(err)
	}
	if cachedLogin != "public-installation" {
		t.Fatalf("global app login cache changed to %q", cachedLogin)
	}
	publicUser, err := svc.GetAuthenticatedUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if publicUser.Login != "public-installation" || publicUser.Source != GitHubAuthModeApp {
		t.Fatalf("unexpected cached public app user: %#v", publicUser)
	}
	if metadataRequests != 1 {
		t.Fatalf("public cached lookup contacted Enterprise; request count = %d", metadataRequests)
	}
}

func TestListAuthenticatedAssignedIssuesUsesEnterpriseRepoEndpoint(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatal(err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "enterprise-pat"); err != nil {
		t.Fatal(err)
	}
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer enterprise-pat" {
			t.Fatalf("unexpected auth header %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/user":
			_, _ = w.Write([]byte(`{"login":"enterprise-user"}`))
		case "/api/v3/repos/acme/widgets/issues":
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	svc := NewGitHubService(settingsRepo, "", "", "", "")
	repo := &GitHubRepoRef{Owner: "acme", Name: "widgets", APIBaseURL: server.URL + "/api/v3"}
	user, _, err := svc.ListAuthenticatedAssignedIssues(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if user.Login != "enterprise-user" || len(paths) != 2 {
		t.Fatalf("user=%#v paths=%v", user, paths)
	}
}

func TestListAuthenticatedAssignedIssuesRejectsGitHubAppInstallationAccount(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModeApp); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, githubSettingAccountLogin, "openvibely-org"); err != nil {
		t.Fatalf("set app account login: %v", err)
	}
	if err := settingsRepo.Set(ctx, githubSettingAccountType, "Organization"); err != nil {
		t.Fatalf("set app account type: %v", err)
	}
	if err := settingsRepo.Set(ctx, githubSettingInstallationID, "123"); err != nil {
		t.Fatalf("set installation id: %v", err)
	}

	var sawIssueList bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawIssueList = true
		t.Fatalf("github_list_my_assigned_issues must not query issues with GitHub App installation account %s", r.URL.String())
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}

	_, _, err := svc.ListAuthenticatedAssignedIssues(ctx, repo)
	if err == nil || !strings.Contains(err.Error(), "requires a PAT user token") || !strings.Contains(err.Error(), "github_list_my_assigned_issues") {
		t.Fatalf("expected GitHub App guidance error, got %v", err)
	}
	if sawIssueList {
		t.Fatalf("expected no GitHub issue-list request for GitHub App installation account")
	}
}

func TestGitHubClientRejectsRedirectWithoutReplayingAuthorization(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_redirect_secret"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	var targetCalls int
	var targetAuthorization string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls++
		targetAuthorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":7,"title":"redirected"}`)
	}))
	defer target.Close()

	var sourceCalls int
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceCalls++
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_redirect_secret" {
			t.Fatalf("expected source request authorization, got %q", got)
		}
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer source.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = source.URL
	svc.retryPolicy.After = func(time.Duration) <-chan time.Time {
		ready := make(chan time.Time)
		close(ready)
		return ready
	}
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}

	if _, err := svc.GetIssue(ctx, repo, 7); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect rejection, got %v", err)
	}
	if targetCalls != 0 {
		t.Fatalf("redirect target received %d request(s), authorization %q", targetCalls, targetAuthorization)
	}
	if sourceCalls != 1 {
		t.Fatalf("redirecting GitHub endpoint received %d requests, want 1", sourceCalls)
	}
}

func TestGitHubIssueLabelsRejectOpenVibelyPrefixBeforeTransport(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Fatalf("prefixed labels must be rejected before GitHub transport, got %s %s", r.Method, r.URL.String())
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}

	if _, err := svc.CreateIssue(ctx, repo, GitHubCreateIssueRequest{Title: "Bug", Labels: []string{"bug", " openvibely:bug "}}); err == nil || !strings.Contains(err.Error(), "openvibely:") {
		t.Fatalf("expected prefixed create label rejection, got %v", err)
	}
	if err := svc.AddLabelsToIssue(ctx, repo, 7, []string{"OpenVibely:approved"}); err == nil || !strings.Contains(err.Error(), "openvibely:") {
		t.Fatalf("expected prefixed add-label rejection, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("expected no GitHub API calls for rejected labels, got %d", calls)
	}
}

func TestPublishBranchUsesGitHubAPIWithoutGitPush(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	baseCmd := exec.Command("git", "rev-parse", "main")
	baseCmd.Dir = repoDir
	baseOut, err := baseCmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse main: %v", err)
	}
	localBaseSHA := strings.TrimSpace(string(baseOut))
	remoteBaseSHA := "1111111111111111111111111111111111111111"
	if remoteBaseSHA == localBaseSHA {
		t.Fatal("test requires distinct local and remote base shas")
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("updated\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "new.txt"), []byte("new file\n"), 0o644); err != nil {
		t.Fatalf("write new file: %v", err)
	}

	var paths []string
	var treePayload string
	var commitPayload string
	var refPayload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"sha":"blob-%d"}`, len(paths))))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			body, _ := io.ReadAll(r.Body)
			treePayload = string(body)
			if !strings.Contains(treePayload, `"base_tree":"base-tree"`) || !strings.Contains(treePayload, `"path":"README.md"`) || !strings.Contains(treePayload, `"path":"new.txt"`) {
				t.Fatalf("unexpected tree payload: %s", treePayload)
			}
			_, _ = w.Write([]byte(`{"sha":"new-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			body, _ := io.ReadAll(r.Body)
			commitPayload = string(body)
			if !strings.Contains(commitPayload, `"message":"Publish via API"`) || !strings.Contains(commitPayload, `"tree":"new-tree"`) || !strings.Contains(commitPayload, remoteBaseSHA) || strings.Contains(commitPayload, localBaseSHA) {
				t.Fatalf("unexpected commit payload: %s", commitPayload)
			}
			_, _ = w.Write([]byte(`{"sha":"new-commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			body, _ := io.ReadAll(r.Body)
			refPayload = string(body)
			if !strings.Contains(refPayload, `"sha":"new-commit"`) || !strings.Contains(refPayload, `"force":false`) {
				t.Fatalf("unexpected ref payload: %s", refPayload)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			body, _ := io.ReadAll(r.Body)
			refPayload = string(body)
			if !strings.Contains(refPayload, `"ref":"refs/heads/task/api-publish"`) || !strings.Contains(refPayload, `"sha":"new-commit"`) {
				t.Fatalf("unexpected create-ref payload: %s", refPayload)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"new-commit"}}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && (args[0] == "add" || args[0] == "commit" || args[0] == "push") {
			t.Fatalf("PublishBranch must not invoke git %s", args[0])
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	_, err = svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:       repoDir,
		Branch:         "task/api-publish",
		BaseBranch:     "main",
		CommitMessage:  "Publish via API",
		CommitterName:  "OpenVibely Bot",
		CommitterEmail: "bot@openvibely.ai",
	})
	if err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if treePayload == "" || commitPayload == "" || refPayload == "" {
		t.Fatalf("expected tree, commit, and ref API calls paths=%v", paths)
	}
}

func TestPublishBranchFiltersDeletionMissingFromTruncatedRemoteBaseTree(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "local-main-only.txt"), []byte("not on remote main\n"), 0o644); err != nil {
		t.Fatalf("write local-main-only.txt: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "nested"), 0o755); err != nil {
		t.Fatalf("create nested directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "nested", "remote.txt"), []byte("on remote main\n"), 0o644); err != nil {
		t.Fatalf("write nested/remote.txt: %v", err)
	}
	runGitHubBranchFixtureGit(t, repoDir, "add", "local-main-only.txt", "nested/remote.txt")
	runGitHubBranchFixtureGit(t, repoDir, "commit", "-m", "advance local main")
	runGitHubBranchFixtureGit(t, repoDir, "switch", "-c", "task/api-publish")
	if err := os.Remove(filepath.Join(repoDir, "local-main-only.txt")); err != nil {
		t.Fatalf("remove local-main-only.txt: %v", err)
	}
	if err := os.Remove(filepath.Join(repoDir, "README.md")); err != nil {
		t.Fatalf("remove README.md: %v", err)
	}
	if err := os.Remove(filepath.Join(repoDir, "nested", "remote.txt")); err != nil {
		t.Fatalf("remove nested/remote.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "task-change.txt"), []byte("task change\n"), 0o644); err != nil {
		t.Fatalf("write task-change.txt: %v", err)
	}
	runGitHubBranchFixtureGit(t, repoDir, "add", "-A")
	runGitHubBranchFixtureGit(t, repoDir, "commit", "-m", "task change")

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	var treePayload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			fmt.Fprintf(w, `{"object":{"sha":%q}}`, remoteBaseSHA)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Reference does not exist"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			fmt.Fprint(w, `{"tree":{"sha":"base-tree"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/trees/base-tree":
			if r.URL.Query().Get("recursive") == "1" {
				fmt.Fprint(w, `{"tree":[{"path":"README.md","mode":"100644","type":"blob"}],"truncated":true}`)
			} else {
				fmt.Fprint(w, `{"tree":[{"path":"README.md","mode":"100644","type":"blob"},{"path":"nested","mode":"040000","type":"tree","sha":"nested-tree"}],"truncated":false}`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/trees/nested-tree":
			if r.URL.Query().Has("recursive") {
				t.Fatalf("expected non-recursive nested tree request, got %s", r.URL.String())
			}
			fmt.Fprint(w, `{"tree":[{"path":"remote.txt","mode":"100644","type":"blob"}],"truncated":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			fmt.Fprint(w, `{"sha":"task-blob"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			treePayload, _ = io.ReadAll(r.Body)
			fmt.Fprint(w, `{"sha":"new-tree"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			fmt.Fprint(w, `{"sha":"new-commit"}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Reference does not exist"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			fmt.Fprint(w, `{"ref":"refs/heads/task/api-publish","object":{"sha":"new-commit"}}`)
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	if _, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Publish task change",
	}); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	entries := decodeTreePayload(t, treePayload)
	if len(entries) != 3 || entries[0]["path"] != "README.md" || entries[0]["sha"] != nil || entries[1]["path"] != "nested/remote.txt" || entries[1]["sha"] != nil || entries[2]["path"] != "task-change.txt" {
		t.Fatalf("expected remote deletions and task-change.txt addition only, got %s", treePayload)
	}
}

func TestFilterNoOpGitHubTreeDeletionsRejectsTypeConflict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/openvibely/openvibely/git/trees/base-tree" || r.URL.Query().Get("recursive") != "1" {
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"tree":[{"path":"conflict","mode":"040000","type":"tree","sha":"subtree"}],"truncated":false}`)
	}))
	defer server.Close()

	svc := newTreeTestGitHubService(server.URL)
	_, err := svc.filterNoOpGitHubTreeDeletions(
		context.Background(),
		"token",
		&GitHubRepoRef{Owner: "openvibely", Name: "openvibely"},
		"base-tree",
		[]githubBranchChange{{Path: "conflict", Mode: "100644", Delete: true}},
	)
	if err == nil {
		t.Fatal("expected incompatible deletion to fail")
	}
	for _, detail := range []string{`path "conflict"`, `type "tree"`, `task deletion type "blob"`} {
		if !strings.Contains(err.Error(), detail) {
			t.Fatalf("expected conflict error to contain %q, got %v", detail, err)
		}
	}
}

func TestPublishBranchPublishesCleanCommittedLocalBranchChanges(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	cmd := exec.Command("git", "switch", "-c", "task/api-publish")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git switch task branch: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("committed branch update\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}
	cmd = exec.Command("git", "add", "README.md")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add README.md: %v: %s", err, strings.TrimSpace(string(out)))
	}
	cmd = exec.Command("git", "commit", "-m", "Update README on task branch")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit README.md: %v: %s", err, strings.TrimSpace(string(out)))
	}
	cmd = exec.Command("git", "status", "--porcelain")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git status --porcelain: %v", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("expected clean worktree after local commit, got %q", strings.TrimSpace(string(out)))
	}

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	remoteBranchSHA := "2222222222222222222222222222222222222222"
	var sawBlob bool
	var sawTree bool
	var sawCommit bool
	var sawRef bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"old-remote-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			sawBlob = true
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), base64.StdEncoding.EncodeToString([]byte("committed branch update\n"))) {
				t.Fatalf("expected committed README content in blob payload, got %s", string(body))
			}
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			sawTree = true
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"base_tree":"base-tree"`) || !strings.Contains(text, `"path":"README.md"`) {
				t.Fatalf("unexpected tree payload: %s", text)
			}
			_, _ = w.Write([]byte(`{"sha":"new-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			sawCommit = true
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"parents":["`+remoteBranchSHA+`"]`) || strings.Contains(text, remoteBaseSHA) {
				t.Fatalf("expected only the existing task branch parent for committed local changes, got %s", text)
			}
			_, _ = w.Write([]byte(`{"sha":"new-commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			sawRef = true
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"sha":"new-commit"`) || !strings.Contains(text, `"force":false`) {
				t.Fatalf("unexpected ref payload: %s", text)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"new-commit"}}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && (args[0] == "add" || args[0] == "commit" || args[0] == "push") {
			t.Fatalf("PublishBranch must not invoke git %s", args[0])
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	if _, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Publish committed local branch via API",
	}); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if !sawBlob || !sawTree || !sawCommit || !sawRef {
		t.Fatalf("expected blob/tree/commit/ref API calls, got blob=%v tree=%v commit=%v ref=%v", sawBlob, sawTree, sawCommit, sawRef)
	}
}

func TestPublishBranchParentsBaseWhenRemoteTaskBranchIsBehind(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("updated again\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	remoteBranchSHA := "2222222222222222222222222222222222222222"
	var commitPayload string
	var refPayload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"old-remote-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"status":"behind"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"base_tree":"base-tree"`) || !strings.Contains(string(body), `"path":"README.md"`) {
				t.Fatalf("unexpected tree payload: %s", string(body))
			}
			_, _ = w.Write([]byte(`{"sha":"new-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			body, _ := io.ReadAll(r.Body)
			commitPayload = string(body)
			if !strings.Contains(commitPayload, `"parents":["`+remoteBaseSHA+`"]`) || strings.Contains(commitPayload, remoteBranchSHA) {
				t.Fatalf("expected only the remote base parent, got commit payload: %s", commitPayload)
			}
			_, _ = w.Write([]byte(`{"sha":"new-commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			body, _ := io.ReadAll(r.Body)
			refPayload = string(body)
			if !strings.Contains(refPayload, `"sha":"new-commit"`) || !strings.Contains(refPayload, `"force":false`) {
				t.Fatalf("unexpected ref payload: %s", refPayload)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"new-commit"}}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && (args[0] == "add" || args[0] == "commit" || args[0] == "push") {
			t.Fatalf("PublishBranch must not invoke git %s", args[0])
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	result, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Publish existing branch via API",
	})
	if err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if result.ParentSHA != remoteBaseSHA {
		t.Fatalf("expected published parent %q, got %#v", remoteBaseSHA, result)
	}
	if commitPayload == "" || refPayload == "" {
		t.Fatalf("expected commit and ref API calls")
	}
}

func TestPublishBranchNoOpsWhenDesiredTreeMatchesRemoteTaskBranch(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("already published\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}

	runGitTest(t, repoDir, "checkout", "-b", "task/api-publish")
	runGitTest(t, repoDir, "commit", "-am", "Already published")
	remoteBaseSHA := "1111111111111111111111111111111111111111"
	remoteBranchSHA := "2222222222222222222222222222222222222222"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"desired-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			_, _ = w.Write([]byte(`{"sha":"desired-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			t.Fatal("unchanged desired tree must not synthesize another commit")
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			t.Fatal("unchanged desired tree must not update the remote ref")
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	result, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		WorktreePath:         repoDir,
		PreserveLocalHistory: true,
		AllowSnapshot:        true,
		ExpectedHeadSHA:      remoteBranchSHA,
		Branch:               "task/api-publish",
		BaseBranch:           "main",
		CommitMessage:        "Do not duplicate published tree",
	})
	if err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if result.HeadSHA != remoteBranchSHA || result.CreatedCommit {
		t.Fatalf("expected unchanged legacy branch, got %+v", result)
	}
}

func TestPublishBranchRestoresRemoteTaskBranchToBaseWhenNoChanges(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	remoteBaseSHA := "1111111111111111111111111111111111111111"
	remoteBranchSHA := "2222222222222222222222222222222222222222"
	var commitPayload string
	var refPayload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"stale-task-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+remoteBranchSHA:
			_, _ = w.Write([]byte(`{"status":"diverged"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			body, _ := io.ReadAll(r.Body)
			commitPayload = string(body)
			if !strings.Contains(commitPayload, `"tree":"base-tree"`) || !strings.Contains(commitPayload, `"parents":["`+remoteBranchSHA+`","`+remoteBaseSHA+`"]`) {
				t.Fatalf("expected restoration commit based on stale task branch, got %s", commitPayload)
			}
			_, _ = w.Write([]byte(`{"sha":"restored-commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			body, _ := io.ReadAll(r.Body)
			refPayload = string(body)
			if !strings.Contains(refPayload, `"sha":"restored-commit"`) || !strings.Contains(refPayload, `"force":false`) {
				t.Fatalf("unexpected restoration ref payload: %s", refPayload)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"restored-commit"}}`))
		default:
			t.Fatalf("unexpected GitHub API request for restoration publish: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && (args[0] == "add" || args[0] == "commit" || args[0] == "push") {
			t.Fatalf("PublishBranch must not invoke git %s", args[0])
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	result, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Restore task branch via API",
	})
	if err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if result.HeadSHA != "restored-commit" || !result.CreatedCommit || result.ParentSHA != remoteBranchSHA {
		t.Fatalf("unexpected restoration result: %#v", result)
	}
	if commitPayload == "" || refPayload == "" {
		t.Fatal("expected restoration commit and ref update")
	}
}

func TestPublishBranchCreatesRemoteBranchAtBaseWhenNoChangesAndBranchAbsent(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	remoteBaseSHA := "1111111111111111111111111111111111111111"
	var sawCreateRef bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"sha":"`+remoteBaseSHA+`"`) || !strings.Contains(text, `"force":false`) {
				t.Fatalf("unexpected ref update payload: %s", text)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			sawCreateRef = true
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"ref":"refs/heads/task/api-publish"`) || !strings.Contains(text, `"sha":"`+remoteBaseSHA+`"`) {
				t.Fatalf("unexpected create-ref payload: %s", text)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"` + remoteBaseSHA + `"}}`))
		default:
			t.Fatalf("unexpected GitHub API request for empty branch publish: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && (args[0] == "add" || args[0] == "commit" || args[0] == "push") {
			t.Fatalf("PublishBranch must not invoke git %s", args[0])
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	if _, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Create empty branch via API",
	}); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if !sawCreateRef {
		t.Fatal("expected branch ref creation")
	}
	sawCreateRef = false
	req := GitHubPublishBranchRequest{RepoPath: repoDir, Branch: "task/api-publish", BaseBranch: "main", CommitMessage: "Publish follow-up", ExpectedHeadSHA: strings.Repeat("a", 40)}
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}
	if _, err := svc.PublishBranch(ctx, repo, req); !errors.Is(err, errRemotePRChanged) {
		t.Fatalf("missing open PR branch should fail: %v", err)
	}
	req.AllowMissingBranch = true
	if _, err := svc.PublishBranch(ctx, repo, req); err != nil || !sawCreateRef {
		t.Fatalf("expected deleted branch to be recreated: %v", err)
	}
}

func TestPublishBranchNoChangesConcurrentBranchCreationSucceeds(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	remoteBaseSHA := "1111111111111111111111111111111111111111"
	concurrentBranchSHA := "2222222222222222222222222222222222222222"
	branchGets := 0
	patches := 0
	createRefs := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			branchGets++
			if branchGets == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
				return
			}
			_, _ = w.Write([]byte(`{"object":{"sha":"` + concurrentBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+concurrentBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+concurrentBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			patches++
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"sha":"`+remoteBaseSHA+`"`) || !strings.Contains(text, `"force":false`) {
				t.Fatalf("unexpected ref update payload: %s", text)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			createRefs++
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Reference already exists"}`))
		default:
			t.Fatalf("unexpected GitHub API request for no-change create race: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	if _, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Reuse concurrently created empty branch",
	}); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if branchGets != 2 || patches != 1 || createRefs != 1 {
		t.Fatalf("expected no-change create-ref reconciliation, got branchGets=%d patches=%d createRefs=%d", branchGets, patches, createRefs)
	}
}

func TestPublishBranchNoChangesConcurrentBranchCreationBeforePatchSucceeds(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	remoteBaseSHA := "1111111111111111111111111111111111111111"
	concurrentBranchSHA := "2222222222222222222222222222222222222222"
	branchGets := 0
	patches := 0
	createRefs := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			fmt.Fprintf(w, `{"object":{"sha":%q}}`, remoteBaseSHA)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			branchGets++
			if branchGets == 1 {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"message":"Reference does not exist"}`)
				return
			}
			fmt.Fprintf(w, `{"object":{"sha":%q}}`, concurrentBranchSHA)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			patches++
			if patches == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprint(w, `{"message":"Update is not a fast forward"}`)
				return
			}
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"sha":"ancestry-commit"`) || !strings.Contains(string(body), `"force":false`) {
				t.Fatalf("unexpected ancestry ref update: %s", body)
			}
			fmt.Fprint(w, `{"ref":"refs/heads/task/api-publish","object":{"sha":"ancestry-commit"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			createRefs++
			t.Fatal("non-fast-forward update must reconcile without creating the existing ref")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			fmt.Fprint(w, `{"tree":{"sha":"base-tree"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+concurrentBranchSHA:
			fmt.Fprint(w, `{"tree":{"sha":"base-tree"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+concurrentBranchSHA:
			fmt.Fprint(w, `{"status":"diverged"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"tree":"base-tree"`) || !strings.Contains(text, `"parents":["`+concurrentBranchSHA+`","`+remoteBaseSHA+`"]`) {
				t.Fatalf("unexpected ancestry commit: %s", text)
			}
			fmt.Fprint(w, `{"sha":"ancestry-commit"}`)
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	result, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Reconcile concurrently created branch",
	})
	if err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if result.HeadSHA != "ancestry-commit" || !result.CreatedCommit || result.ParentSHA != concurrentBranchSHA {
		t.Fatalf("expected ancestry merge result, got %#v", result)
	}
	if branchGets != 2 || patches != 2 || createRefs != 0 {
		t.Fatalf("expected pre-patch creation reconciliation, got branchGets=%d patches=%d createRefs=%d", branchGets, patches, createRefs)
	}
}

func TestPublishBranchRetriesWithLatestRemoteBranchParentOnNonFastForward(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("updated after race\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	staleBranchSHA := "2222222222222222222222222222222222222222"
	latestBranchSHA := "3333333333333333333333333333333333333333"
	refGets := 0
	commitPosts := 0
	patches := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("expected PAT bearer auth, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			refGets++
			sha := staleBranchSHA
			if refGets > 1 {
				sha = latestBranchSHA
			}
			_, _ = w.Write([]byte(`{"object":{"sha":"` + sha + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && (r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+staleBranchSHA || r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+latestBranchSHA):
			_, _ = w.Write([]byte(`{"tree":{"sha":"old-remote-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+staleBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+latestBranchSHA:
			_, _ = w.Write([]byte(`{"status":"behind"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"sha":"new-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			commitPosts++
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if commitPosts == 1 && (!strings.Contains(text, `"parents":["`+staleBranchSHA+`"]`) || strings.Contains(text, remoteBaseSHA) || strings.Contains(text, latestBranchSHA)) {
				t.Fatalf("expected first commit to parent stale branch, got: %s", text)
			}
			if commitPosts == 2 && (!strings.Contains(text, `"parents":["`+remoteBaseSHA+`"]`) || strings.Contains(text, latestBranchSHA) || strings.Contains(text, staleBranchSHA)) {
				t.Fatalf("expected retry commit to parent remote base, got: %s", text)
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"sha":"new-commit-%d"}`, commitPosts)))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			patches++
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"force":false`) {
				t.Fatalf("unexpected forced ref update: %s", text)
			}
			if patches == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"Update is not a fast forward"}`))
				return
			}
			if !strings.Contains(text, `"sha":"new-commit-2"`) {
				t.Fatalf("expected retry commit ref update, got: %s", text)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"new-commit-2"}}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && (args[0] == "add" || args[0] == "commit" || args[0] == "push") {
			t.Fatalf("PublishBranch must not invoke git %s", args[0])
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}
	req := GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Publish retry via API",
	}
	req.ExpectedHeadSHA = staleBranchSHA
	if _, err := svc.PublishBranch(ctx, repo, req); !errors.Is(err, errRemotePRChanged) || patches != 1 || commitPosts != 1 {
		t.Fatalf("guarded publication retried a changed branch: err=%v patches=%d commits=%d", err, patches, commitPosts)
	}
	refGets, commitPosts, patches = 0, 0, 0
	req.ExpectedHeadSHA = ""
	result, err := svc.PublishBranch(ctx, repo, req)
	if err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if result.ParentSHA != remoteBaseSHA {
		t.Fatalf("expected retry parent %q, got %#v", remoteBaseSHA, result)
	}
	if refGets != 2 || commitPosts != 2 || patches != 2 {
		t.Fatalf("expected ref retry flow, got refGets=%d commitPosts=%d patches=%d", refGets, commitPosts, patches)
	}
}

func TestPublishBranchRetriesAfterConcurrentBranchCreation(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("updated after create race\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	concurrentBranchSHA := "2222222222222222222222222222222222222222"
	branchGets := 0
	commitPosts := 0
	patches := 0
	createRefs := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			branchGets++
			if branchGets == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
				return
			}
			_, _ = w.Write([]byte(`{"object":{"sha":"` + concurrentBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+concurrentBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"concurrent-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+concurrentBranchSHA:
			_, _ = w.Write([]byte(`{"status":"diverged"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			_, _ = w.Write([]byte(`{"sha":"desired-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			commitPosts++
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if commitPosts == 1 && (!strings.Contains(text, remoteBaseSHA) || strings.Contains(text, concurrentBranchSHA)) {
				t.Fatalf("expected first commit to parent remote base, got: %s", text)
			}
			if commitPosts == 2 && !strings.Contains(text, `"parents":["`+concurrentBranchSHA+`","`+remoteBaseSHA+`"]`) {
				t.Fatalf("expected retry commit to parent concurrently created branch, got: %s", text)
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"sha":"new-commit-%d"}`, commitPosts)))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			patches++
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if !strings.Contains(text, `"force":false`) {
				t.Fatalf("unexpected forced ref update: %s", text)
			}
			if patches == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
				return
			}
			if !strings.Contains(text, `"sha":"new-commit-2"`) {
				t.Fatalf("expected retry commit ref update, got: %s", text)
			}
			_, _ = w.Write([]byte(`{"ref":"refs/heads/task/api-publish","object":{"sha":"new-commit-2"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			createRefs++
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Reference already exists"}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}
	req := GitHubPublishBranchRequest{
		RepoPath: repoDir, Branch: "task/api-publish", BaseBranch: "main",
		CommitMessage: "Publish after create race", RequireNewBranch: true,
	}
	if _, err := svc.PublishBranch(ctx, repo, req); !errors.Is(err, errRemoteBranchExists) || patches != 0 || createRefs != 1 || commitPosts != 1 {
		t.Fatalf("automatic publication must only attempt creation: err=%v patches=%d creates=%d commits=%d", err, patches, createRefs, commitPosts)
	}
	if _, err := svc.PublishBranch(ctx, repo, req); !errors.Is(err, errRemoteBranchExists) || patches != 0 || createRefs != 1 || commitPosts != 1 {
		t.Fatalf("existing remote branch must block publication before writes: %v", err)
	}
	branchGets, commitPosts, patches, createRefs = 0, 0, 0, 0
	req.RequireNewBranch = false
	if _, err := svc.PublishBranch(ctx, repo, req); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if branchGets != 2 || commitPosts != 2 || patches != 2 || createRefs != 1 {
		t.Fatalf("expected create-ref race retry, got branchGets=%d commitPosts=%d patches=%d createRefs=%d", branchGets, commitPosts, patches, createRefs)
	}
}

func TestPublishBranchConcurrentBranchCreationNoOpsWhenDesiredTreeMatches(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("published during create race\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	concurrentBranchSHA := "2222222222222222222222222222222222222222"
	branchGets := 0
	commitPosts := 0
	patches := 0
	createRefs := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			branchGets++
			if branchGets == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
				return
			}
			_, _ = w.Write([]byte(`{"object":{"sha":"` + concurrentBranchSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+concurrentBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"desired-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+concurrentBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			_, _ = w.Write([]byte(`{"sha":"desired-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			commitPosts++
			if commitPosts > 1 {
				t.Fatal("create-ref race must not synthesize a duplicate commit when the remote tree matches")
			}
			_, _ = w.Write([]byte(`{"sha":"stale-attempt-commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			patches++
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			createRefs++
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Reference already exists"}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	if _, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Publish during create race",
	}); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if branchGets != 2 || commitPosts != 1 || patches != 1 || createRefs != 1 {
		t.Fatalf("expected create-ref race to reuse desired tree, got branchGets=%d commitPosts=%d patches=%d createRefs=%d", branchGets, commitPosts, patches, createRefs)
	}
}

func TestPublishBranchRaceNoOpsWhenLatestRemoteTreeMatchesDesiredTree(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	repoDir := createTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("published concurrently\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}

	remoteBaseSHA := "1111111111111111111111111111111111111111"
	staleBranchSHA := "2222222222222222222222222222222222222222"
	latestBranchSHA := "3333333333333333333333333333333333333333"
	refGets := 0
	commitPosts := 0
	patches := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + remoteBaseSHA + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/ref/heads/task/api-publish":
			refGets++
			sha := staleBranchSHA
			if refGets > 1 {
				sha = latestBranchSHA
			}
			_, _ = w.Write([]byte(`{"object":{"sha":"` + sha + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+remoteBaseSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"base-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+staleBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"old-remote-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/git/commits/"+latestBranchSHA:
			_, _ = w.Write([]byte(`{"tree":{"sha":"desired-tree"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+staleBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/compare/"+remoteBaseSHA+"..."+latestBranchSHA:
			_, _ = w.Write([]byte(`{"status":"ahead"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/blobs":
			_, _ = w.Write([]byte(`{"sha":"blob-readme"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/trees":
			_, _ = w.Write([]byte(`{"sha":"desired-tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/commits":
			commitPosts++
			if commitPosts > 1 {
				t.Fatal("race retry must not synthesize a duplicate commit")
			}
			_, _ = w.Write([]byte(`{"sha":"stale-attempt-commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/task/api-publish":
			patches++
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Update is not a fast forward"}`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	if _, err := svc.PublishBranch(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubPublishBranchRequest{
		RepoPath:      repoDir,
		Branch:        "task/api-publish",
		BaseBranch:    "main",
		CommitMessage: "Publish with concurrent retry",
	}); err != nil {
		t.Fatalf("PublishBranch returned error: %v", err)
	}
	if refGets != 2 || commitPosts != 1 || patches != 1 {
		t.Fatalf("expected race to reuse latest desired tree, got refGets=%d commitPosts=%d patches=%d", refGets, commitPosts, patches)
	}
}

func TestCollectGitHubBranchChangesPreservesModesDeletesRenamesAndOrdering(t *testing.T) {
	ctx := context.Background()
	repoDir := createGitHubBranchCollectionFixture(t, 0, 0)
	writeGitHubBranchFixtureFile(t, repoDir, "normal.txt", []byte("normal\n"), 0o644)
	writeGitHubBranchFixtureFile(t, repoDir, "exec.sh", []byte("#!/bin/sh\necho old\n"), 0o755)
	writeGitHubBranchFixtureFile(t, repoDir, "chmod.sh", []byte("#!/bin/sh\necho chmod\n"), 0o644)
	writeGitHubBranchFixtureFile(t, repoDir, "deleted.txt", []byte("delete me\n"), 0o755)
	writeGitHubBranchFixtureFile(t, repoDir, "rename-old.txt", []byte("rename me\n"), 0o644)
	if err := os.Symlink("old-target", filepath.Join(repoDir, "tracked-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runGitHubBranchFixtureGit(t, repoDir, "add", ".")
	runGitHubBranchFixtureGit(t, repoDir, "commit", "-m", "add mode fixture")

	writeGitHubBranchFixtureFile(t, repoDir, "normal.txt", []byte("normal updated\n"), 0o644)
	writeGitHubBranchFixtureFile(t, repoDir, "exec.sh", []byte("#!/bin/sh\necho new\n"), 0o755)
	writeGitHubBranchFixtureFile(t, repoDir, "chmod.sh", []byte("#!/bin/sh\necho chmod now exec\n"), 0o755)
	if err := os.Remove(filepath.Join(repoDir, "deleted.txt")); err != nil {
		t.Fatalf("remove deleted fixture: %v", err)
	}
	runGitHubBranchFixtureGit(t, repoDir, "mv", "rename-old.txt", "rename-new.txt")
	if err := os.Remove(filepath.Join(repoDir, "tracked-link")); err != nil {
		t.Fatalf("remove tracked symlink: %v", err)
	}
	if err := os.Symlink("new-target", filepath.Join(repoDir, "tracked-link")); err != nil {
		t.Fatalf("replace tracked symlink: %v", err)
	}
	writeGitHubBranchFixtureFile(t, repoDir, "untracked-exec.sh", []byte("#!/bin/sh\necho untracked\n"), 0o755)
	if err := os.Symlink("outside", filepath.Join(repoDir, "untracked-link")); err != nil {
		t.Fatalf("create untracked symlink: %v", err)
	}

	changes, err := collectGitHubBranchChanges(ctx, repoDir, "main")
	if err != nil {
		t.Fatalf("collectGitHubBranchChanges returned error: %v", err)
	}
	gotPaths := make([]string, 0, len(changes))
	byPath := make(map[string]githubBranchChange, len(changes))
	for _, change := range changes {
		gotPaths = append(gotPaths, change.Path)
		byPath[change.Path] = change
	}
	wantPaths := []string{"chmod.sh", "deleted.txt", "exec.sh", "normal.txt", "rename-new.txt", "rename-old.txt", "tracked-link", "untracked-exec.sh"}
	if strings.Join(gotPaths, "\x00") != strings.Join(wantPaths, "\x00") {
		t.Fatalf("unexpected deterministic paths:\n got %v\nwant %v", gotPaths, wantPaths)
	}
	assertGitHubBranchChange := func(path, mode, content string, deleted bool) {
		t.Helper()
		change, ok := byPath[path]
		if !ok {
			t.Fatalf("missing change for %s", path)
		}
		if change.Mode != mode || change.Delete != deleted || string(change.Content) != content {
			t.Fatalf("unexpected change for %s: mode=%q delete=%v content=%q", path, change.Mode, change.Delete, string(change.Content))
		}
	}
	assertGitHubBranchChange("chmod.sh", "100755", "#!/bin/sh\necho chmod now exec\n", false)
	assertGitHubBranchChange("deleted.txt", "100755", "", true)
	assertGitHubBranchChange("exec.sh", "100755", "#!/bin/sh\necho new\n", false)
	assertGitHubBranchChange("normal.txt", "100644", "normal updated\n", false)
	assertGitHubBranchChange("rename-new.txt", "100644", "rename me\n", false)
	assertGitHubBranchChange("rename-old.txt", "100644", "", true)
	assertGitHubBranchChange("tracked-link", "120000", "new-target", false)
	assertGitHubBranchChange("untracked-exec.sh", "100755", "#!/bin/sh\necho untracked\n", false)
	if _, ok := byPath["untracked-link"]; ok {
		t.Fatal("untracked symlink must be skipped")
	}
}

func TestCollectGitHubBranchChangesUsesMergeBaseAcrossLocalMainAdvancesAndFollowupSync(t *testing.T) {
	ctx := context.Background()
	repoDir := createGitHubBranchCollectionFixture(t, 0, 0)
	runGitHubBranchFixtureGit(t, repoDir, "switch", "-c", "task/issue")
	writeGitHubBranchFixtureFile(t, repoDir, "task-change.txt", []byte("task change\n"), 0o644)
	runGitHubBranchFixtureGit(t, repoDir, "add", "task-change.txt")
	runGitHubBranchFixtureGit(t, repoDir, "commit", "-m", "task change")

	runGitHubBranchFixtureGit(t, repoDir, "switch", "main")
	writeGitHubBranchFixtureFile(t, repoDir, "main-only.txt", []byte("main change\n"), 0o644)
	runGitHubBranchFixtureGit(t, repoDir, "add", "main-only.txt")
	runGitHubBranchFixtureGit(t, repoDir, "commit", "-m", "advance main")
	runGitHubBranchFixtureGit(t, repoDir, "switch", "task/issue")

	assertOnlyTaskChange := func(phase string) {
		t.Helper()
		changes, err := collectGitHubBranchChanges(ctx, repoDir, "main")
		if err != nil {
			t.Fatalf("%s collectGitHubBranchChanges: %v", phase, err)
		}
		if len(changes) != 1 || changes[0].Path != "task-change.txt" || changes[0].Delete || string(changes[0].Content) != "task change\n" {
			t.Fatalf("%s changes = %#v, want only task-authored addition", phase, changes)
		}
	}

	assertOnlyTaskChange("before follow-up sync")
	runGitHubBranchFixtureGit(t, repoDir, "merge", "--no-edit", "main")
	assertOnlyTaskChange("after follow-up sync")
}

func TestCollectGitHubBranchChangesLargeFixtureUsesBatchedModeLookup(t *testing.T) {
	ctx := context.Background()
	repoDir := createGitHubBranchCollectionFixture(t, 1000, 1000)
	var gitCalls int
	var modeLookupCalls int
	var modeLookupPathCount int
	var untrackedModeLookups int
	runGit := func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		gitCalls++
		if len(args) >= 4 && args[0] == "ls-files" && args[1] == "-s" {
			modeLookupCalls++
			for i, arg := range args {
				if arg != "--" {
					continue
				}
				for _, path := range args[i+1:] {
					modeLookupPathCount++
					if strings.HasPrefix(path, "untracked/") {
						untrackedModeLookups++
					}
				}
				break
			}
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}

	changes, err := collectGitHubBranchChangesWithGit(ctx, repoDir, "main", runGit)
	if err != nil {
		t.Fatalf("collectGitHubBranchChangesWithGit returned error: %v", err)
	}
	if len(changes) != 2000 {
		t.Fatalf("expected 2000 modified/untracked file changes, got %d", len(changes))
	}
	if gitCalls > 4 {
		t.Fatalf("expected bounded git subprocesses for 2000 files, got %d", gitCalls)
	}
	if modeLookupCalls != 1 {
		t.Fatalf("expected one batched tracked mode lookup for this fixture, got %d", modeLookupCalls)
	}
	if modeLookupPathCount != 1000 {
		t.Fatalf("expected mode lookup for 1000 tracked paths only, got %d", modeLookupPathCount)
	}
	if untrackedModeLookups != 0 {
		t.Fatalf("untracked files must not be passed to git ls-files -s, got %d", untrackedModeLookups)
	}
}

func TestGitHubTreeModesChunksLargePathLists(t *testing.T) {
	ctx := context.Background()
	paths := make([]string, 0, 300)
	for i := 0; i < 300; i++ {
		paths = append(paths, fmt.Sprintf("tracked/%03d-%s.txt", i, strings.Repeat("x", 300)))
	}
	calls := 0
	runGit := func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		calls++
		var b strings.Builder
		for i, arg := range args {
			if arg != "--" {
				continue
			}
			for _, path := range args[i+1:] {
				b.WriteString("100644 abcdef1234567890 0\t")
				b.WriteString(path)
				b.WriteByte(0)
			}
			break
		}
		return []byte(b.String()), nil
	}
	modes, err := gitHubTreeModes(ctx, t.TempDir(), paths, runGit)
	if err != nil {
		t.Fatalf("gitHubTreeModes returned error: %v", err)
	}
	if calls <= 1 || calls >= len(paths) {
		t.Fatalf("expected chunked bounded mode lookup calls, got %d for %d paths", calls, len(paths))
	}
	if len(modes) != len(paths) {
		t.Fatalf("expected %d parsed modes, got %d", len(paths), len(modes))
	}
}

func BenchmarkCollectGitHubBranchChangesLargeFixture(b *testing.B) {
	ctx := context.Background()
	repoDir := createGitHubBranchCollectionFixture(b, 1000, 1000)
	var gitCalls int64
	runGit := func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		atomic.AddInt64(&gitCalls, 1)
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		changes, err := collectGitHubBranchChangesWithGit(ctx, repoDir, "main", runGit)
		if err != nil {
			b.Fatalf("collectGitHubBranchChangesWithGit returned error: %v", err)
		}
		if len(changes) != 2000 {
			b.Fatalf("expected 2000 changes, got %d", len(changes))
		}
	}
	b.ReportMetric(float64(atomic.LoadInt64(&gitCalls))/float64(b.N), "gitcmds/op")
}

func createGitHubBranchCollectionFixture(tb testing.TB, trackedFiles, untrackedFiles int) string {
	tb.Helper()
	dir := tb.TempDir()
	runGitHubBranchFixtureGit(tb, dir, "init", "-b", "main")
	runGitHubBranchFixtureGit(tb, dir, "config", "user.email", "test@test.com")
	runGitHubBranchFixtureGit(tb, dir, "config", "user.name", "Test")
	writeGitHubBranchFixtureFile(tb, dir, "README.md", []byte("# Test\n"), 0o644)
	for i := 0; i < trackedFiles; i++ {
		writeGitHubBranchFixtureFile(tb, dir, fmt.Sprintf("tracked/%04d.txt", i), []byte("old\n"), 0o644)
	}
	runGitHubBranchFixtureGit(tb, dir, "add", ".")
	runGitHubBranchFixtureGit(tb, dir, "commit", "-m", "initial commit")
	for i := 0; i < trackedFiles; i++ {
		writeGitHubBranchFixtureFile(tb, dir, fmt.Sprintf("tracked/%04d.txt", i), []byte(fmt.Sprintf("new %04d\n", i)), 0o644)
	}
	for i := 0; i < untrackedFiles; i++ {
		writeGitHubBranchFixtureFile(tb, dir, fmt.Sprintf("untracked/%04d.txt", i), []byte(fmt.Sprintf("untracked %04d\n", i)), 0o644)
	}
	return dir
}

func writeGitHubBranchFixtureFile(tb testing.TB, repoDir, relPath string, content []byte, perm os.FileMode) {
	tb.Helper()
	absPath := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		tb.Fatalf("mkdir fixture file parent: %v", err)
	}
	if err := os.WriteFile(absPath, content, perm); err != nil {
		tb.Fatalf("write fixture file %s: %v", relPath, err)
	}
	if err := os.Chmod(absPath, perm); err != nil {
		tb.Fatalf("chmod fixture file %s: %v", relPath, err)
	}
}

func runGitHubBranchFixtureGit(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestGitHubIssueAPIMethods(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}

	var sawCreate, sawGet, sawComment, sawLabels bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_test" {
			t.Fatalf("unexpected authorization header for %s %s: %q", r.Method, r.URL.Path, got)
		}
		if got := r.Header.Get("Accept"); got != githubAPIAcceptHeaderValue {
			t.Fatalf("unexpected accept header for %s %s: %q", r.Method, r.URL.Path, got)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != githubAPIVersionHeaderValue {
			t.Fatalf("unexpected API version header for %s %s: %q", r.Method, r.URL.Path, got)
		}
		if r.Method == http.MethodGet {
			if got := r.Header.Get("Content-Type"); got != "" {
				t.Fatalf("GET request must not have a content type, got %q", got)
			}
		} else if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("unexpected content type for %s %s: %q", r.Method, r.URL.Path, got)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/issues":
			sawCreate = true
			body, _ := io.ReadAll(r.Body)
			if got, want := string(body), `{"assignees":["dev-bot"],"body":"Fix it","labels":["bug","approved"],"title":"Bug"}`; got != want {
				t.Fatalf("unexpected create issue payload: %s", got)
			}
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/openvibely/openvibely/issues/7","title":"Bug","body":"Fix it","state":"open","user":{"login":"alice"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"bug"},{"name":"approved"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/issues/7":
			sawGet = true
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/openvibely/openvibely/issues/7","title":"Bug","body":"Fix it","state":"open","user":{"login":"alice"},"assignees":[{"login":"dev-bot"}],"labels":[{"name":"bug"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/issues/7/comments":
			sawComment = true
			body, _ := io.ReadAll(r.Body)
			if got := string(body); got != `{"body":"working on it"}` {
				t.Fatalf("unexpected comment payload: %s", got)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/issues/7/labels":
			sawLabels = true
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if text != `{"labels":["in-progress","pr-opened"]}` {
				t.Fatalf("unexpected labels payload: %s", text)
			}
			_, _ = w.Write([]byte(`[{"name":"in-progress"},{"name":"pr-opened"}]`))
		default:
			t.Fatalf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}
	created, err := svc.CreateIssue(ctx, repo, GitHubCreateIssueRequest{Title: "Bug", Body: "Fix it", Labels: []string{"bug", "approved", "bug", ""}, Assignees: []string{"dev-bot"}})
	if err != nil {
		t.Fatalf("CreateIssue returned error: %v", err)
	}
	if created.Number != 7 || created.UserLogin != "alice" || len(created.Labels) != 2 {
		t.Fatalf("unexpected created issue: %#v", created)
	}
	issue, err := svc.GetIssue(ctx, repo, 7)
	if err != nil {
		t.Fatalf("GetIssue returned error: %v", err)
	}
	if issue.Number != 7 || issue.Title != "Bug" {
		t.Fatalf("unexpected issue: %#v", issue)
	}
	if err := svc.CommentOnIssue(ctx, repo, 7, "working on it"); err != nil {
		t.Fatalf("CommentOnIssue returned error: %v", err)
	}
	if err := svc.AddLabelsToIssue(ctx, repo, 7, []string{"in-progress", "pr-opened", "in-progress"}); err != nil {
		t.Fatalf("AddLabelsToIssue returned error: %v", err)
	}
	if !sawCreate || !sawGet || !sawComment || !sawLabels {
		t.Fatalf("expected all issue API endpoints to be called create=%v get=%v comment=%v labels=%v", sawCreate, sawGet, sawComment, sawLabels)
	}
}

func TestGitHubServiceEnsureIssueLabelsReusesAndCreatesLabels(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}
	var created int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/labels/bug":
			_, _ = w.Write([]byte(`{"name":"bug","color":"d73a4a"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/openvibely/openvibely/labels/performance":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/labels":
			created++
			body, _ := io.ReadAll(r.Body)
			if got, want := string(body), `{"color":"ededed","name":"performance"}`; got != want {
				t.Fatalf("unexpected create label payload: %s", got)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"name":"performance","color":"ededed"}`))
		default:
			t.Fatalf("unexpected label request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	if err := svc.EnsureIssueLabels(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, []string{"bug", "performance", "bug"}); err != nil {
		t.Fatalf("EnsureIssueLabels returned error: %v", err)
	}
	if created != 1 {
		t.Fatalf("expected one missing label to be created, got %d", created)
	}
}

func TestGitHubServiceEnsureIssueLabelsFailsOnProvisioningDenial(t *testing.T) {
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	if err := settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT); err != nil {
		t.Fatalf("set auth mode: %v", err)
	}
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set pat: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
	}))
	defer server.Close()
	svc := NewGitHubService(settingsRepo, "", "", "", "")
	svc.apiBaseURL = server.URL
	err := svc.EnsureIssueLabels(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, []string{"performance"})
	if err == nil || !strings.Contains(err.Error(), "creating GitHub label") {
		t.Fatalf("expected provisioning denial, got %v", err)
	}
}

func TestReplaceBranchHeadUsesAtomicForceWithLease(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set PAT: %v", err)
	}
	repoDir := createTestGitRepo(t)
	checkoutTestBranch(t, repoDir, "task/clean-history")

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	var pushArgs []string
	var pushEnv []string
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "push" {
			pushArgs = append([]string(nil), args...)
			pushEnv = append([]string(nil), extraEnv...)
			return []byte("ok"), nil
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}

	expected := strings.Repeat("a", 40)
	localHead, err := defaultRunGit(ctx, repoDir, nil, "rev-parse", "HEAD^{commit}")
	if err != nil {
		t.Fatalf("resolve local replacement head: %v", err)
	}
	headSHA, err := svc.ReplaceBranchHead(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubReplaceBranchHeadRequest{
		WorktreePath: repoDir,
		Branch:       "task/clean-history",
		ExpectedHead: expected,
	})
	if err != nil {
		t.Fatalf("ReplaceBranchHead returned error: %v", err)
	}
	if headSHA != strings.TrimSpace(string(localHead)) {
		t.Fatalf("ReplaceBranchHead returned head SHA %q, want local replacement head %q", headSHA, strings.TrimSpace(string(localHead)))
	}

	wantArgs := []string{
		"push",
		"--force-with-lease=refs/heads/task/clean-history:" + expected,
		"https://github.com/openvibely/openvibely.git",
		"HEAD:refs/heads/task/clean-history",
	}
	if strings.Join(pushArgs, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("unexpected push args: %#v", pushArgs)
	}
	if joined := strings.Join(pushArgs, " "); strings.Contains(joined, "ghp_test") {
		t.Fatalf("token leaked into command arguments: %q", joined)
	}
	if joined := strings.Join(pushEnv, "\n"); !strings.Contains(joined, "GIT_TERMINAL_PROMPT=0") || !strings.Contains(joined, "AUTHORIZATION: Basic") {
		t.Fatalf("expected non-interactive token environment, got %#v", pushEnv)
	}
}

func TestReplaceBranchHeadRefusesDirtyWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir := createTestGitRepo(t)
	checkoutTestBranch(t, repoDir, "task/clean-history")
	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}

	svc := NewGitHubService(nil, "", "", "", "")
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "push" {
			t.Fatal("dirty worktree must not be pushed")
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}

	_, err := svc.ReplaceBranchHead(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubReplaceBranchHeadRequest{
		WorktreePath: repoDir,
		Branch:       "task/clean-history",
		ExpectedHead: strings.Repeat("a", 40),
	})
	if err == nil || !strings.Contains(err.Error(), "worktree must be clean") {
		t.Fatalf("expected clean-worktree error, got %v", err)
	}
}

func TestReplaceBranchHeadRefusesMismatchedWorktreeBranch(t *testing.T) {
	ctx := context.Background()
	repoDir := createTestGitRepo(t)
	svc := NewGitHubService(nil, "", "", "", "")
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "push" {
			t.Fatal("mismatched worktree branch must not be pushed")
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}

	_, err := svc.ReplaceBranchHead(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubReplaceBranchHeadRequest{
		WorktreePath: repoDir,
		Branch:       "task/clean-history",
		ExpectedHead: strings.Repeat("a", 40),
	})
	if err == nil || !strings.Contains(err.Error(), "must be checked out on task branch") {
		t.Fatalf("expected worktree branch mismatch error, got %v", err)
	}
}

func checkoutTestBranch(t *testing.T, repoDir, branch string) {
	t.Helper()
	cmd := exec.Command("git", "checkout", "-b", branch)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("checkout test branch: %v\n%s", err, out)
	}
}

func TestReplaceBranchHeadDoesNotBypassFailedLease(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	settingsRepo := storeEnv.Stores.Settings
	if err := settingsRepo.Set(ctx, GitHubSettingPAT, "ghp_test"); err != nil {
		t.Fatalf("set PAT: %v", err)
	}
	repoDir := createTestGitRepo(t)
	checkoutTestBranch(t, repoDir, "task/clean-history")

	svc := NewGitHubService(settingsRepo, "", "", "", "")
	pushes := 0
	svc.runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "push" {
			pushes++
			return nil, fmt.Errorf("stale info: rejected")
		}
		return defaultRunGit(ctx, dir, extraEnv, args...)
	}

	_, err := svc.ReplaceBranchHead(ctx, &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, GitHubReplaceBranchHeadRequest{
		WorktreePath: repoDir,
		Branch:       "task/clean-history",
		ExpectedHead: strings.Repeat("a", 40),
	})
	if err == nil || !strings.Contains(err.Error(), "lease-guarded branch replacement") {
		t.Fatalf("expected guarded replacement error, got %v", err)
	}
	if pushes != 1 {
		t.Fatalf("expected one guarded push attempt, got %d", pushes)
	}
}

// newTreeTestGitHubService returns a service whose API base URL points at the
// supplied test server so createGitHubTree exercises the real HTTP paths.
func newTreeTestGitHubService(baseURL string) *GitHubService {
	svc := NewGitHubService(nil, "", "", "", "")
	svc.apiBaseURL = baseURL
	return svc
}

// decodeBlobContent extracts the raw file content from a git/blobs request body.
func decodeBlobContent(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decoding blob payload: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(payload.Content)
	if err != nil {
		t.Fatalf("decoding blob base64 content: %v", err)
	}
	return string(raw)
}

// decodeTreePayload returns the ordered tree entries from a git/trees request.
func decodeTreePayload(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var payload struct {
		BaseTree string           `json:"base_tree"`
		Tree     []map[string]any `json:"tree"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decoding tree payload: %v", err)
	}
	return payload.Tree
}

func TestCreateGitHubTreeParallelBlobUploadsOverlapWithinBound(t *testing.T) {
	const fileCount = 8
	if githubTreeBlobUploadConcurrency < 2 {
		t.Fatalf("test requires a concurrency bound of at least 2, got %d", githubTreeBlobUploadConcurrency)
	}

	var (
		mu          sync.Mutex
		inFlight    int
		maxInFlight int
		blobCount   int32
		treeCount   int32
		treeBody    []byte
	)
	// Hold every active worker until the test releases it. Once the configured
	// number of requests has entered, all worker slots remain occupied, so a
	// fifth request reaching the handler before release would violate the bound.
	boundReached := make(chan struct{})
	release := make(chan struct{})
	fifthEntered := make(chan struct{})
	var boundOnce, fifthOnce sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/blobs"):
			count := atomic.AddInt32(&blobCount, 1)
			content := decodeBlobContent(t, body)

			mu.Lock()
			inFlight++
			if inFlight > maxInFlight {
				maxInFlight = inFlight
			}
			current := inFlight
			mu.Unlock()

			if current == githubTreeBlobUploadConcurrency {
				boundOnce.Do(func() { close(boundReached) })
			}
			if count > int32(githubTreeBlobUploadConcurrency) {
				fifthOnce.Do(func() { close(fifthEntered) })
			}
			<-release

			mu.Lock()
			inFlight--
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"sha":"blob-%s"}`, content)
		case strings.HasSuffix(r.URL.Path, "/git/trees"):
			atomic.AddInt32(&treeCount, 1)
			treeBody = body
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"sha":"tree-sha"}`)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	svc := newTreeTestGitHubService(server.URL)
	changes := make([]githubBranchChange, fileCount)
	for i := range changes {
		changes[i] = githubBranchChange{
			Path:    fmt.Sprintf("dir/file-%02d.txt", i),
			Content: []byte(fmt.Sprintf("content-%02d", i)),
			Mode:    "100644",
		}
	}

	type treeResult struct {
		sha string
		err error
	}
	result := make(chan treeResult, 1)
	go func() {
		sha, err := svc.createGitHubTree(context.Background(), "token", &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, "base-tree", changes)
		result <- treeResult{sha: sha, err: err}
	}()

	select {
	case <-boundReached:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("blob uploads never filled the configured worker bound")
	}

	select {
	case <-fifthEntered:
		close(release)
		t.Fatalf("a fifth blob request entered while all %d worker slots were blocked", githubTreeBlobUploadConcurrency)
	case <-time.After(100 * time.Millisecond):
		close(release)
	}

	created := <-result
	if created.err != nil {
		t.Fatalf("createGitHubTree returned error: %v", created.err)
	}
	if created.sha != "tree-sha" {
		t.Fatalf("expected tree-sha, got %q", created.sha)
	}
	if got := atomic.LoadInt32(&blobCount); got != fileCount {
		t.Fatalf("expected %d blob requests, got %d", fileCount, got)
	}
	if got := atomic.LoadInt32(&treeCount); got != 1 {
		t.Fatalf("expected exactly one tree request, got %d", got)
	}

	mu.Lock()
	observed := maxInFlight
	mu.Unlock()
	if observed != githubTreeBlobUploadConcurrency {
		t.Fatalf("expected max in-flight to equal bound %d, observed %d", githubTreeBlobUploadConcurrency, observed)
	}

	// Tree entries must preserve deterministic input ordering and map each blob
	// SHA back to its originating path.
	entries := decodeTreePayload(t, treeBody)
	if len(entries) != fileCount {
		t.Fatalf("expected %d tree entries, got %d", fileCount, len(entries))
	}
	for i, entry := range entries {
		wantPath := fmt.Sprintf("dir/file-%02d.txt", i)
		if entry["path"] != wantPath {
			t.Fatalf("entry %d: expected path %q, got %q", i, wantPath, entry["path"])
		}
		wantSHA := fmt.Sprintf("blob-content-%02d", i)
		if entry["sha"] != wantSHA {
			t.Fatalf("entry %d (%s): expected sha %q, got %v", i, wantPath, wantSHA, entry["sha"])
		}
	}
}

func TestCreateGitHubTreeDeletionOnlyStartsNoBlobWorkers(t *testing.T) {
	var (
		blobCount int32
		treeBody  []byte
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/blobs"):
			atomic.AddInt32(&blobCount, 1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"sha":"unexpected"}`)
		case strings.HasSuffix(r.URL.Path, "/git/trees"):
			treeBody = body
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"sha":"tree-sha"}`)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	svc := newTreeTestGitHubService(server.URL)
	changes := []githubBranchChange{
		{Path: "a.txt", Mode: "100644", Delete: true},
		{Path: "b.txt", Mode: "100644", Delete: true},
		{Path: "module", Mode: "160000", Delete: true},
	}

	treeSHA, err := svc.createGitHubTree(context.Background(), "token", &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, "base-tree", changes)
	if err != nil {
		t.Fatalf("createGitHubTree returned error: %v", err)
	}
	if treeSHA != "tree-sha" {
		t.Fatalf("expected tree-sha, got %q", treeSHA)
	}
	if got := atomic.LoadInt32(&blobCount); got != 0 {
		t.Fatalf("expected zero blob requests for deletion-only changes, got %d", got)
	}

	entries := decodeTreePayload(t, treeBody)
	if len(entries) != len(changes) {
		t.Fatalf("expected %d tree entries, got %d", len(changes), len(entries))
	}
	for i, entry := range entries {
		if entry["path"] != changes[i].Path {
			t.Fatalf("entry %d: expected path %q, got %q", i, changes[i].Path, entry["path"])
		}
		if sha, ok := entry["sha"]; !ok || sha != nil {
			t.Fatalf("entry %d (%s): expected nil sha for deletion, got %v (present=%v)", i, changes[i].Path, sha, ok)
		}
		wantType := "blob"
		if changes[i].Mode == "160000" {
			wantType = "commit"
		}
		if entry["type"] != wantType {
			t.Fatalf("entry %d (%s): expected type %q, got %v", i, changes[i].Path, wantType, entry["type"])
		}
	}
}

func TestCreateGitHubTreeCancelsRemainingWorkOnBlobFailure(t *testing.T) {
	var (
		treeCount    int32
		queuedCount  int32
		blockedOnce  sync.Once
		canceledOnce sync.Once
	)
	blockedStarted := make(chan struct{})
	cancellationObserved := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/blobs"):
			content := decodeBlobContent(t, body)
			switch content {
			case "blocked":
				blockedOnce.Do(func() { close(blockedStarted) })
				<-r.Context().Done()
				canceledOnce.Do(func() { close(cancellationObserved) })
			case "boom":
				select {
				case <-blockedStarted:
				case <-time.After(5 * time.Second):
					t.Error("blocked sibling request did not start")
				}
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"blob failure"}`)
			case "queued":
				atomic.AddInt32(&queuedCount, 1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"sha":"blob-queued"}`)
			default:
				// Keep the remaining initial workers active until the failure
				// cancels their shared request context.
				<-r.Context().Done()
			}
		case strings.HasSuffix(r.URL.Path, "/git/trees"):
			atomic.AddInt32(&treeCount, 1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"sha":"tree-sha"}`)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	svc := newTreeTestGitHubService(server.URL)
	changes := []githubBranchChange{
		{Path: "blocked.txt", Content: []byte("blocked"), Mode: "100644"},
		{Path: "broken/path.txt", Content: []byte("boom"), Mode: "100644"},
		{Path: "peer-1.txt", Content: []byte("peer-1"), Mode: "100644"},
		{Path: "peer-2.txt", Content: []byte("peer-2"), Mode: "100644"},
		{Path: "queued.txt", Content: []byte("queued"), Mode: "100644"},
	}

	_, err := svc.createGitHubTree(context.Background(), "token", &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}, "base-tree", changes)
	if err == nil {
		t.Fatalf("expected error when a blob upload fails")
	}
	if !strings.Contains(err.Error(), "creating blob for broken/path.txt") {
		t.Fatalf("expected path-specific blob error, got %v", err)
	}
	select {
	case <-cancellationObserved:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked sibling request did not observe context cancellation")
	}
	if got := atomic.LoadInt32(&queuedCount); got != 0 {
		t.Fatalf("expected queued blob work not to reach the server after cancellation, got %d requests", got)
	}
	if got := atomic.LoadInt32(&treeCount); got != 0 {
		t.Fatalf("expected tree creation to be skipped after blob failure, got %d tree requests", got)
	}
}

// benchmarkCreateGitHubTree exercises createGitHubTree against a delayed mock so
// the parallel upload path is measured for representative file counts.
func benchmarkCreateGitHubTree(b *testing.B, fileCount int) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/blobs"):
			// Small delay simulates network latency so bounded concurrency is
			// exercised rather than instant local responses.
			time.Sleep(time.Millisecond)
			var payload struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(body, &payload)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"sha":"blob-%s"}`, payload.Content)
		case strings.HasSuffix(r.URL.Path, "/git/trees"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"sha":"tree-sha"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	svc := newTreeTestGitHubService(server.URL)
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}
	changes := make([]githubBranchChange, fileCount)
	for i := range changes {
		changes[i] = githubBranchChange{
			Path:    fmt.Sprintf("dir/file-%04d.txt", i),
			Content: []byte(fmt.Sprintf("content-%04d", i)),
			Mode:    "100644",
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := svc.createGitHubTree(context.Background(), "token", repo, "base-tree", changes); err != nil {
			b.Fatalf("createGitHubTree returned error: %v", err)
		}
	}
}

func BenchmarkCreateGitHubTree10Files(b *testing.B)  { benchmarkCreateGitHubTree(b, 10) }
func BenchmarkCreateGitHubTree50Files(b *testing.B)  { benchmarkCreateGitHubTree(b, 50) }
func BenchmarkCreateGitHubTree200Files(b *testing.B) { benchmarkCreateGitHubTree(b, 200) }

func TestGitHubRefAndErrorHelpers(t *testing.T) {
	if got := pathEscapeGitRef("refs/heads/feature/test branch"); got != "refs/heads/feature/test%20branch" {
		t.Fatalf("pathEscapeGitRef = %q", got)
	}
	cases := []struct {
		name string
		err  error
		fn   func(error) bool
		want bool
	}{
		{"not found", errors.New("github API request failed (404): nope"), isGitHubNotFoundError, true},
		{"already exists", errors.New("GitHub API request failed (422): already_exists"), isGitHubAlreadyExistsError, true},
		{"missing ref message", errors.New("reference does not exist"), isGitHubRefMissingError, true},
		{"ref exists", errors.New("github API request failed (422): reference already exists"), isGitHubRefAlreadyExistsError, true},
		{"non fast forward", errors.New("github API request failed (422): update is not a fast forward"), isGitHubNonFastForwardError, true},
		{"nil", nil, isGitHubNonFastForwardError, false},
	}
	for _, tc := range cases {
		if got := tc.fn(tc.err); got != tc.want {
			t.Fatalf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPublishExistingLocalCommitWithTokenUpdatesOrCreatesRefs(t *testing.T) {
	ctx := context.Background()
	type requestRecord struct {
		method string
		path   string
		body   string
		auth   string
	}
	var requests []requestRecord
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, requestRecord{method: r.Method, path: r.URL.Path, body: string(body), auth: r.Header.Get("Authorization")})
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/existing":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ref":"refs/heads/existing"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/openvibely/openvibely/git/refs/heads/feature/topic":
			http.Error(w, `{"message":"Reference does not exist"}`, http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/openvibely/openvibely/git/refs":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ref":"refs/heads/feature/topic"}`))
		default:
			t.Fatalf("unexpected GitHub request %s %s body=%s", r.Method, r.URL.Path, body)
		}
	}))
	defer server.Close()

	svc := NewGitHubService(nil, "", "", "", "")
	svc.apiBaseURL = server.URL
	repo := &GitHubRepoRef{Owner: "openvibely", Name: "openvibely"}
	if err := svc.publishExistingLocalCommitWithToken(ctx, "token-1", repo, " existing ", " abc123 ", true); err != nil {
		t.Fatalf("publish existing ref: %v", err)
	}
	if err := svc.publishExistingLocalCommitWithToken(ctx, "token-2", repo, "feature/topic", "def456", false); err != nil {
		t.Fatalf("publish missing ref: %v", err)
	}
	if len(requests) != 3 {
		t.Fatalf("expected 3 GitHub requests, got %#v", requests)
	}
	if requests[0].method != http.MethodPatch || requests[0].auth != "Bearer token-1" || !strings.Contains(requests[0].body, `"force":true`) || !strings.Contains(requests[0].body, `"sha":"abc123"`) {
		t.Fatalf("unexpected existing-ref patch: %#v", requests[0])
	}
	if requests[1].method != http.MethodPatch || requests[1].path != "/repos/openvibely/openvibely/git/refs/heads/feature/topic" {
		t.Fatalf("unexpected missing-ref patch: %#v", requests[1])
	}
	if requests[2].method != http.MethodPost || !strings.Contains(requests[2].body, `"ref":"refs/heads/feature/topic"`) || !strings.Contains(requests[2].body, `"sha":"def456"`) {
		t.Fatalf("unexpected ref create: %#v", requests[2])
	}
	if err := svc.publishExistingLocalCommitWithToken(ctx, "token", repo, " ", "sha", false); err == nil || !strings.Contains(err.Error(), "branch and sha are required") {
		t.Fatalf("expected blank branch validation error, got %v", err)
	}
}

func TestRecoverProjectRepoPreservesExistingPathsAndAllowsRetry(t *testing.T) {
	storeEnv := teststores.New(t)
	settings := storeEnv.Stores.Settings
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	requireNoError(t, settings.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	requireNoError(t, settings.Set(ctx, GitHubSettingPAT, "pat"))
	root := t.TempDir()
	svc := NewGitHubService(settings, "", "", "", root)
	dest := filepath.Join(root, "recover-test")
	calls := 0
	fail := true
	svc.runGit = func(_ context.Context, _ string, _ []string, args ...string) ([]byte, error) {
		calls++
		if len(args) != 3 || args[0] != "clone" || args[2] != dest {
			t.Fatalf("unexpected git args: %v", args)
		}
		requireNoError(t, os.WriteFile(filepath.Join(dest, "checkout.txt"), []byte("checkout"), 0600))
		if fail {
			return nil, fmt.Errorf("clone failed")
		}
		return nil, nil
	}
	recoverRepo := func() error {
		return svc.RecoverProjectRepo(ctx, "recover-test", dest, "https://github.com/acme/widgets")
	}
	if err := svc.RecoverProjectRepo(ctx, "recover-test", filepath.Join(root, "other"), "https://github.com/acme/widgets"); err == nil {
		t.Fatal("accepted unmanaged path")
	}
	requireNoError(t, os.WriteFile(dest, []byte("keep"), 0600))
	if err := recoverRepo(); err == nil {
		t.Fatal("accepted existing file")
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "keep" {
		t.Fatal("existing file modified")
	}
	requireNoError(t, os.Remove(dest))
	requireNoError(t, os.Symlink(filepath.Join(root, "missing-target"), dest))
	if err := recoverRepo(); err == nil {
		t.Fatal("accepted dangling symlink")
	}
	if _, err := os.Readlink(dest); err != nil {
		t.Fatal("symlink modified")
	}
	requireNoError(t, os.Remove(dest))
	if calls != 0 {
		t.Fatal("cloned into protected path")
	}
	if err := recoverRepo(); err == nil {
		t.Fatal("expected clone failure")
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatal("incomplete checkout was not cleaned up")
	}
	fail = false
	requireNoError(t, recoverRepo())
	if err := recoverRepo(); err == nil {
		t.Fatal("accepted existing checkout")
	}
	if calls != 2 {
		t.Fatalf("unexpected clone count %d", calls)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "checkout.txt")); err != nil || string(data) != "checkout" {
		t.Fatal("checkout modified")
	}
}

func TestProjectRecoveryAndURLChangeSerialize(t *testing.T) {
	for _, recoveryFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("recoveryFirst=%t", recoveryFirst), func(t *testing.T) {
			env := teststores.New(t)
			ctx, cancel := context.WithTimeout(testOrgContext(t), 5*time.Second)
			defer cancel()
			settings := env.Stores.Settings
			requireNoError(t, settings.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
			requireNoError(t, settings.Set(ctx, GitHubSettingPAT, "pat"))
			root := t.TempDir()
			dest := filepath.Join(root, "project")
			svc := NewGitHubService(settings, "", "", "", root)
			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			svc.runGit = func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, error) {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if args[2] == dest {
					return nil, fmt.Errorf("recovery failed")
				}
				if err := os.MkdirAll(args[2], 0755); err != nil {
					return nil, err
				}
				return nil, os.WriteFile(filepath.Join(args[2], "new-checkout.txt"), []byte("keep"), 0600)
			}
			recoverRepo := func() error { return svc.RecoverProjectRepo(ctx, "project", dest, "https://github.com/acme/old") }
			changeURL := func() error {
				return svc.RecloneProjectRepoAndSave(ctx, "project", dest, "https://github.com/acme/new", func(string, string) error { return nil })
			}
			first, second := recoverRepo, changeURL
			if !recoveryFirst {
				first, second = changeURL, recoverRepo
			}
			firstDone, secondDone := make(chan error, 1), make(chan error, 1)
			go func() { firstDone <- first() }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first clone did not start")
			}
			go func() { secondDone <- second() }()
			select {
			case <-entered:
				t.Fatal("second clone started before first finished")
			case err := <-secondDone:
				t.Fatalf("second operation did not wait: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			unblock()
			var firstErr, secondErr error
			select {
			case firstErr = <-firstDone:
			case <-ctx.Done():
				t.Fatal("first operation stuck")
			}
			select {
			case secondErr = <-secondDone:
			case <-ctx.Done():
				t.Fatal("second operation stuck")
			}
			recoveryErr, saveErr := firstErr, secondErr
			if !recoveryFirst {
				recoveryErr, saveErr = secondErr, firstErr
			}
			if recoveryErr == nil {
				t.Fatal("expected failed recovery or refusal to overwrite new checkout")
			}
			requireNoError(t, saveErr)
			data, err := os.ReadFile(filepath.Join(dest, "new-checkout.txt"))
			requireNoError(t, err)
			if string(data) != "keep" {
				t.Fatal("replacement checkout changed")
			}
		})
	}
}

func TestProjectCloneLockCancellationAndIndependentProjects(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	settings := env.Stores.Settings
	requireNoError(t, settings.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	requireNoError(t, settings.Set(ctx, GitHubSettingPAT, "pat"))
	root := t.TempDir()
	svc := NewGitHubService(settings, "", "", "", root)
	unlock, err := svc.lockProjectClone(ctx, "busy")
	requireNoError(t, err)
	defer unlock()
	svc.runGit = func(_ context.Context, _ string, _ []string, args ...string) ([]byte, error) {
		if filepath.Base(args[2]) != "other" {
			t.Errorf("cancelled request invoked git: %v", args)
		}
		return nil, os.MkdirAll(args[2], 0755)
	}
	for _, operation := range []string{"recover", "reclone", "clone"} {
		t.Run(operation, func(t *testing.T) {
			waiting, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
			defer cancel()
			var err error
			switch operation {
			case "recover":
				err = svc.RecoverProjectRepo(waiting, "busy", filepath.Join(root, "busy"), "https://github.com/acme/old")
			case "reclone":
				err = svc.RecloneProjectRepoAndSave(waiting, "busy", filepath.Join(root, "busy"), "https://github.com/acme/new", func(string, string) error { return nil })
			case "clone":
				_, _, err = svc.CloneProjectRepo(waiting, "busy", "https://github.com/acme/new")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected cancelled wait, got %v", err)
			}
		})
	}
	independent, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, _, err = svc.CloneProjectRepo(independent, "other", "https://github.com/acme/other")
	requireNoError(t, err)
	if _, err := os.Stat(filepath.Join(root, "busy")); !os.IsNotExist(err) {
		t.Fatal("waiting requests touched the checkout")
	}
}

func TestCollectGitHubBranchChangesIgnoresMatchingTag(t *testing.T) {
	dir := createTestGitRepo(t)
	runGitTest(t, dir, "branch", "release")
	runGitTest(t, dir, "switch", "-c", "task/login")
	writeAndCommitTestFile(t, dir, "login.go", "implementation", "add login")
	runGitTest(t, dir, "tag", "release")
	writeAndCommitTestFile(t, dir, "login_test.go", "tests", "test login")

	for _, warnings := range []string{"true", "false"} {
		t.Run("warnAmbiguousRefs="+warnings, func(t *testing.T) {
			runGitTest(t, dir, "config", "core.warnAmbiguousRefs", warnings)
			changes, err := collectGitHubBranchChanges(t.Context(), dir, "release")
			if err != nil {
				t.Fatal(err)
			}
			if len(changes) != 2 || changes[0].Path != "login.go" || changes[1].Path != "login_test.go" {
				t.Fatalf("expected both task files relative to the release branch, got %#v", changes)
			}
		})
	}
}
