package handler

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestChatProjectSelection(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	first := createProject(t, h, "First project")
	second := createProject(t, h, "Second project")
	for _, p := range []*models.Project{first, second} {
		require.NoError(t, h.taskRepo.Create(ctx, &models.Task{ProjectID: p.ID, Title: p.Name + " task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "Implement it"}))
	}
	for _, surface := range []chatcontrol.Surface{chatcontrol.SurfaceWeb, chatcontrol.SurfaceAPI} {
		t.Run(string(surface), func(t *testing.T) {
			executor := h.chatActionExecutor(streamingResponseParams{ProjectID: first.ID}, nil, models.ChatModeOrchestrate, surface)
			input, _ := json.Marshal(map[string]string{"project_id": second.ID})
			_, _, failed, err := executor(ctx, "list_tasks", input)
			require.ErrorContains(t, err, "restricted to its current project")
			require.True(t, failed)
			for _, id := range []string{"", first.ID} {
				same, _ := json.Marshal(map[string]string{"project_id": id})
				out, _, failed, err := executor(ctx, "list_tasks", same)
				require.NoError(t, err)
				require.False(t, failed, out)
				require.Contains(t, out, first.Name+" task")
				require.NotContains(t, out, second.Name+" task")
			}
			all := h.chatActionExecutor(streamingResponseParams{ProjectID: models.AllProjectsID}, nil, models.ChatModeOrchestrate, surface)
			out, _, failed, err := all(ctx, "list_tasks", input)
			require.NoError(t, err)
			require.False(t, failed, out)
			require.Contains(t, out, second.Name+" task")
			require.NotContains(t, out, first.Name+" task")
			_, _, failed, err = all(ctx, "list_tasks", json.RawMessage(`{"project_id":"missing"}`))
			require.ErrorContains(t, err, "unknown project_id")
			require.True(t, failed)
		})
	}
}

func TestAllProjectsEmptyTaskSearchDoesNotHideOtherProjects(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	empty := createProject(t, h, "Empty")
	populated := createProject(t, h, "Populated")
	require.NoError(t, h.taskRepo.Create(targetOwnerContext(t), &models.Task{ProjectID: populated.ID, Title: "Visible task", Category: models.CategoryBacklog, Status: models.StatusPending}))
	executor := h.chatActionExecutor(streamingResponseParams{ProjectID: models.AllProjectsID}, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	for _, p := range []*models.Project{empty, populated} {
		input, _ := json.Marshal(map[string]string{"project_id": p.ID})
		out, _, failed, err := executor(targetOwnerContext(t), "list_tasks", input)
		require.NoError(t, err)
		require.False(t, failed, out)
		if p == populated {
			require.Contains(t, out, "Visible task")
		} else {
			require.Contains(t, out, `"total":0`)
		}
	}
}

func TestChatProjectSelectionCannotEscapePersistedScope(t *testing.T) {
	for _, test := range []struct {
		name    string
		params  streamingResponseParams
		surface chatcontrol.Surface
	}{
		{"project chat", streamingResponseParams{ProjectID: "owner"}, chatcontrol.SurfaceWeb},
		{"api project chat", streamingResponseParams{ProjectID: "owner"}, chatcontrol.SurfaceAPI},
		{"task", streamingResponseParams{ProjectID: "owner", IsTaskFollowup: true}, chatcontrol.SurfaceWeb},
		{"api task", streamingResponseParams{ProjectID: "owner", IsTaskFollowup: true}, chatcontrol.SurfaceAPI},
		{"automation", streamingResponseParams{ProjectID: "owner", AutomationContext: &models.AutomationContext{ProjectID: "owner"}}, chatcontrol.SurfaceWeb},
		{"api automation", streamingResponseParams{ProjectID: "owner", AutomationContext: &models.AutomationContext{ProjectID: "owner"}}, chatcontrol.SurfaceAPI},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := &Handler{}
			handlers := h.projectSelectedChatHandlers(test.params, nil, models.ChatModeOrchestrate, test.surface)
			for _, name := range []string{"create_task", "create_swarm_task", "list_tasks", "execute_tasks", "send_message"} {
				_, err := handlers[name](context.Background(), json.RawMessage(`{"project_id":"other"}`))
				require.ErrorContains(t, err, "restricted to its current project", name)
			}
		})
	}
}

func TestDecodeChatProjectSelection(t *testing.T) {
	for _, input := range []string{`{"project_id":null}`, `{"project_id":1}`, `{"project_id":{}}`} {
		_, _, err := decodeChatProjectSelection("list_tasks", json.RawMessage(input))
		require.Error(t, err)
	}
	id, payload, err := decodeChatProjectSelection("list_tasks", json.RawMessage(`{"project_id":" p ","query":"a","unexpected":true}`))
	require.NoError(t, err)
	require.Equal(t, "p", id)
	require.JSONEq(t, `{"query":"a","unexpected":true}`, string(payload), "unknown fields must survive for the handler's strict validation")
	id, payload, err = decodeChatProjectSelection("create_swarm_task", json.RawMessage(`{"project_id":" p ","title":"a"}`))
	require.NoError(t, err)
	require.Equal(t, "p", id)
	require.JSONEq(t, `{"project_id":"p","title":"a"}`, string(payload))
}

func TestChatProjectToolDefinitions(t *testing.T) {
	for _, surface := range []chatcontrol.Surface{chatcontrol.SurfaceWeb, chatcontrol.SurfaceAPI} {
		for _, tc := range []struct {
			name    string
			params  streamingResponseParams
			routing bool
		}{
			{name: "ordinary", params: streamingResponseParams{ProjectID: "default"}},
			{name: "all", params: streamingResponseParams{ProjectID: models.AllProjectsID}, routing: true},
			{name: "followup", params: streamingResponseParams{ProjectID: models.AllProjectsID, IsTaskFollowup: true}},
		} {
			t.Run(string(surface)+"/"+tc.name, func(t *testing.T) {
				defs := chatToolDefsForProject(tc.params, models.ChatModeOrchestrate, surface, true)
				for _, def := range defs {
					require.NotEqual(t, "switch_project", def.Name)
					if def.Name == "create_task" || def.Name == "list_tasks" {
						require.Equal(t, tc.routing, def.Schema.Properties["project_id"] != nil)
					}
					if !tc.routing {
						require.Equal(t, chatcontrol.Get(def.Name).Schema, def.Schema)
					}
				}
			})
		}
	}
}

func TestChatProjectSelectionRechecksSelectedProjectBeforeCache(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	invite, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := org.Accept(t.Context(), invite, "selector", "long-test-password", "")
	require.NoError(t, err)
	ctx := models.WithPrincipal(t.Context(), bob.Principal)
	project := createProject(t, h, "Selected private project")
	policy, err := tc.stores.ProjectAccess.Get(targetOwnerContext(t), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(targetOwnerContext(t), models.BootstrapUserID, *policy))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, bob.UserID, "viewer"))
	input, err := json.Marshal(map[string]string{"project_id": project.ID})
	require.NoError(t, err)
	for _, surface := range []chatcontrol.Surface{chatcontrol.SurfaceWeb, chatcontrol.SurfaceAPI} {
		executor := h.chatActionExecutor(streamingResponseParams{ProjectID: models.AllProjectsID}, nil, models.ChatModeOrchestrate, surface)
		_, handled, failed, err := executor(ctx, "list_tasks", input)
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, failed)
		require.NoError(t, tc.stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, bob.UserID, ""))
		_, _, failed, err = executor(ctx, "list_tasks", input)
		require.ErrorIs(t, err, authz.ErrDenied)
		require.True(t, failed)
		require.NoError(t, tc.stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, bob.UserID, "viewer"))
	}
	frame := liveFrame{Data: events.TaskEvent{ProjectID: project.ID, TaskName: "private event"}}
	visible := liveProjectVisibility{}
	require.NoError(t, h.refreshLiveVisibility(ctx, visible))
	require.True(t, h.liveEventVisible(ctx, visible, frame))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, bob.UserID, ""))
	require.True(t, h.liveEventVisible(ctx, visible, frame), "per-frame delivery uses the cached decision")
	require.NoError(t, h.refreshLiveVisibility(ctx, visible))
	require.False(t, h.liveEventVisible(ctx, visible, frame), "an access change clears the cached decision")
	require.False(t, h.liveEventVisible(ctx, visible, liveFrame{Data: events.TaskEvent{TaskName: "no project"}}))
	require.True(t, h.liveEventVisible(ctx, visible, liveFrame{Event: "ready"}))

	alice := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	private := liveFrame{Data: events.ChatEvent{ProjectID: models.AllProjectsID, AudienceUserID: models.BootstrapUserID, AudienceOrgID: "second"}}
	require.False(t, h.liveEventVisible(alice, visible, private))
	require.True(t, h.liveEventVisible(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"}), visible, private))
	remoteProject := remoteid.ID("0123456789abcdef", "p1")
	for _, data := range []any{
		events.TaskEvent{ProjectID: remoteProject, TaskName: "remote", RemoteUserID: models.BootstrapUserID},
		events.ChatEvent{ProjectID: remoteProject, RemoteUserID: models.BootstrapUserID},
	} {
		frame := liveFrame{Data: data}
		require.True(t, h.liveEventVisible(alice, visible, frame), "the socket owner sees remote events")
		require.False(t, h.liveEventVisible(ctx, visible, frame), "other local users never see another user's remote events")
	}
	require.False(t, h.liveEventVisible(alice, visible, liveFrame{Data: events.TaskEvent{ProjectID: remoteProject}}), "remote events without an owner are dropped")
}
