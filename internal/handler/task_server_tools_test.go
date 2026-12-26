package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestTaskToolsCreateOnSelectedServer(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	localProject := createProject(t, h, "Local copy")
	remoteProject := createProject(t, owner, "Remote copy")
	setRepoURL(t, h, localProject.ID, "https://github.com/acme/tool-destination.git")
	setRepoURL(t, owner, remoteProject.ID, "https://github.com/acme/tool-destination.git")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	remoteModel := createAgent(t, owner.llmConfigRepo)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.Eventually(t, func() bool { return len(h.taskServerChoices(ctx, localProject.ID)) == 2 }, 5*time.Second, 20*time.Millisecond)
	handlers := h.chatActionHandlers(streamingResponseParams{ProjectID: localProject.ID}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	result, err := handlers["list_task_servers"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Contains(t, result, sid)
	require.Contains(t, result, `"server_id":"local"`)
	require.Contains(t, result, remoteid.ID(sid, remoteModel.ID))
	prompt := "Keep this reference literally: " + remoteid.ID(sid, "quoted-task")
	input, _ := json.Marshal(map[string]any{"server_id": sid, "title": "Remote created via tool", "prompt": prompt, "category": "backlog", "agent_id": remoteid.ID(sid, remoteModel.ID)})
	result, err = handlers["create_task"](ctx, input)
	require.NoError(t, err, result)
	ids := extractTaskIDsFromOutput(result)
	require.Len(t, ids, 1)
	require.Equal(t, sid, func() string { s, _ := remoteid.ServerOf(ids[0]); return s }())
	task, err := owner.taskRepo.GetByID(ctx, remoteid.Strip(sid, ids[0]))
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, remoteProject.ID, task.ProjectID)
	require.Equal(t, prompt, task.Prompt)
	require.NotNil(t, task.AgentID)
	require.Equal(t, remoteModel.ID, *task.AgentID)
	absent, err := h.taskRepo.GetByID(ctx, remoteid.Strip(sid, ids[0]))
	require.NoError(t, err)
	require.Nil(t, absent)

	// Explicit Local and omission retain ordinary local creation.
	for _, server := range []string{"local", ""} {
		input, _ = json.Marshal(map[string]any{"server_id": server, "title": "Local task " + server, "prompt": "local work", "category": "backlog"})
		result, err = handlers["create_task"](ctx, input)
		require.NoError(t, err, result)
		ids = extractTaskIDsFromOutput(result)
		require.Len(t, ids, 1)
		task, err = h.taskRepo.GetByID(ctx, ids[0])
		require.NoError(t, err)
		require.Equal(t, localProject.ID, task.ProjectID)
	}
	input, _ = json.Marshal(map[string]any{"server_id": "unknown", "title": "Must fail", "prompt": "work", "category": "backlog"})
	_, err = handlers["create_task"](ctx, input)
	require.ErrorContains(t, err, "unavailable")
	input, _ = json.Marshal(map[string]any{"server_id": sid, "title": "Remote swarm", "prompt": "parallel work", "category": "backlog", "agent_id": remoteid.ID(sid, remoteModel.ID)})
	result, err = handlers["create_swarm_task"](ctx, input)
	require.NoError(t, err, result)
	ids = extractTaskIDsFromOutput(result)
	require.NotEmpty(t, ids)
	parent, err := owner.taskRepo.GetByID(ctx, remoteid.Strip(sid, ids[0]))
	require.NoError(t, err)
	require.NotNil(t, parent)
	require.Equal(t, remoteProject.ID, parent.ProjectID)
	require.Equal(t, remoteModel.ID, *parent.AgentID)
	h.remoteHub().Shutdown()
	input, _ = json.Marshal(map[string]any{"server_id": sid, "title": "Offline task", "prompt": "work", "category": "backlog"})
	_, err = handlers["create_task"](ctx, input)
	require.Error(t, err)
}

func TestTaskServerModelIDsPreserveText(t *testing.T) {
	sid := "0123456789abcdef"
	id := remoteid.ID(sid, "model")
	input, _ := json.Marshal(map[string]any{"prompt": id, "agent_id": id, "chain": map[string]any{"child_agent_id": id, "child_prompt_prefix": id}})
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(input, &fields))
	require.NoError(t, normalizeTaskServerModelIDs(fields, sid))
	require.JSONEq(t, `"model"`, string(fields["agent_id"]))
	want, _ := json.Marshal(id)
	require.JSONEq(t, string(want), string(fields["prompt"]))
	var chain map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fields["chain"], &chain))
	require.JSONEq(t, `"model"`, string(chain["child_agent_id"]))
	require.JSONEq(t, string(want), string(chain["child_prompt_prefix"]))
	require.Error(t, normalizeTaskServerModelIDs(map[string]json.RawMessage{"agent_id": want}, "different-server"))
}

func TestTaskToolsUngroupedRemoteProject(t *testing.T) {
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "No repository")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	projectID := remoteid.ID(sid, project.ID)
	require.Eventually(t, func() bool {
		for _, server := range h.remoteServerGroups(ctx) {
			for _, candidate := range server.Projects {
				if candidate.ID == projectID {
					return true
				}
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	require.Empty(t, h.repoGroups(ctx, h.remoteServerGroups(ctx)))
	handlers := h.chatActionHandlers(streamingResponseParams{ProjectID: projectID}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	result, err := handlers["list_task_servers"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	var choices []taskServerChoice
	require.NoError(t, json.Unmarshal([]byte(result), &choices))
	require.Len(t, choices, 1)
	require.Equal(t, sid, choices[0].ServerID)
	require.Equal(t, "Oldmac", choices[0].Name)
	require.Equal(t, projectID, choices[0].ProjectID)
	input, _ := json.Marshal(map[string]any{"server_id": sid, "title": "Ungrouped remote task", "prompt": "work", "category": "backlog"})
	result, err = handlers["create_task"](ctx, input)
	require.NoError(t, err)
	ids := extractTaskIDsFromOutput(result)
	require.Len(t, ids, 1)
	task, err := owner.taskRepo.GetByID(ctx, remoteid.Strip(sid, ids[0]))
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, project.ID, task.ProjectID)
	require.Empty(t, h.taskServerChoices(ctx, remoteid.ID(sid, "missing-project")))
	h.remoteHub().Shutdown()
	require.Empty(t, h.taskServerChoices(ctx, projectID))
	_, err = handlers["create_task"](ctx, input)
	require.ErrorContains(t, err, "unavailable")
}
