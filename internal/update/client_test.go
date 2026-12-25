package update

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/testutil/retrytest"
)

func TestCanonicalJSONUsesRFC8785NumberSerialization(t *testing.T) {
	input := json.RawMessage(`{"numbers":[333333333.33333329,1E30,4.50,2e-3,0.000000000000000000000000001]}`)
	got, err := canonicalJSON(input)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"numbers":[333333333.3333333,1e+30,4.5,0.002,1e-27]}`
	if string(got) != want {
		t.Fatalf("canonical JSON = %s, want %s", got, want)
	}
}

func TestClientSourceCheckIsMetricOnlyAndPersistsSuccess(t *testing.T) {
	calls := 0
	unsetEnvForTest(t, installIDOptOutEnvForTest)
	var request map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/updates/check" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(CheckResponse{SchemaVersion: 1, UpdateAvailable: true, LatestVersion: "9.9.9", Action: "manual", Message: "upgrade"})
	}))
	defer srv.Close()
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	client := NewClient(ClientConfig{ServiceURL: srv.URL, Channel: "main", StatePath: filepath.Join(dir, "update-state.json"), HTTPClient: srv.Client(), Now: func() time.Time { return now }, Random: func(time.Duration) time.Duration { return 0 }})
	current := CurrentBuild{Build: buildinfo.Build{Version: "dev-abc", Commit: "abc", OS: "darwin", Arch: "arm64"}, Distribution: buildinfo.DistributionSource}
	result, checked, err := client.CheckIfDue(retrytest.Context(), current)
	if err != nil || !checked {
		t.Fatalf("result=%#v checked=%v err=%v", result, checked, err)
	}
	if result != nil {
		t.Fatalf("source check exposed update state: %#v", result)
	}
	if len(request) != 8 || request["distribution"] != buildinfo.DistributionSource {
		t.Fatalf("request=%#v", request)
	}
	if _, err := os.Stat(filepath.Join(dir, "update-state.json")); err != nil {
		t.Fatal(err)
	}
	if _, checked, err := client.CheckIfDue(retrytest.Context(), current); err != nil || checked {
		t.Fatalf("second checked=%v err=%v", checked, err)
	}
}

func TestClientRejectsUnsupportedSchema(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"schema_version":2}`)) }))
	defer srv.Close()
	client := NewClient(ClientConfig{ServiceURL: srv.URL, Channel: "stable", StatePath: filepath.Join(t.TempDir(), "state.json"), HTTPClient: srv.Client()})
	_, _, err := client.CheckIfDue(context.Background(), CurrentBuild{Build: buildinfo.Build{Version: "1.0.0", Commit: "a", OS: "linux", Arch: "amd64"}, Distribution: buildinfo.DistributionBinary})
	if err == nil {
		t.Fatal("unsupported schema accepted")
	}
}

func cachedReleaseFixture(now time.Time, target Target, action string) *VerifiedRelease {
	return &VerifiedRelease{
		Metadata: ReleaseMetadata{
			Version:   "0.6.0",
			Channel:   "stable",
			ExpiresAt: now.Add(time.Hour),
			Targets:   []Target{target},
		},
		Target:         target,
		ApplySupported: true,
		Action:         action,
	}
}

func TestCheckIfDueRejectsCachedReleaseForDifferentBuild(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	target := Target{ID: "linux-amd64", Kind: "executable", OS: "linux", Arch: "amd64", URL: "https://updates.example.test/app.tar.gz", Filetype: "tar.gz", Size: 3, SHA256: "0000000000000000000000000000000000000000000000000000000000000000"}
	cases := []struct {
		name    string
		current CurrentBuild
		release *VerifiedRelease
	}{
		{
			name:    "wrong architecture",
			current: CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", OS: "linux", Arch: "arm64"}, Distribution: buildinfo.DistributionBinary},
			release: cachedReleaseFixture(now, target, "download"),
		},
		{
			name:    "binary build rejects desktop app bundle",
			current: CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", OS: "darwin", Arch: "arm64"}, Distribution: buildinfo.DistributionBinary},
			release: cachedReleaseFixture(now, Target{ID: "mac-app", Kind: "app_bundle", OS: "darwin", Arch: "arm64"}, "download"),
		},
		{
			name:    "desktop bundle build rejects executable",
			current: CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", OS: "darwin", Arch: "arm64"}, Distribution: buildinfo.DistributionDesktop},
			release: cachedReleaseFixture(now, Target{ID: "mac-executable", Kind: "executable", OS: "darwin", Arch: "arm64"}, "download"),
		},
		{
			name:    "action mismatch",
			current: CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", OS: "linux", Arch: "amd64"}, Distribution: buildinfo.DistributionBinary},
			release: cachedReleaseFixture(now, target, "container"),
		},
		{
			name:    "cached target differs from metadata",
			current: CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", OS: "linux", Arch: "amd64"}, Distribution: buildinfo.DistributionBinary},
			release: func() *VerifiedRelease {
				release := cachedReleaseFixture(now, target, "download")
				release.Target.Arch = "arm64"
				return release
			}(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(ClientConfig{
				Channel:   "stable",
				StatePath: filepath.Join(t.TempDir(), "state.json"),
				Now:       func() time.Time { return now },
			})
			if err := client.saveState(persistedClientState{LastSuccessfulCheck: now.Add(-time.Hour), Cached: tc.release}); err != nil {
				t.Fatal(err)
			}
			release, checked, err := client.CheckIfDue(context.Background(), tc.current)
			if err != nil || checked {
				t.Fatalf("release=%#v checked=%v err=%v, want throttled check without error", release, checked, err)
			}
			if release != nil {
				t.Fatalf("inapplicable cached release exposed: %#v", release)
			}
		})
	}
}

