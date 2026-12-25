package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/stretchr/testify/require"
)

func TestUpdateSettingsSaveAndRender(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	project := createProject(t, h, "Updates")
	coordinator := update.NewCoordinator(nil, update.CurrentBuild{Distribution: "binary"}, "stable", nil, nil, false, "", nil)
	statePath := filepath.Join(t.TempDir(), "updates.json")
	require.NoError(t, coordinator.SetPersistence(statePath))
	h.SetUpdateCoordinator(coordinator)
	e := echo.New()
	e.GET("/settings/updates", h.UpdateSettings)
	e.POST("/settings/updates", h.UpdateSettings)
	request := func(method, body, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/settings/updates?project_id="+project.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	rec := request(http.MethodGet, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "App updates")
	require.Contains(t, rec.Body.String(), "Check for updates")
	require.Contains(t, rec.Body.String(), `class="toggle toggle-sm"`)
	require.NotContains(t, rec.Body.String(), "Unsaved changes")
	require.NotContains(t, rec.Body.String(), "Enabled by default")
	require.NotContains(t, rec.Body.String(), "Updates already in progress")
	rec = request(http.MethodPost, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Update settings saved")
	require.False(t, coordinator.Snapshot().AutomaticUpdates)
	require.Equal(t, http.StatusBadRequest, request(http.MethodPost, "automatic_updates=invalid", "").Code)
	require.Equal(t, http.StatusForbidden, request(http.MethodPost, "automatic_updates=true", "https://other.example").Code)
	require.False(t, coordinator.Snapshot().AutomaticUpdates)
	require.Equal(t, http.StatusOK, request(http.MethodPost, "automatic_updates=true", "").Code)
	require.True(t, coordinator.Snapshot().AutomaticUpdates)

	// An unwritable state destination must preserve the stored preference while
	// rendering the attempted toggle selection with an error toast and no success.
	require.NoError(t, os.Remove(statePath))
	require.NoError(t, os.Mkdir(statePath, 0700))
	rec = request(http.MethodPost, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, coordinator.Snapshot().AutomaticUpdates)
	require.Contains(t, rec.Body.String(), "data-update-settings-error")
	require.Contains(t, rec.Body.String(), "Please try again.")
	require.Contains(t, rec.Body.String(), "window.showToast")
	require.NotContains(t, rec.Body.String(), "Update settings saved.")
	require.NotContains(t, rec.Body.String(), " checked")
	require.NoError(t, os.Remove(statePath))
	rec = request(http.MethodPost, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.False(t, coordinator.Snapshot().AutomaticUpdates)
	require.Contains(t, rec.Body.String(), "Update settings saved.")
	require.NotContains(t, rec.Body.String(), "<span hidden data-update-settings-error")
}

func TestUpdateSettingsCheck(t *testing.T) {
	h := NewStoreTestContext(t).handler
	var calls atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			_, _ = w.Write([]byte(`{"schema_version":1,"update_available":true,"latest_version":"9.9.9"}`))
			return
		}
		_, _ = w.Write([]byte(`{"schema_version":1,"update_available":false}`))
	}))
	defer service.Close()
	client := update.NewClient(update.ClientConfig{ServiceURL: service.URL, Channel: "stable", StatePath: filepath.Join(t.TempDir(), "state.json")})
	coordinator := update.NewCoordinator(client, update.CurrentBuild{Distribution: "binary"}, "stable", nil, nil, false, "", nil)
	h.SetUpdateCoordinator(coordinator)
	e := echo.New()
	e.POST("/settings/updates", h.UpdateSettings)
	check := func(origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/settings/updates", strings.NewReader("action=check"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, http.StatusForbidden, check("https://other.example").Code)
	require.Zero(t, calls.Load())
	rec := check("")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "up to date")
	require.NotContains(t, rec.Body.String(), "automatic_updates")
	require.True(t, coordinator.Snapshot().AutomaticUpdates)
	require.NoError(t, coordinator.SetAutomaticUpdates(false))
	require.Contains(t, check("").Body.String(), "Could not check for updates")
	require.Contains(t, check("").Body.String(), "up to date")
	require.False(t, coordinator.Snapshot().AutomaticUpdates)
	require.EqualValues(t, 3, calls.Load())
}

func TestUpdateSettingsHostedReadOnly(t *testing.T) {
	h := NewStoreTestContext(t).handler
	project := createProject(t, h, "Hosted")
	current := update.CurrentBuild{Build: buildinfo.Build{Version: "1.2.1"}, Distribution: buildinfo.DistributionHosted}
	coordinator := update.NewCoordinator(nil, current, "stable", nil, nil, false, "", nil)
	coordinator.SetManagedStateProvider(func() update.ManagedUpdateState {
		return update.ManagedUpdateState{Active: true, State: update.StateSucceeded, DesiredVersion: current.Version}
	})
	h.SetUpdateCoordinator(coordinator)
	e := echo.New()
	e.GET("/settings/updates", h.UpdateSettings)
	e.POST("/settings/updates", h.UpdateSettings)
	request := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/settings/updates?project_id="+project.ID, strings.NewReader(body))
		req.Header.Set("HX-Request", "true")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	rec := request(http.MethodGet, "")
	require.Equal(t, http.StatusOK, rec.Code)
	page := rec.Body.String()
	require.Contains(t, page, "Version 1.2.1")
	require.Contains(t, page, "Your host manages updates automatically.")
	require.NotContains(t, page, "Check for updates")
	require.NotContains(t, page, "automatic_updates")
	require.NotContains(t, page, "Save changes")
	require.NotContains(t, page, "is available")
	require.Equal(t, http.StatusForbidden, request(http.MethodPost, "action=check").Code)
	require.Equal(t, http.StatusForbidden, request(http.MethodPost, "automatic_updates=false").Code)
	require.True(t, coordinator.Snapshot().AutomaticUpdates)
}
