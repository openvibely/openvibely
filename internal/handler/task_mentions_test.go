package handler

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/taskmention"
	"github.com/stretchr/testify/require"
)

func TestTaskMentionScopeAndDelivery(t *testing.T) {
	h, e, agents, stores := setupTestHandlerWithStores(t)
	agent := createAgent(t, agents)
	project := createProject(t, h, "Mentions")
	org := service.NewOrganizationService(stores.Organizations, "secret")
	h.SetOrganizationService(org)
	e.Pre(h.AuthMiddleware())
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(t.Context(), token, "alice", "long-password-value", "")
	require.NoError(t, err)
	setAccess := func(role string) {
		require.NoError(t, stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, member.UserID, role))
	}
	setAccess("viewer")
	person := "[alice](ov://user/" + member.UserID + ")"
	target := createTask(t, h, project.ID, "Tab expansion")
	foreign := createTask(t, h, createProject(t, h, "Separate").ID, "Private task")
	ctx := targetOwnerContext(t)
	for _, chat := range []bool{true, false} {
		name := "Running task"
		if chat {
			name = "Running chat"
		}
		task := createTask(t, h, project.ID, name, func(task *models.Task) {
			task.AgentID = &agent.ID
			task.Category = models.CategoryActive
			if chat {
				task.Category = models.CategoryChat
			}
			task.Status = models.StatusRunning
		})
		turn := createOwnerExecution(t, h, task.ID, agent.ID, func(exec *models.Execution) { exec.Status = models.ExecRunning; exec.IsFollowup = !chat })
		routes := []string{"/tasks/" + task.ID + "/thread", "/tasks/" + task.ID + "/thread/steer"}
		if chat {
			routes = []string{"/chat/send?project_id=" + project.ID, "/chat/steer?project_id=" + project.ID}
		}
		for _, route := range routes {
			form := url.Values{"expected_turn_id": {turn.ID}, "agent_id": {agent.ID}}
			for _, bad := range []string{"[alice](ov://user/deleted)", "[wrong](ov://user/" + member.UserID + ")", taskmention.Link("other", foreign.ID), taskmention.Link("hidden", task.ID+"missing"), "[bad](ov://task/../x)"} {
				form.Set("message", bad)
				rec := htmxPost(e, route, form)
				require.Equal(t, http.StatusBadRequest, rec.Code, route+rec.Body.String())
				require.NotContains(t, rec.Body.String(), foreign.Title)
			}
			form.Set("message", "Review "+person+" "+taskmention.Link("stale", target.ID))
			rec := htmxPost(e, route, form)
			require.Equal(t, http.StatusOK, rec.Code, route+rec.Body.String())
			require.Contains(t, rec.Body.String(), `data-user-mention="`+member.UserID+`">alice</span>`)
			require.Contains(t, rec.Body.String(), `data-task-mention="`+target.ID+`">Tab expansion</button>`)
			require.NotContains(t, rec.Body.String(), "stale")
		}
	}
	queued, err := h.threadInputRepo.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.NotEmpty(t, queued)
	stored := "Review " + person + " " + taskmention.Link(target.Title, target.ID)
	require.Equal(t, stored, queued[0].Content)
	history := []models.Execution{{PromptSent: stored}}
	require.Equal(t, "Review @alice [Task: Tab expansion, task_id="+target.ID+"]", historyForModel(history, taskmention.Prompt)[0].PromptSent)
	require.Equal(t, stored, history[0].PromptSent)
	setAccess("")
	endpoint := "/thread-inputs/" + queued[0].ID + "/edit"
	rec := htmxPost(e, endpoint, url.Values{"content": {"Edited " + person}})
	require.Equal(t, 400, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "@alice is no longer available in this project")
	unchanged, err := h.threadInputRepo.GetByID(ctx, queued[0].ID)
	require.NoError(t, err)
	require.Equal(t, stored, unchanged.Content)
	setAccess("viewer")
	require.Equal(t, 200, htmxPost(e, endpoint, url.Values{"content": {"Edited " + person}}).Code)
}

