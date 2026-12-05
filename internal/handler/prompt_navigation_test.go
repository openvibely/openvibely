package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestPromptNavigationEndpoints(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := t.Context()
	project := createProject(t, h, "Prompt history")
	for _, category := range []models.TaskCategory{models.CategoryChat, models.CategoryCompleted} {
		t.Run(string(category), func(t *testing.T) {
			task := &models.Task{ProjectID: project.ID, Title: "Prompts " + string(category), Prompt: "Original", Category: category, Status: models.StatusCompleted}
			require.NoError(t, h.taskRepo.Create(ctx, task))
			ids := []string{}
			for i := 0; i < 12; i++ {
				ex := &models.Execution{TaskID: task.ID, PromptSent: fmt.Sprintf("Prompt %d", i), IsFollowup: i > 0, Status: models.ExecCompleted}
				require.NoError(t, h.execRepo.Create(ctx, ex))
				ids = append(ids, ex.ID)
			}
			require.NoError(t, h.execRepo.Complete(ctx, ids[4], models.ExecCompleted, "[Thinking]private[/Thinking]\n[Tool shell done]\nsecret\n[/Tool]\nPublic response", "", 0, 0))
			endpoint := "/tasks/" + task.ID + "/thread/prompts?"
			if category == models.CategoryChat {
				endpoint = "/chat/prompts?project_id=" + project.ID + "&"
			}
			get := func(query string) *httptest.ResponseRecorder {
				r := httptest.NewRecorder()
				e.ServeHTTP(r, httptest.NewRequest(http.MethodGet, endpoint+query, nil))
				return r
			}
			index := get("mode=index")
			require.Equal(t, 200, index.Code, index.Body.String())
			var page models.PromptNavigationPage
			require.NoError(t, json.Unmarshal(index.Body.Bytes(), &page))
			require.Len(t, page.Items, 12)
			require.Empty(t, page.Executions)
			require.NotContains(t, index.Body.String(), "Public response")
			preview := get("mode=preview&anchor=" + ids[4])
			require.Equal(t, 200, preview.Code, preview.Body.String())
			require.Contains(t, preview.Body.String(), "Public response")
			require.NotContains(t, preview.Body.String(), "private")
			require.NotContains(t, preview.Body.String(), "secret")
			window := get("mode=window&anchor=" + ids[4])
			require.Equal(t, 200, window.Code, window.Body.String())
			var body struct {
				Items []models.PromptReference
				HTML  string
			}
			require.NoError(t, json.Unmarshal(window.Body.Bytes(), &body))
			require.Len(t, body.Items, 9)
			require.Contains(t, body.HTML, "data-exec-id=\""+ids[4]+"\"")
			for _, mode := range []string{"older", "newer"} {
				adjacent := get("mode=" + mode + "&anchor=" + ids[5])
				require.Equal(t, 200, adjacent.Code, adjacent.Body.String())
				require.NoError(t, json.Unmarshal(adjacent.Body.Bytes(), &body))
				require.Len(t, body.Items, 5)
				require.NotEqual(t, ids[5], body.Items[0].ID)
				require.Contains(t, adjacent.Body.String(), "has_newer")
				require.Equal(t, 404, get("mode="+mode+"&anchor=unknown").Code)
			}
			require.Equal(t, 404, get("mode=window&anchor=unknown").Code)
			require.Equal(t, 400, get("mode=invalid").Code)
			other := &models.Task{ProjectID: project.ID, Title: "Other " + string(category), Category: models.CategoryActive, Status: models.StatusCompleted}
			require.NoError(t, h.taskRepo.Create(ctx, other))
			foreign := &models.Execution{TaskID: other.ID, Status: models.ExecCompleted}
			require.NoError(t, h.execRepo.Create(ctx, foreign))
			require.Equal(t, 404, get("mode=window&anchor="+foreign.ID).Code)
		})
	}
}

func TestRemotePromptNavigation(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	ctx := t.Context()
	project := createProject(t, owner, "Prompt owner")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	serverID := savedServerID(t, h)
	caller := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	store := h.execRepo.(promptNavigationStore)
	for _, category := range []models.TaskCategory{models.CategoryChat, models.CategoryCompleted} {
		task := &models.Task{ProjectID: project.ID, Title: "Prompts " + string(category), Category: category, Status: models.StatusCompleted, Prompt: "Remote prompt"}
		require.NoError(t, owner.taskRepo.Create(ctx, task))
		ex := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Remote prompt"}
		require.NoError(t, owner.execRepo.Create(ctx, ex))
		projectID, taskID := "", remoteid.ID(serverID, task.ID)
		if category == models.CategoryChat {
			projectID, taskID = remoteid.ID(serverID, project.ID), ""
		}
		require.Eventually(t, func() bool {
			page, err := store.ReadPromptNavigation(caller, projectID, taskID, "", "index")
			return err == nil && len(page.Items) == 1 && page.Items[0].ID == remoteid.ID(serverID, ex.ID)
		}, 5*time.Second, 20*time.Millisecond)
		page, err := store.ReadPromptNavigation(caller, projectID, taskID, remoteid.ID(serverID, ex.ID), "window")
		require.NoError(t, err)
		require.Len(t, page.Executions, 1)
		require.Equal(t, remoteid.ID(serverID, ex.ID), page.Executions[0].ID)
	}
}