func TestCheckIfDueHidesCachedReleaseThatIsNotNewerThanCurrent(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := NewClient(ClientConfig{
		ServiceURL: "https://updates.example.test",
		Channel:    "stable",
		StatePath:  statePath,
		Now:        func() time.Time { return now },
		Random:     func(time.Duration) time.Duration { return 0 },
	})
	if err := client.saveState(persistedClientState{
		LastSuccessfulCheck: now.Add(-time.Hour),
		Cached:              &VerifiedRelease{Metadata: ReleaseMetadata{Version: "0.4.103", Channel: "stable", ExpiresAt: now.Add(time.Hour)}},
	}); err != nil {
		t.Fatal(err)
	}

	current := CurrentBuild{Build: buildinfo.Build{Version: "0.4.104", Commit: "abc", OS: "darwin", Arch: "arm64"}, Distribution: buildinfo.DistributionBinary}
	release, checked, err := client.CheckIfDue(context.Background(), current)
	if err != nil {
		t.Fatal(err)
	}
	if checked {
		t.Fatal("recent successful check should still throttle")
	}
	if release != nil {
		t.Fatalf("stale cached release was exposed: %#v", release.Metadata)
	}
}

func TestCheckIfDueHidesStaleCachedReleaseDuringRetryBackoff(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := NewClient(ClientConfig{
		ServiceURL: "https://updates.example.test",
		Channel:    "stable",
		StatePath:  statePath,
		Now:        func() time.Time { return now },
		Random:     func(time.Duration) time.Duration { return 0 },
	})
	if err := client.saveState(persistedClientState{
		NextAttempt: now.Add(time.Hour),
		Cached:      &VerifiedRelease{Metadata: ReleaseMetadata{Version: "0.4.103", Channel: "stable", ExpiresAt: now.Add(time.Hour)}},
	}); err != nil {
		t.Fatal(err)
	}

	current := CurrentBuild{Build: buildinfo.Build{Version: "0.4.104", Commit: "abc", OS: "linux", Arch: "amd64"}, Distribution: buildinfo.DistributionBinary}
	release, checked, err := client.CheckIfDue(context.Background(), current)
	if err != nil {
		t.Fatal(err)
	}
	if checked {
		t.Fatal("retry backoff should skip network check")
	}
	if release != nil {
		t.Fatalf("stale cached release was exposed during backoff: %#v", release.Metadata)
	}
}

