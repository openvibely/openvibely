package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service/authz"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestPromptNavigationReader(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Prompt history")
	for _, category := range []models.TaskCategory{models.CategoryChat, models.CategoryCompleted} {
		t.Run(string(category), func(t *testing.T) {
			task := &models.Task{ProjectID: project.ID, Title: "Prompts " + string(category), Prompt: "Original", Category: category, Status: models.StatusCompleted}
			require.NoError(t, h.taskRepo.Create(ctx, task))
			ids := []string{}
			for i := 0; i < 12; i++ {
				ex := &models.Execution{TaskID: task.ID, AuthorUserID: models.BootstrapUserID, AuthorName: "stored@example.com", PromptSent: fmt.Sprintf("Prompt %d", i), IsFollowup: i > 0, Status: models.ExecCompleted}
				require.NoError(t, h.execRepo.Create(ctx, ex))
				ids = append(ids, ex.ID)
			}
			require.NoError(t, h.execRepo.Complete(ctx, ids[4], models.ExecCompleted, "[Thinking]private[/Thinking]\n[Tool shell done]\nsecret\n[/Tool]\nPublic response", "", 0, 0))
			get := func(query string) *httptest.ResponseRecorder {
				values, err := url.ParseQuery(query)
				require.NoError(t, err)
				cmd := liveCommand{ProjectID: project.ID, Mode: values.Get("mode"), Anchor: values.Get("anchor")}
				if category != models.CategoryChat {
					cmd.TaskID = task.ID
				}
				return promptNavigationResponse(t, h, ctx, cmd)
			}
			index := get("mode=index")
			require.Equal(t, 200, index.Code, index.Body.String())
			var page models.PromptNavigationPage
			require.NoError(t, json.Unmarshal(index.Body.Bytes(), &page))
			require.Len(t, page.Items, 12)
			require.Empty(t, page.Executions)
			require.NotContains(t, index.Body.String(), "Public response")
			require.NotContains(t, index.Body.String(), "Prompt 4")
			require.NotContains(t, index.Body.String(), `"label"`)
			reference := get("mode=reference&anchor=" + ids[4])
			require.Equal(t, 200, reference.Code)
			require.NotContains(t, reference.Body.String(), "Prompt 4")
			preview := get("mode=preview&anchor=" + ids[4])
			require.Equal(t, 200, preview.Code, preview.Body.String())
			require.Contains(t, preview.Body.String(), "Public response")
			require.Contains(t, preview.Body.String(), `"prompt":"Prompt 4"`)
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
			require.NotContains(t, body.HTML, "stored@example.com")
			require.NotContains(t, body.HTML, ">User</div>")
			mode := h.authMode
			h.authMode = auth.AuthModeLocal
			signedIn := get("mode=window&anchor=" + ids[4])
			h.authMode = mode
			require.Contains(t, signedIn.Body.String(), "stored@example.com")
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
	ctx := targetOwnerContext(t)
	project := createProject(t, owner, "Prompt owner")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	serverID := savedServerID(t, h)
	caller := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	localServer := httptest.NewServer(e)
	defer localServer.Close()
	client := dialLive(t, localServer.URL)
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
		for _, mode := range []string{"index", "reference", "preview", "window"} {
			cmd := liveCommand{Op: "prompt_navigation", ID: string(category) + mode, ProjectID: remoteid.ID(serverID, project.ID), TaskID: taskID, Mode: mode}
			if mode != "index" {
				cmd.Anchor = remoteid.ID(serverID, ex.ID)
			}
			client.send(t, cmd)
			client.next(t, cmd.ID, "done")
		}
	}
}

func TestPromptNavigationKeepsThreadProjectScope(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	project := createProject(t, h, "Prompt owner")
	task := &models.Task{ProjectID: project.ID, Title: "Prompt scope", Prompt: "Original", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, h.taskRepo.Create(ctx, task))
	for i := 0; i < 12; i++ {
		require.NoError(t, h.execRepo.Create(ctx, &models.Execution{TaskID: task.ID, PromptSent: fmt.Sprintf("Prompt %d", i), IsFollowup: i > 0, Status: models.ExecCompleted}))
	}
	require.NoError(t, h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, "default"))
	// An open thread retains its project even if another tab changes the selection.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/thread?project_id="+url.QueryEscape(project.ID), nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `data-prompt-project-id="`+project.ID+`"`)
	get := func(mode, anchor string) *httptest.ResponseRecorder {
		response := promptNavigationResponse(t, h, ctx, liveCommand{ProjectID: project.ID, TaskID: task.ID, Mode: mode, Anchor: anchor})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		return response
	}
	var page models.PromptNavigationPage
	require.NoError(t, json.Unmarshal(get("index", "").Body.Bytes(), &page))
	require.Len(t, page.Items, 12)
	for _, mode := range []string{"preview", "window", "older", "newer"} {
		get(mode, page.Items[5].ID)
	}
	response := promptNavigationResponse(t, h, ctx, liveCommand{ProjectID: "default", TaskID: task.ID, Mode: "index"})
	require.Equal(t, http.StatusNotFound, response.Code)
}