func TestTaskMentionReplayHistory(t *testing.T) {
	const link = "[Tab expansion](ov://task/t1)"
	history := []models.Execution{{PromptSent: "ordinary prompt", ReplayMessages: []models.ExecutionReplayMessage{
		{UserContent: "Review " + link, AssistantContent: link},
		{UserContent: "`" + link + "`"},
	}}}
	result := historyForModel(history, taskmention.Prompt)
	require.Equal(t, "Review [Task: Tab expansion, task_id=t1]", result[0].ReplayMessages[0].UserContent)
	require.Equal(t, link, result[0].ReplayMessages[0].AssistantContent)
	require.Equal(t, "`[Task: Tab expansion, task_id=t1]`", result[0].ReplayMessages[1].UserContent)
	require.Equal(t, "Review "+link, history[0].ReplayMessages[0].UserContent)
}

func TestNewTaskMention(t *testing.T) {
	h, e, agents, stores := setupTestHandlerWithStores(t)
	h.SetOrganizationService(service.NewOrganizationService(stores.Organizations, "secret"))
	e.Pre(h.AuthMiddleware())
	agent := createAgent(t, agents)
	project := createProject(t, h, "New task mentions")
	target := createTask(t, h, project.ID, "Tab expansion")
	foreign := createTask(t, h, createProject(t, h, "Other").ID, "Private")
	route := "/tasks?project_id=" + project.ID + "&from=new&thread=1"
	form := url.Values{"message": {taskmention.Link("other", foreign.ID)}, "agent_id": {agent.ID}}
	require.Equal(t, http.StatusBadRequest, htmxPost(e, route, form).Code)
	form.Set("message", "[alice](ov://user/deleted)")
	rejected := htmxPost(e, route, form)
	require.Equal(t, 400, rejected.Code, rejected.Body.String())
	require.Contains(t, rejected.Body.String(), "@alice is no longer available in this project")
	tasks, err := h.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	form.Set("message", "Review "+taskmention.Link("old", target.ID)+" ")
	rec := htmxPost(e, route, form)
	require.Equal(t, http.StatusOK, rec.Code)
	id := rec.Header().Get("X-Created-Task-ID")
	task, err := h.taskRepo.GetByIDForProject(targetOwnerContext(t), project.ID, id)
	require.NoError(t, err)
	require.Equal(t, "Review @Tab expansion", task.Title)
	require.Equal(t, "Review "+taskmention.Link(target.Title, target.ID), task.Prompt)
	execs, err := h.execRepo.ListByTask(targetOwnerContext(t), id)
	require.NoError(t, err)
	require.Len(t, execs, 1)
	require.Equal(t, task.Prompt, execs[0].PromptSent)
	require.Equal(t, "Review [Task: Tab expansion, task_id="+target.ID+"]", historyForModel(execs, taskmention.Prompt)[0].PromptSent)
}

func TestPageSideChatTaskMentions(t *testing.T) {
	env := setupPluginPages(t)
	target := createTask(t, env.h, env.projA.ID, "Tab expansion")
	foreign := createTask(t, env.h, env.projB.ID, "Other project")
	endpoint := pluginAPI(env.inA.ID, env.projA.ID, "/chat")
	form := url.Values{"message": {taskmention.Link("stale", foreign.ID)}}
	require.Equal(t, http.StatusBadRequest, htmxPost(env.e, endpoint, form).Code)
	require.Empty(t, env.starts)
	form.Set("message", taskmention.Link("stale", target.ID))
	rec := htmxPost(env.e, endpoint, form)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `data-task-mention="`+target.ID+`"`)
	require.Contains(t, rec.Body.String(), ">Tab expansion</button>")
	require.Len(t, env.starts, 1)
	want := taskmention.Link(target.Title, target.ID)
	require.Equal(t, want, env.starts[0].Message)
	require.Equal(t, http.StatusOK, htmxPost(env.e, endpoint, form).Code)
	pending, err := env.h.threadInputRepo.ListPendingForTask(targetOwnerContext(t), env.starts[0].TaskID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, want, pending[0].Content)
}