func TestCheckIfDueRetriesAfterReleaseVerificationFailureWithoutSuccessThrottle(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	requests := 0
	metadata := ReleaseMetadata{
		SchemaVersion:         1,
		Version:               "0.6.0",
		Commit:                "def",
		Channel:               "stable",
		PublishedAt:           now.Add(-time.Hour),
		ExpiresAt:             now.Add(24 * time.Hour),
		ReleaseNotesURL:       "https://openvibely.ai/releases/0.6.0",
		MinimumUpdaterVersion: "0.1.0",
		Targets: []Target{{
			ID:       "binary-linux-amd64",
			Kind:     "executable",
			OS:       "linux",
			Arch:     "amd64",
			URL:      "https://downloads.openvibely.ai/openvibely",
			Filename: "openvibely",
			Filetype: "binary",
			Size:     3,
			SHA256:   hex.EncodeToString(make([]byte, 32)),
		}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		response := signedCheckResponse(t, private, metadata)
		if requests == 1 {
			response.Release.Signatures[0].Value = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Fatal(err)
		}
	}))
	defer srv.Close()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := NewClient(ClientConfig{
		ServiceURL: srv.URL,
		Channel:    "stable",
		StatePath:  statePath,
		HTTPClient: srv.Client(),
		PublicKeys: map[string]ed25519.PublicKey{"release": public},
		Now:        func() time.Time { return now },
		Random:     func(time.Duration) time.Duration { return 0 },
	})
	current := CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", Commit: "abc", OS: "linux", Arch: "amd64"}, Distribution: buildinfo.DistributionBinary}

	if release, checked, err := client.CheckIfDue(context.Background(), current); err == nil || !checked || release != nil {
		t.Fatalf("first release=%#v checked=%v err=%v, want verification failure", release, checked, err)
	}
	state, err := client.loadState()
	if err != nil {
		t.Fatal(err)
	}
	if !state.LastSuccessfulCheck.IsZero() {
		t.Fatalf("verification failure persisted successful check %v", state.LastSuccessfulCheck)
	}
	if state.Failures != 1 || !state.NextAttempt.Equal(now.Add(time.Minute)) {
		t.Fatalf("failure state failures=%d next_attempt=%v", state.Failures, state.NextAttempt)
	}
	if requests != 1 {
		t.Fatalf("requests=%d, want 1", requests)
	}

	now = state.NextAttempt.Add(-time.Nanosecond)
	if release, checked, err := client.CheckIfDue(context.Background(), current); err != nil || checked || release != nil {
		t.Fatalf("before retry release=%#v checked=%v err=%v, want retry gate", release, checked, err)
	}
	if requests != 1 {
		t.Fatalf("requests before retry=%d, want 1", requests)
	}

	now = state.NextAttempt
	release, checked, err := client.CheckIfDue(context.Background(), current)
	if err != nil || !checked || release == nil {
		t.Fatalf("retry release=%#v checked=%v err=%v, want verified release", release, checked, err)
	}
	if release.Metadata.Version != "0.6.0" {
		t.Fatalf("release version=%q", release.Metadata.Version)
	}
	if requests != 2 {
		t.Fatalf("requests after retry=%d, want 2", requests)
	}
	state, err = client.loadState()
	if err != nil {
		t.Fatal(err)
	}
	if !state.LastSuccessfulCheck.Equal(now) || state.Failures != 0 || !state.NextAttempt.Equal(now.Add(24*time.Hour)) || state.Cached == nil {
		t.Fatalf("successful retry state=%#v", state)
	}

	if cached, checked, err := client.CheckIfDue(context.Background(), current); err != nil || checked || cached == nil || cached.Metadata.Version != "0.6.0" {
		t.Fatalf("cached release=%#v checked=%v err=%v, want success throttle", cached, checked, err)
	}
	if requests != 2 {
		t.Fatalf("requests after success throttle=%d, want 2", requests)
	}
}