// Exercise the shared authorized reader directly; socket framing is covered below.
func promptNavigationResponse(t *testing.T, h *Handler, ctx context.Context, cmd liveCommand) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	value, err := h.readPromptNavigation(ctx, cmd)
	if err != nil {
		code := http.StatusInternalServerError
		var httpError *echo.HTTPError
		if errors.As(err, &httpError) {
			code = httpError.Code
		}
		if errors.Is(err, authz.ErrDenied) {
			code = http.StatusNotFound
		}
		response.WriteHeader(code)
		response.WriteString(err.Error())
	} else {
		response.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(response).Encode(value))
	}
	return response
}

func TestPromptNavigationWebSocket(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Socket prompts")
	task := &models.Task{ProjectID: project.ID, Title: "Socket", Prompt: "First", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, h.taskRepo.Create(targetOwnerContext(t), task))
	execution := &models.Execution{TaskID: task.ID, PromptSent: "First", Status: models.ExecCompleted}
	require.NoError(t, h.execRepo.Create(targetOwnerContext(t), execution))
	server := httptest.NewServer(e)
	defer server.Close()
	client := dialLive(t, server.URL)
	for _, mode := range []string{"index", "preview", "window", "older", "newer"} {
		cmd := liveCommand{Op: "prompt_navigation", ID: mode, ProjectID: project.ID, TaskID: task.ID, Mode: mode}
		if mode != "index" {
			cmd.Anchor = execution.ID
		}
		client.send(t, cmd)
		result := client.next(t, mode, "done")
		require.NotNil(t, result.Data)
	}
	client.send(t, liveCommand{Op: "prompt_navigation", ID: "foreign", ProjectID: "default", TaskID: task.ID})
	client.next(t, "foreign", "error")
	client.send(t, liveCommand{Op: "prompt_navigation", ID: "missing", ProjectID: project.ID, TaskID: task.ID, Mode: "window", Anchor: "missing"})
	client.next(t, "missing", "error")
	// A failed prompt request does not close the shared connection.
	client.send(t, liveCommand{Op: "prompt_navigation", ID: "again", ProjectID: project.ID, TaskID: task.ID})
	client.next(t, "again", "done")
	for _, path := range []string{"/tasks/" + task.ID + "/thread/prompts", "/chat/prompts?project_id=" + project.ID} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.NotEqual(t, http.StatusOK, rec.Code, "removed HTTP reader: %s", path)
	}
}

type cancellablePromptStore struct {
	persistence.ExecutionStore
	reader    promptNavigationStore
	started   chan struct{}
	cancelled chan struct{}
}

func (s *cancellablePromptStore) ReadPromptNavigation(ctx context.Context, project, task, anchor, mode string) (models.PromptNavigationPage, error) {
	if mode == "index" {
		close(s.started)
		<-ctx.Done()
		close(s.cancelled)
		return models.PromptNavigationPage{}, ctx.Err()
	}
	return s.reader.ReadPromptNavigation(ctx, project, task, anchor, mode)
}
func TestPromptNavigationWebSocketCancellation(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Cancelled prompts")
	task := &models.Task{ProjectID: project.ID, Title: "Cancel", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, h.taskRepo.Create(targetOwnerContext(t), task))
	execution := &models.Execution{TaskID: task.ID, PromptSent: "Prompt", Status: models.ExecCompleted}
	require.NoError(t, h.execRepo.Create(targetOwnerContext(t), execution))
	store := &cancellablePromptStore{ExecutionStore: h.execRepo, reader: h.execRepo.(promptNavigationStore), started: make(chan struct{}), cancelled: make(chan struct{})}
	h.execRepo = store
	server := httptest.NewServer(e)
	defer server.Close()
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "prompt_navigation", ID: "old", ProjectID: project.ID, TaskID: task.ID, Mode: "index"})
	select {
	case <-store.started:
	case <-time.After(5 * time.Second):
		t.Fatal("read did not start")
	}
	client.send(t, liveCommand{Op: "unsubscribe", ID: "old"})
	select {
	case <-store.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("read not cancelled")
	}
	client.send(t, liveCommand{Op: "prompt_navigation", ID: "new", ProjectID: project.ID, TaskID: task.ID, Mode: "preview", Anchor: execution.ID})
	client.next(t, "new", "done")
}
