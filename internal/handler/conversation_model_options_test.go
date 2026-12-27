package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestConversationModelOptionsServerAndProjectDefaults(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	global := createAgent(t, repo, func(a *models.LLMConfig) { a.Name = "Server default"; a.IsDefault = true })
	projectModel := createAgent(t, repo, func(a *models.LLMConfig) { a.Name = "Project default"; a.IsDefault = false })
	project := createProject(t, h, "Model defaults")
	project.DefaultAgentConfigID = &projectModel.ID
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), project))
	// A tab's remembered project must not affect a server-only catalog request.
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, project.ID))
	for _, tc := range []struct{ query, defaultID string }{
		{"server_id=local", global.ID},
		{"server_id=local&project_id=" + models.AllProjectsID, global.ID},
		{"server_id=local&project_id=" + project.ID, projectModel.ID},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/conversation/model-options?"+tc.query, nil))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), global.Name)
			require.Contains(t, rec.Body.String(), projectModel.Name)
			require.Contains(t, rec.Body.String(), `data-picker-effective-id="`+tc.defaultID+`"`)
			require.NotContains(t, rec.Body.String(), "<html")
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		})
	}
	for _, query := range []string{"", "server_id=invalid", "server_id=local&project_id=r-0123456789abcdef-project"} {
		rec := httptest.NewRecorder()
		// Call the handler directly so mismatch validation is independent of remote middleware.
		ctx := e.NewContext(httptest.NewRequest(http.MethodGet, "/conversation/model-options?"+query, nil), rec)
		err := h.ConversationModelOptions(ctx)
		require.Error(t, err)
	}
}