func TestCheckIfDueRecoversFromFutureScheduleTimestamps(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	unsetEnvForTest(t, installIDOptOutEnvForTest)
	corrected := time.Unix(1704067200, 0).UTC() // January 1 noon UTC
	ahead := corrected.Add(30 * 24 * time.Hour)
	metadata := ReleaseMetadata{
		SchemaVersion:         1,
		Version:               "0.6.0",
		Commit:                "def",
		Channel:               "stable",
		PublishedAt:           corrected.Add(-time.Hour),
		ExpiresAt:             corrected.Add(24 * time.Hour),
		ReleaseNotesURL:       "https://openvibely.ai/releases/0.6.0",
		MinimumUpdaterVersion: "0.1.0",
		Targets: []Target{{
			ID:       "binary-linux-amd64",
			Kind:     "executable",
			OS:       "linux",
			Arch:     "amd64",
			URL:      "https://downloads.openvibely.ai/openvibely",
			Filename: "openvibely",
			Filetype: "binary",
			Size:     3,
			SHA256:   hex.EncodeToString(make([]byte, 32)),
		}},
	}
	current := CurrentBuild{Build: buildinfo.Build{Version: "0.5.0", Commit: "abc", OS: "linux", Arch: "amd64"}, Distribution: buildinfo.DistributionBinary}
	requests, failures := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests <= failures {
			w.Header().Set("Retry-After", "121") // Keep the failure a single HTTP attempt.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if err := json.NewEncoder(w).Encode(signedCheckResponse(t, private, metadata)); err != nil {
			t.Fatal(err)
		}
	}))
	defer srv.Close()
	statePath := filepath.Join(t.TempDir(), "update-state.json")
	// newClient simulates a process started at the given time with the shared state path.
	newClient := func(now time.Time) *Client {
		return NewClient(ClientConfig{ServiceURL: srv.URL, Channel: "stable", StatePath: statePath, HTTPClient: srv.Client(), PublicKeys: map[string]ed25519.PublicKey{"release": public}, Now: func() time.Time { return now }, Random: func(time.Duration) time.Duration { return 0 }})
	}

	t.Run("valid offer after correction survives restart", func(t *testing.T) {
		requests, failures = 0, 0
		if err := newClient(corrected).saveState(persistedClientState{LastSuccessfulCheck: ahead, NextAttempt: ahead.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		release, checked, err := newClient(corrected).CheckIfDue(context.Background(), current)
		if err != nil || !checked || requests != 1 || release == nil || release.Metadata.Version != "0.6.0" {
			t.Fatalf("clock-corrected state suppressed the update check: release=%#v checked=%v err=%v requests=%d", release, checked, err, requests)
		}
		state, err := newClient(corrected).loadState()
		if err != nil {
			t.Fatal(err)
		}
		if !state.LastSuccessfulCheck.Equal(corrected) || !state.NextAttempt.Equal(corrected.Add(24*time.Hour)) {
			t.Fatalf("persisted timing after correction: last=%v next=%v", state.LastSuccessfulCheck, state.NextAttempt)
		}
		// After a restart within the daily window the success throttle applies and no request is sent.
		if release, checked, err := newClient(corrected.Add(time.Hour)).CheckIfDue(context.Background(), current); err != nil || checked || release == nil || requests != 1 {
			t.Fatalf("restart inside daily window: release=%#v checked=%v err=%v requests=%d", release, checked, err, requests)
		}
	})

	t.Run("failed first request after correction retries with backoff", func(t *testing.T) {
		requests, failures = 0, 1
		if err := newClient(corrected).saveState(persistedClientState{LastSuccessfulCheck: ahead, NextAttempt: ahead.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if release, checked, err := newClient(corrected).CheckIfDue(context.Background(), current); err == nil || !checked || release != nil {
			t.Fatalf("first failed request: release=%#v checked=%v err=%v", release, checked, err)
		}
		state, err := newClient(corrected).loadState()
		if err != nil {
			t.Fatal(err)
		}
		if !state.LastSuccessfulCheck.IsZero() || state.Failures != 1 || !state.NextAttempt.Equal(corrected.Add(time.Minute)) {
			t.Fatalf("failure after correction persisted last=%v failures=%d next=%v", state.LastSuccessfulCheck, state.Failures, state.NextAttempt)
		}
		// A restart before the one-minute retry must not send a request.
		if _, checked, err := newClient(corrected.Add(30*time.Second)).CheckIfDue(context.Background(), current); checked || err != nil || requests != 1 {
			t.Fatalf("before retry: checked=%v err=%v requests=%d", checked, err, requests)
		}
		// Fail the recovery retry too: the next backoff is two minutes from the retry time.
		failures = 2
		if _, checked, err := newClient(corrected.Add(time.Minute)).CheckIfDue(context.Background(), current); !checked || err == nil || requests != 2 {
			t.Fatalf("failed recovery retry: checked=%v err=%v requests=%d", checked, err, requests)
		}
		state, err = newClient(corrected).loadState()
		if err != nil {
			t.Fatal(err)
		}
		if state.Failures != 2 || !state.NextAttempt.Equal(corrected.Add(3*time.Minute)) {
			t.Fatalf("second failure next=%v failures=%d", state.NextAttempt, state.Failures)
		}
		// A successful retry after restart returns the fresh offer.
		release, checked, err := newClient(corrected.Add(3*time.Minute)).CheckIfDue(context.Background(), current)
		if err != nil || !checked || release == nil || release.Metadata.Version != "0.6.0" || requests != 3 {
			t.Fatalf("recovered retry: release=%#v checked=%v err=%v requests=%d", release, checked, err, requests)
		}
	})

	t.Run("short retries recover after a 12-hour clock correction", func(t *testing.T) {
		for _, count := range []int{1, 2} {
			requests, failures = 0, 0
			ahead := corrected.Add(12 * time.Hour)
			state := persistedClientState{Failures: count, NextAttempt: ahead.Add(time.Duration(count) * time.Minute)}
			if err := newClient(ahead).saveState(state); err != nil {
				t.Fatal(err)
			}
			if _, checked, err := newClient(corrected).CheckIfDue(context.Background(), current); err != nil || !checked || requests != 1 {
				t.Errorf("failures=%d checked=%v err=%v requests=%d", count, checked, err, requests)
			}
		}
	})

	t.Run("previous success does not block retries after clock correction", func(t *testing.T) {
		requests, failures = 0, 1
		ahead := corrected.Add(12 * time.Hour)
		state := persistedClientState{
			LastSuccessfulCheck: ahead.Add(-24 * time.Hour),
			Failures:            1,
			NextAttempt:         ahead.Add(time.Minute),
		}
		if err := newClient(ahead).saveState(state); err != nil {
			t.Fatal(err)
		}
		if _, checked, err := newClient(corrected).CheckIfDue(context.Background(), current); !checked || err == nil || requests != 1 {
			t.Fatalf("retry after correction: checked=%v err=%v requests=%d", checked, err, requests)
		}
		if _, checked, err := newClient(corrected.Add(time.Minute)).CheckIfDue(context.Background(), current); checked || err != nil || requests != 1 {
			t.Fatalf("retry before backoff expired: checked=%v err=%v requests=%d", checked, err, requests)
		}
		if _, checked, err := newClient(corrected.Add(2*time.Minute)).CheckIfDue(context.Background(), current); !checked || err != nil || requests != 2 {
			t.Fatalf("retry after backoff: checked=%v err=%v requests=%d", checked, err, requests)
		}
	})

	t.Run("legitimate three-failure cooldown still skips network", func(t *testing.T) {
		requests, failures = 0, 0
		if err := newClient(corrected).saveState(persistedClientState{Failures: 3, NextAttempt: corrected.Add(24 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if _, checked, err := newClient(corrected).CheckIfDue(context.Background(), current); checked || err != nil || requests != 0 {
			t.Fatalf("cooldown bypassed: checked=%v err=%v requests=%d", checked, err, requests)
		}
	})
}

func TestClientPausesForDayAfterThreeFailures(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			now := time.Unix(1700000000, 0).UTC()
			requests := 0
			fail := true
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if fail {
					w.Header().Set("Retry-After", "121") // Exercise update cooldown after HTTP retries decline the delay.
					w.WriteHeader(status)
					return
				}
				_ = json.NewEncoder(w).Encode(CheckResponse{SchemaVersion: 1})
			}))
			defer srv.Close()
			cfg := ClientConfig{ServiceURL: srv.URL, Channel: "stable", StatePath: filepath.Join(t.TempDir(), "state.json"), HTTPClient: srv.Client(), Now: func() time.Time { return now }, Random: func(max time.Duration) time.Duration { return max / 2 }}
			client := NewClient(cfg)
			current := CurrentBuild{Build: buildinfo.Build{Version: "dev-unknown", Commit: "unknown", OS: "darwin", Arch: "arm64"}, Distribution: buildinfo.DistributionDesktop}
			// Two full batches verify that the budget resets after each cooldown.
			for batch := 0; batch < 2; batch++ {
				for attempt := 1; attempt <= 3; attempt++ {
					if _, checked, err := client.CheckIfDue(context.Background(), current); !checked || err == nil {
						t.Fatalf("batch=%d attempt=%d checked=%v err=%v", batch, attempt, checked, err)
					}
					wantRequests := batch*3 + attempt
					if requests != wantRequests {
						t.Fatalf("requests=%d want=%d", requests, wantRequests)
					}
					state, err := client.loadState()
					if err != nil {
						t.Fatal(err)
					}
					delay := time.Duration(attempt) * time.Minute
					delay += delay / 8
					if attempt == 3 {
						delay = 24 * time.Hour
					}
					if state.Failures != attempt || !state.NextAttempt.Equal(now.Add(delay)) {
						t.Fatalf("failures=%d next=%v want=%v", state.Failures, state.NextAttempt, now.Add(delay))
					}
					// A process restart must not bypass backoff or the daily pause.
					client = NewClient(cfg)
					now = state.NextAttempt.Add(-time.Nanosecond)
					if _, checked, err := client.CheckIfDue(context.Background(), current); checked || err != nil || requests != wantRequests {
						t.Fatalf("during cooldown: checked=%v err=%v requests=%d", checked, err, requests)
					}
					now = state.NextAttempt
				}
			}
			fail = false
			if _, checked, err := client.CheckIfDue(context.Background(), current); !checked || err != nil {
				t.Fatalf("recovery: checked=%v err=%v", checked, err)
			}
			state, err := client.loadState()
			if err != nil {
				t.Fatal(err)
			}
			if state.Failures != 0 || !state.LastSuccessfulCheck.Equal(now) {
				t.Fatalf("success did not reset failures: %+v", state)
			}
			if _, checked, err := client.CheckIfDue(context.Background(), current); checked || err != nil || requests != 7 {
				t.Fatalf("after success: checked=%v err=%v requests=%d", checked, err, requests)
			}
		})
	}
}