func TestTaskMentionPromptEdits(t *testing.T) {
	h, e, _, stores := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Prompt edits")
	org := service.NewOrganizationService(stores.Organizations, "secret")
	h.SetOrganizationService(org)
	e.Pre(h.AuthMiddleware())
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(t.Context(), token, "alice", "long-password-value", "")
	require.NoError(t, err)
	alice := models.WithPrincipal(t.Context(), models.Principal{UserID: member.UserID, Username: "alice"})
	person := "[alice](ov://user/" + member.UserID + ")"
	target := createTask(t, h, project.ID, "Tab expansion")
	foreign := createTask(t, h, createProject(t, h, "Other").ID, "Private task")
	for _, mode := range []string{"form", "property"} {
		t.Run(mode, func(t *testing.T) {
			task := createTask(t, h, project.ID, "Review "+mode)
			path := "/tasks/" + task.ID
			edit := func(prompt string) int {
				if mode == "property" {
					return htmxPatch(e, path+"/details/property?project_id="+project.ID, url.Values{
						"field": {"prompt"}, "value": {prompt},
					}).Code
				}
				return htmxPut(e, path+"?project_id="+project.ID, url.Values{
					"title": {task.Title}, "category": {string(task.Category)}, "priority": {"2"}, "prompt": {prompt},
				}).Code
			}
			stored := func() string {
				row, err := h.taskRepo.GetByIDForProject(targetOwnerContext(t), project.ID, task.ID)
				require.NoError(t, err)
				return row.Prompt
			}
			for _, bad := range []string{taskmention.Link("other", foreign.ID), taskmention.Link("deleted", "missing"), "[bad](ov://task/../x)"} {
				require.Equal(t, http.StatusBadRequest, edit(bad))
				require.Equal(t, task.Prompt, stored())
			}
			require.Equal(t, http.StatusOK, edit("Review "+taskmention.Link("stale", target.ID)))
			require.Equal(t, "Review "+taskmention.Link(target.Title, target.ID), stored())
			require.NoError(t, stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, member.UserID, "viewer"))
			require.Equal(t, http.StatusOK, edit(person+" review "+person))
			require.Equal(t, person+" review "+person, stored())
			require.Equal(t, http.StatusOK, edit("Updated "+person))
			alerts, err := stores.Alerts.ListByProject(alice, project.ID, 50)
			require.NoError(t, err)
			var mentions int
			for _, alert := range alerts {
				if alert.TaskID != nil && *alert.TaskID == task.ID && alert.Source == "task_mention" {
					mentions++
				}
			}
			require.Equal(t, 1, mentions)
			require.NoError(t, stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, project.ID, member.UserID, ""))
			require.Equal(t, http.StatusBadRequest, edit("Rejected "+person))
			require.Equal(t, "Updated "+person, stored())
		})
	}
}

func TestTaskMentionPromptCreation(t *testing.T) {
	for _, tc := range []struct{ name, query, category string }{
		{"schedule", "&from=schedule", "scheduled"},
		{"describe page", "&from=new", "active"},
		{"direct", "", "backlog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e, agents := setupTestHandler(t)
			createAgent(t, agents)
			project := createProject(t, h, "Task creation")
			foreign := createTask(t, h, createProject(t, h, "Other").ID, "Private")
			route := "/tasks?project_id=" + project.ID + tc.query
			form := url.Values{"title": {"Review"}, "category": {tc.category}, "priority": {"2"}}
			if tc.category == "scheduled" {
				form.Set("run_at", "2035-01-02T09:30")
				form.Set("repeat_type", "daily")
				form.Set("repeat_interval", "1")
			}
			for _, bad := range []string{taskmention.Link("other", foreign.ID), taskmention.Link("missing", "missing"), "[bad](ov://task/../x)"} {
				form.Set("prompt", bad)
				require.Equal(t, http.StatusBadRequest, htmxPost(e, route, form).Code)
			}
			tasks, err := h.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
			require.NoError(t, err)
			require.Empty(t, tasks)

			target := createTask(t, h, project.ID, "Tab expansion")
			form.Set("prompt", "Review "+taskmention.Link("stale", target.ID))
			rec := htmxPost(e, route, form)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			tasks, err = h.taskRepo.ListByProject(targetOwnerContext(t), project.ID, tc.category)
			require.NoError(t, err)
			var saved string
			for _, task := range tasks {
				if task.Title == "Review" {
					saved = task.Prompt
				}
			}
			require.Equal(t, "Review "+taskmention.Link(target.Title, target.ID), saved)
		})
	}
}
