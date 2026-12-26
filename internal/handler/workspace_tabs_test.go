package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
)

func preferenceOwnerContext(t *testing.T) context.Context {
	return models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
}

func TestWorkspaceTabPreferencesRoundTrip(t *testing.T) {
	h, _ := setupProjectTestHandler(t)
	state := models.WorkspaceTabs{Version: 1, Selected: "pair", Tabs: []models.WorkspaceTab{
		{ID: "project:p", Kind: "project", ProjectID: "p"},
		{ID: "pair", Kind: "split", FocusedTaskID: "b", Tasks: []models.WorkspaceTaskRef{{TaskID: "a", ProjectID: "p"}, {TaskID: "b", ProjectID: "other", Title: "Renamed <review>"}}},
	}}
	for i := 0; i < 65; i++ {
		id := fmt.Sprintf("project-%d", i)
		state.Tabs = append(state.Tabs, models.WorkspaceTab{ID: "project:" + id, Kind: "project", ProjectID: id})
	}
	save := func(value any) int {
		body, _ := json.Marshal(value)
		e := echo.New()
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequestWithContext(preferenceOwnerContext(t), "POST", "/ui/preferences", strings.NewReader(string(body))), rec)
		if err := h.SaveUIPreferences(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		return rec.Code
	}
	if status := save(map[string]any{"workspace_tabs": state}); status != 204 {
		t.Fatalf("save status %d", status)
	}
	raw, _ := json.Marshal(state)
	if got := h.uiPreferences(preferenceOwnerContext(t)).WorkspaceTabs; got != string(raw) {
		t.Fatalf("restored %s", got)
	}
	state.Tabs[1].Tasks[1] = state.Tabs[1].Tasks[0]
	if status := save(map[string]any{"workspace_tabs": state, "project_locations": map[string]string{"p": "/tasks?project_id=p"}}); status != 400 {
		t.Fatalf("invalid state status %d", status)
	}
	if got := h.uiPreferences(preferenceOwnerContext(t)).WorkspaceTabs; got != string(raw) {
		t.Fatal("invalid write replaced saved state")
	}
	if got, _ := h.settingsRepo.Get(preferenceOwnerContext(t), "ui.project_locations"); got != "" {
		t.Fatal("invalid state partially changed navigation preferences")
	}
}

func TestWorkspaceTabPreferencesRejectAccountMismatch(t *testing.T) {
	h, _ := setupProjectTestHandler(t)
	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(preferenceOwnerContext(t), "POST", "/ui/preferences", strings.NewReader(`{"workspace_tabs":{"version":1,"selected":"p","tabs":[{"id":"p","kind":"project","project_id":"p"}]}}`))
	req.Header.Set("X-Preference-User-ID", "a-different-user")
	c := e.NewContext(req, rec)
	if err := h.SaveUIPreferences(c); err != nil {
		e.HTTPErrorHandler(err, c)
	}
	if rec.Code != 409 {
		t.Fatalf("status %d", rec.Code)
	}
	if got, _ := h.settingsRepo.Get(preferenceOwnerContext(t), uiPreferenceWorkspaceTabsKey); got != "" {
		t.Fatal("stored another account's tabs")
	}
}
