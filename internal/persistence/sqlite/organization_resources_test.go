package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestOrganizationResourceIsolation(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('bob','bob'),('root','root');
 UPDATE users SET is_server_admin=1 WHERE id='root';
 INSERT INTO org_memberships VALUES('second','bob','owner'),('second','local-owner','member'),('default','root','member');
 INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second',owner_user_id='bob' WHERE project_id='p2';
 INSERT INTO project_members VALUES('p2','local-owner','editor')`)
	require.NoError(t, err)
	actor := func(user, org string) context.Context {
		return models.WithPrincipal(t.Context(), models.Principal{UserID: user, OrgID: org, Role: "owner", IsServerAdmin: true})
	}
	a, b, shared, admin := actor("local-owner", "default"), actor("bob", "second"), actor("local-owner", "second"), actor("root", "second")
	tasks := NewTaskRepo(db, nil)
	projects := NewProjectRepo(db)
	audit := NewProjectAccessRepo(db)
	require.NoError(t, audit.Record(b, "", "bob", "usage_reset.requested", "instance", "secret"))
	events, err := audit.Audit(b, "")
	require.NoError(t, err)
	require.Len(t, events, 1)
	for _, ctx := range []context.Context{a, admin, shared} {
		events, err := audit.Audit(ctx, "")
		require.NoError(t, err)
		require.Empty(t, events)
	}
	catalog := NewLLMConfigRepo(db)
	agents := NewAgentRepo(db)
	settings := NewSettingsRepo(db)
	org := NewOrganizationRepo(db)
	github := NewGitHubConnectionRepo(db)
	model := func(ctx context.Context, name string) *models.LLMConfig {
		m := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAI, Model: "gpt-5.6-luna", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: name, IsDefault: true}
		require.NoError(t, catalog.Create(ctx, m))
		return m
	}
	alerts := NewAlertRepo(db)
	monitor := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	require.ErrorIs(t, alerts.Create(monitor, &models.Alert{Title: "Usage alert", ProjectID: "p2"}), persistence.ErrProjectDenied)
	require.NoError(t, alerts.Create(monitor, &models.Alert{Title: "Usage alert", ProjectID: "default"}))
	otherAlert := &models.Alert{Title: "Second usage alert", ProjectID: "p2"}
	require.NoError(t, alerts.Create(b, otherAlert))
	_, err = alerts.GetByIDAdmin(monitor, otherAlert.ID)
	require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	_, err = alerts.GetByIDAdmin(b, otherAlert.ID)
	require.NoError(t, err)
	first, second := model(a, "primary"), model(b, "secondary")
	def, err := catalog.GetDefault(a)
	require.NoError(t, err)
	require.Equal(t, first.ID, def.ID)
	agent := &models.Agent{Name: "private", Description: "other org", Enabled: true, SelectableAsPrimary: true, Model: second.ID}
	require.NoError(t, agents.Create(b, agent))
	require.ErrorIs(t, agents.Create(a, &models.Agent{Name: "wrong", ProjectID: "p2"}), persistence.ErrProjectDenied)
	require.Error(t, agents.Create(shared, &models.Agent{Name: "member"}))
	task := &models.Task{ProjectID: "p2", Category: models.CategoryActive, Status: models.StatusPending, Title: "other", Priority: 2}
	require.NoError(t, tasks.Create(shared, task))
	require.Equal(t, &second.ID, task.AgentID)
	server := persistence.WithServerMaintenance(t.Context())
	for _, ctx := range []context.Context{t.Context(), persistence.WithMaintenanceOrg(t.Context(), "")} {
		configs, err := catalog.List(ctx)
		require.NoError(t, err)
		require.Empty(t, configs)
		defs, err := agents.List(ctx)
		require.NoError(t, err)
		require.Empty(t, defs)
		rows, err := projects.List(ctx)
		require.NoError(t, err)
		require.Empty(t, rows)
		for _, id := range []string{"default", "p2", models.AllProjectsID} {
			row, err := projects.GetByID(ctx, id)
			require.NoError(t, err)
			require.Nil(t, row)
			waiting, err := NewUpcomingRepo(db).ListWaitingActiveTasks(ctx, id)
			require.NoError(t, err)
			require.Empty(t, waiting)
		}
		_, _, err = catalog.ModelWorkerLimits(ctx, second.ID)
		require.Error(t, err)
	}
	for _, ctx := range []context.Context{t.Context(), monitor, persistence.WithServerMaintenance(monitor), persistence.WithMaintenanceOrg(server, "default"), persistence.WithServerMaintenance(a), models.WithPrincipal(server, models.Principal{UserID: "local-owner", OrgID: "default"})} {
		m, err := catalog.GetByID(ctx, second.ID)
		require.NoError(t, err)
		require.Nil(t, m)
		def, err := agents.GetByID(ctx, agent.ID)
		require.NoError(t, err)
		require.Nil(t, def)
		row, err := projects.GetByID(ctx, "p2")
		require.NoError(t, err)
		require.Nil(t, row)
	}
	for _, ctx := range []context.Context{server, persistence.WithMaintenanceOrg(t.Context(), "second")} {
		m, err := catalog.GetByID(ctx, second.ID)
		require.NoError(t, err)
		require.NotNil(t, m)
		def, err := agents.GetByID(ctx, agent.ID)
		require.NoError(t, err)
		require.NotNil(t, def)
		row, err := projects.GetByID(ctx, "p2")
		require.NoError(t, err)
		require.NotNil(t, row)
	}
	configs, err := catalog.List(server)
	require.NoError(t, err)
	var visible []string
	for _, config := range configs {
		visible = append(visible, config.ID)
	}
	require.Contains(t, visible, first.ID)
	require.Contains(t, visible, second.ID)
	executions := NewExecutionRepo(db)
	run := &models.Execution{TaskID: task.ID, AgentConfigID: second.ID, Status: models.ExecCompleted, PromptSent: "private"}
	require.NoError(t, executions.Create(shared, run))
	identities := NewRunIdentityRepo(db)
	require.NoError(t, identities.RequireGitTask(shared, task.ID, run.ID))
	require.Error(t, identities.RequireGitTask(shared, task.ID, "unrelated"))
	history, err := executions.ListByTaskChronological(shared, task.ID)
	require.NoError(t, err)
	require.Len(t, history, 1)
	refreshed, err := catalog.UpdateStandardOAuthTokensIfRevision(b, second.ID, second.OAuthConfigRevision, second.Provider, "renewed", "refresh", 123)
	require.NoError(t, err)
	require.True(t, refreshed)
	chat := &models.Task{ProjectID: models.AllProjectsID, Category: models.CategoryChat, Status: models.StatusPending, Title: "second chat", Priority: 2}
	require.NoError(t, tasks.Create(shared, chat))
	require.NoError(t, settings.Set(b, "github_auth_mode", "app"))
	require.NoError(t, org.SetPreferences(shared, "local-owner", map[string]string{"ui.workspace_tabs": "tabs", "ui.selected_project_id": "p2", "ui.theme": "dark"}))
	prefs, err := org.Preferences(a, "local-owner", []string{"ui.workspace_tabs", "ui.selected_project_id", "ui.theme"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"ui.theme": "dark"}, prefs)
	ok, err := github.SaveOwn(shared, models.GitHubConnection{PAT: "secret"}, 0)
	require.NoError(t, err)
	require.True(t, ok)
	git, err := github.GetOwn(a)
	require.NoError(t, err)
	require.Empty(t, git.PAT)
	scheduled := &models.Task{ProjectID: task.ProjectID, Title: "Scheduled", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, tasks.Create(shared, scheduled))
	schedule := &models.Schedule{TaskID: scheduled.ID, RunAt: time.Now(), Enabled: true, RepeatType: "once", RepeatInterval: 1}
	require.NoError(t, NewScheduleRepo(db).Create(shared, schedule))
	hook := &models.WebhookEndpoint{ProjectID: "p2", Name: "hook", Enabled: true, DefaultPriority: 2}
	hooks := NewWebhookRepo(db)
	require.NoError(t, hooks.Create(b, hook))
	resolved, err := hooks.GetByPathToken(server, hook.PathToken)
	require.NoError(t, err)
	require.Equal(t, hook.ID, resolved.ID)
	for _, untrusted := range []context.Context{a, admin, shared} {
		secret, err := hooks.GetByPathToken(untrusted, hook.PathToken)
		require.NoError(t, err)
		require.Nil(t, secret)
		_, err = hooks.RotateSecret(untrusted, hook.ID)
		require.Error(t, err)
	}
	storedHook, err := hooks.GetByID(b, hook.ID)
	require.NoError(t, err)
	require.Equal(t, hook.Secret, storedHook.Secret)
	deny := func(ctx context.Context) {
		t.Helper()
		require.Error(t, identities.RequireGitTask(ctx, task.ID, run.ID))
		history, err := executions.ListByTaskChronological(ctx, task.ID)
		require.NoError(t, err)
		require.Empty(t, history)
		status, err := executions.GetAPIChatStatusByID(ctx, run.ID)
		require.NoError(t, err)
		require.Nil(t, status)
		for _, id := range []string{task.ID, chat.ID} {
			row, err := tasks.GetByID(ctx, id)
			require.NoError(t, err)
			require.Nil(t, row)
		}
		row, err := projects.GetByID(ctx, "p2")
		require.NoError(t, err)
		require.Nil(t, row)
		got, err := catalog.GetByID(ctx, second.ID)
		require.NoError(t, err)
		require.Nil(t, got)
		defs, err := agents.ListChatAssignableDefinitions(ctx)
		require.NoError(t, err)
		for _, d := range defs {
			require.NotEqual(t, agent.Description, d.Description)
		}
		sched, err := NewScheduleRepo(db).GetByID(ctx, schedule.ID)
		require.NoError(t, err)
		require.Nil(t, sched)
		results, total, err := NewScheduleRepo(db).ListSchedulesForDiscovery(ctx, "p2", persistence.ScheduleDiscoveryFilter{})
		require.NoError(t, err)
		require.Empty(t, results)
		require.Zero(t, total)
		changed, err := NewScheduleRepo(db).UpdateNextRunIfCurrent(ctx, schedule.ID, scheduled.ID, schedule.NextRun, nil)
		require.NoError(t, err)
		require.False(t, changed)
		value, err := settings.Get(ctx, "github_auth_mode")
		require.NoError(t, err)
		require.Empty(t, value)
		rows, err := NewUpcomingRepo(db).ListWaitingActiveTasks(ctx, "p2")
		require.NoError(t, err)
		require.Empty(t, rows)
		rows, err = NewUpcomingRepo(db).ListWaitingActiveTasks(ctx, models.AllProjectsID)
		require.NoError(t, err)
		require.Empty(t, rows)
		foreign, err := hooks.GetByID(ctx, hook.ID)
		require.NoError(t, err)
		require.Nil(t, foreign)
		changed, err = catalog.UpdateStandardOAuthTokensIfRevision(ctx, second.ID, second.OAuthConfigRevision, second.Provider, "bad", "bad", 1)
		require.NoError(t, err)
		require.False(t, changed)
		require.Error(t, catalog.Delete(ctx, second.ID))
	}
	deny(a)
	deny(admin)
	for _, ctx := range []context.Context{t.Context(), monitor, persistence.WithServerMaintenance(monitor)} {
		_, err := audit.ChatResourceOwner(ctx, "task", chat.ID)
		require.Error(t, err)
		for _, id := range []string{task.ID, chat.ID} {
			row, err := tasks.GetByID(ctx, id)
			require.NoError(t, err)
			require.Nil(t, row)
		}
		entry, err := executions.GetByID(ctx, run.ID)
		require.NoError(t, err)
		require.Nil(t, entry)
		status, err := executions.GetAPIChatStatusByID(ctx, run.ID)
		require.NoError(t, err)
		require.Nil(t, status)
		saved, err := NewScheduleRepo(db).GetByID(ctx, schedule.ID)
		require.NoError(t, err)
		require.Nil(t, saved)
	}
	for _, ctx := range []context.Context{shared, server, persistence.WithMaintenanceOrg(t.Context(), "second")} {
		owner, err := audit.ChatResourceOwner(ctx, "task", chat.ID)
		require.NoError(t, err)
		require.Equal(t, "local-owner", owner)
		row, err := tasks.GetByID(ctx, task.ID)
		require.NoError(t, err)
		require.NotNil(t, row)
		entry, err := executions.GetByID(ctx, run.ID)
		require.NoError(t, err)
		require.NotNil(t, entry)
		saved, err := NewScheduleRepo(db).GetByID(ctx, schedule.ID)
		require.NoError(t, err)
		require.NotNil(t, saved)
	}
	got, err := tasks.GetByID(shared, chat.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	rows, err := NewUpcomingRepo(db).ListWaitingActiveTasks(shared, models.AllProjectsID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, task.ID, rows[0].Task.ID)
	require.ErrorIs(t, tasks.Create(a, &models.Task{Title: "foreign", Category: models.CategoryActive, ProjectID: "default", AgentID: &second.ID}), persistence.ErrProjectDenied)
	_, err = db.Exec(`UPDATE tasks SET agent_id=? WHERE id=?`, first.ID, task.ID)
	require.NoError(t, err)
	require.ErrorIs(t, catalog.Delete(a, first.ID), persistence.ErrProjectDenied)
	_, err = db.Exec(`INSERT INTO tasks(id,title,category,project_id,agent_definition_id) VALUES('wrong','wrong','active','default',?)`, agent.ID)
	require.NoError(t, err)
	require.ErrorIs(t, agents.Delete(b, agent.ID), persistence.ErrProjectDenied)
	_, err = db.Exec(`DELETE FROM org_memberships WHERE org_id='second' AND user_id='local-owner'`)
	require.NoError(t, err)
	deny(shared)
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id='bob'`)
	require.NoError(t, err)
	deny(b)
}

func TestRejectReservationOnlyClosesAffectedRun(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status) VALUES('reserved','default','run','active','running');
 INSERT INTO executions(id,task_id,status) VALUES('current','reserved','queued')`)
	require.NoError(t, err)
	repo := NewTaskRepo(db, nil)
	cancel := func(task, execution string, expected models.ExecutionStatus, want bool) {
		t.Helper()
		changed, err := repo.CloseExecutionOnAccessError(t.Context(), task, execution, expected, persistence.ErrProjectDenied)
		require.NoError(t, err)
		require.Equal(t, want, changed)
	}
	check := func(wantTask, wantExec string) {
		t.Helper()
		var task, exec string
		require.NoError(t, db.QueryRow(`SELECT t.status,e.status FROM tasks t JOIN executions e ON t.id=e.task_id WHERE e.id='current'`).Scan(&task, &exec))
		require.Equal(t, wantTask, task)
		require.Equal(t, wantExec, exec)
	}
	cancel("other", "current", models.ExecQueued, false)
	check("running", "queued")
	cancel("reserved", "current", models.ExecQueued, true)
	check("cancelled", "cancelled")
	_, err = db.Exec(`UPDATE tasks SET status='running',category='active' WHERE id='reserved'; INSERT INTO executions(id,task_id,status) VALUES('next','reserved','running')`)
	require.NoError(t, err)
	cancel("reserved", "current", models.ExecQueued, false)
	cancel("reserved", "next", models.ExecQueued, false)
	_, err = db.Exec(`UPDATE executions SET status='running' WHERE id='current'`)
	require.NoError(t, err)
	cancel("reserved", "current", models.ExecRunning, true)
	var next string
	require.NoError(t, db.QueryRow(`SELECT status FROM executions WHERE id='next'`).Scan(&next))
	require.Equal(t, "running", next)
	check("running", "cancelled")
	cancel("reserved", "", models.ExecRunning, false)
	// Even a finished successor owns the task. The active-run guard alone
	// would not protect it while its board update is still pending.
	_, err = db.Exec(`UPDATE executions SET status='completed' WHERE id='next'; UPDATE executions SET status='running' WHERE id='current'`)
	require.NoError(t, err)
	cancel("reserved", "current", models.ExecRunning, true)
	check("running", "cancelled")
}

func TestWorkerLimitsReadOnlyCapacityFields(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	catalog := NewLLMConfigRepo(db)
	config := &models.LLMConfig{Name: "worker", Provider: models.ProviderOpenAI, Model: "test", AuthMethod: models.AuthMethodAPIKey, APIKey: "private", MaxWorkers: 3, WorkerTimeout: 17}
	require.NoError(t, catalog.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), config))
	counter.Reset()
	counter.SetEnabled(true)
	limit, timeout, err := catalog.ModelWorkerLimits(ctx, config.ID)
	require.NoError(t, err)
	require.Equal(t, 3, limit)
	require.Equal(t, 17, timeout)
	_, err = NewProjectRepo(db).ProjectWorkerLimit(ctx, "default")
	require.NoError(t, err)
	counter.SetEnabled(false)
	require.Equal(t, []string{"SELECT max_workers, worker_timeout FROM agent_configs WHERE id=?", "SELECT COALESCE(max_workers,0) FROM projects WHERE id=?"}, counter.Statements())
}

func TestChatContextAndCalendarProjectAccess(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('owner','owner');
 INSERT INTO org_memberships VALUES('second','owner','owner'),('second','local-owner','member');
 INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second',owner_user_id='owner' WHERE project_id='p2';
 INSERT INTO project_members VALUES('p2','local-owner','viewer')`)
	require.NoError(t, err)
	repo := NewTaskRepo(db, nil)
	org := persistence.WithMaintenanceOrg(t.Context(), "second")
	task := &models.Task{ProjectID: "p2", Title: "Private schedule", Prompt: "Private prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, repo.Create(org, task))
	viewer := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	check := func(ctx context.Context, want int) {
		t.Helper()
		chat, err := repo.ListChatContextByProject(ctx, "p2")
		require.NoError(t, err)
		require.Len(t, chat, want)
		calendar, err := repo.ListWithSchedulesByProject(ctx, "p2")
		require.NoError(t, err)
		require.Len(t, calendar, want)
		if want == 1 {
			require.Equal(t, task.ID, chat[0].ID)
			require.Equal(t, task.ID, calendar[0].Task.ID)
		}
	}
	check(viewer, 1)
	check(org, 1)
	check(t.Context(), 0)
	check(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), 0)
	_, err = db.Exec(`DELETE FROM project_members WHERE project_id='p2' AND user_id='local-owner'`)
	require.NoError(t, err)
	check(viewer, 0)
}

func TestProtectedAgentMaintenanceIsolation(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second')`)
	require.NoError(t, err)
	repo := NewAgentRepo(db)
	first := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	second := persistence.WithMaintenanceOrg(t.Context(), "second")
	admin := models.WithPrincipal(first, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	server := persistence.WithServerMaintenance(t.Context())
	create := func(ctx context.Context, kind string) string {
		t.Helper()
		a := &models.Agent{Name: kind, SystemKind: kind, Key: kind, CreatedBy: models.AgentCreatedBySystem, GeneratedStatus: models.AgentStatusProtected}
		require.NoError(t, repo.Create(ctx, a))
		return a.ID
	}
	current := create(first, models.AgentSystemKindMemoryCurator)
	other := create(second, models.AgentSystemKindMemoryCurator)
	legacy := create(first, "memory")
	foreign := create(second, "memory")
	goal := create(first, models.AgentSystemKindGoal)
	seeded, err := repo.GetByKey(first, models.AgentSystemKindSkillCurator)
	require.NoError(t, err)
	require.NotNil(t, seeded)
	skill := seeded.ID
	for _, id := range []string{current, goal, skill, legacy} {
		for _, ctx := range []context.Context{first, admin, server, t.Context()} {
			require.Error(t, repo.Delete(ctx, id))
			require.Error(t, repo.DeleteBulk(ctx, []string{id}))
		}
	}
	for _, ctx := range []context.Context{admin, server, t.Context(), second} {
		require.Error(t, repo.DeleteLegacySystemAgent(ctx, current, legacy))
	}
	for _, pair := range [][2]string{{current, current}, {other, legacy}, {current, foreign}, {goal, legacy}, {current, goal}, {current, skill}, {legacy, current}} {
		require.Error(t, repo.DeleteLegacySystemAgent(first, pair[0], pair[1]))
	}
	// Reassignment between discovery and cleanup must invalidate the deletion.
	_, err = db.Exec(`UPDATE agents SET system_kind='goal' WHERE id=?`, legacy)
	require.NoError(t, err)
	require.Error(t, repo.DeleteLegacySystemAgent(first, current, legacy))
	_, err = db.Exec(`UPDATE agents SET system_kind='memory' WHERE id=?`, legacy)
	require.NoError(t, err)
	require.NoError(t, repo.DeleteLegacySystemAgent(first, current, legacy))
	for _, id := range []string{current, other, goal, skill, foreign, legacy} {
		a, err := repo.GetByID(server, id)
		require.NoError(t, err)
		require.Equal(t, id == legacy, a == nil, id)
	}
}

func TestManagedRemoteOrganizations(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second'); INSERT INTO org_memberships VALUES('second','local-owner','admin')`)
	require.NoError(t, err)
	repo := NewOrganizationRepo(db)
	orgs, err := repo.ManagedRemoteOrganizations(persistence.WithServerMaintenance(t.Context()))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{models.DefaultOrgID, "second"}, orgs)
	for _, org := range orgs {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org})
		_, err := repo.ManagedRemoteOrganizations(persistence.WithServerMaintenance(ctx))
		require.ErrorIs(t, err, persistence.ErrOrgDenied)
		require.NoError(t, repo.SetPreferences(ctx, models.BootstrapUserID, map[string]string{"ui.saved_servers": org}))
	}
	for _, org := range orgs {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org})
		prefs, err := repo.Preferences(ctx, models.BootstrapUserID, []string{"ui.saved_servers"})
		require.NoError(t, err)
		require.Equal(t, org, prefs["ui.saved_servers"])
	}
}

func TestTaskWriteScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('owner','owner');
 INSERT INTO org_memberships VALUES('second','owner','owner'),('second','local-owner','member');
 INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second',owner_user_id='owner' WHERE project_id='p2';
 INSERT INTO project_members VALUES('p2','local-owner','editor')`)
	require.NoError(t, err)
	repo := NewTaskRepo(db, nil)
	org := persistence.WithMaintenanceOrg(t.Context(), "second")
	wrong := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	server := persistence.WithServerMaintenance(t.Context())
	actor := models.WithPrincipal(org, models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	task := &models.Task{ProjectID: "p2", Title: "Original", Category: models.CategoryActive, Status: models.StatusPending, Priority: 2}
	require.NoError(t, repo.Create(org, task))
	require.NoError(t, repo.UpdateWorktreeInfo(actor, task.ID, "/saved", "task/saved"))
	require.NoError(t, repo.UpdateMergeStatus(org, task.ID, models.MergeStatusPending))
	require.NoError(t, repo.UpdateMergeTargetBranch(org, task.ID, "main"))
	require.NoError(t, repo.SetActiveMergeConflictOwner(org, task.ProjectID, task.ID))
	executions := NewExecutionRepo(db)
	run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, executions.Create(actor, run))
	model := &models.LLMConfig{Name: "Second model", Provider: models.ProviderAnthropic, Model: "test"}
	require.NoError(t, NewLLMConfigRepo(db).Create(org, model))
	foreign := &models.LLMConfig{Name: "Other model", Provider: models.ProviderAnthropic, Model: "test"}
	require.NoError(t, NewLLMConfigRepo(db).Create(wrong, foreign))
	require.NoError(t, executions.UpdateDiffOutput(actor, run.ID, "saved diff"))
	denyMetadata := func(t *testing.T, ctx context.Context) {
		t.Helper()
		require.ErrorIs(t, executions.SetAgentConfigIfEmpty(ctx, run.ID, model.ID), persistence.ErrProjectDenied)
		require.ErrorIs(t, executions.UpdateDiffOutput(ctx, run.ID, "foreign diff"), persistence.ErrProjectDenied)
		require.ErrorIs(t, executions.InvalidateDiffOutput(ctx, run.ID), persistence.ErrProjectDenied)
		require.ErrorIs(t, executions.UpsertSwarmParentResult(ctx, task.ID, run.ID, "foreign", "foreign diff", 10), persistence.ErrProjectDenied)
	}

	require.NoError(t, repo.UpdateDetailProperty(actor, task.ID, "prompt", "saved"))
	_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE project_id='p2'`)
	require.NoError(t, err)
	denyMetadata(t, actor)
	require.ErrorIs(t, repo.ClearWorktreeInfo(actor, task.ID), persistence.ErrProjectDenied)
	require.ErrorIs(t, repo.UpdateMergeStatus(actor, task.ID, models.MergeStatusMerged), persistence.ErrProjectDenied)
	_, err = db.Exec(`DELETE FROM project_members WHERE project_id='p2'`)
	require.NoError(t, err)
	for name, ctx := range map[string]context.Context{"missing": t.Context(), "foreign": wrong, "revoked": actor} {
		t.Run(name, func(t *testing.T) {
			denyMetadata(t, ctx)
			readiness, err := executions.SuccessCompletionReadiness(ctx, run.ID)
			require.NoError(t, err)
			require.Equal(t, persistence.CompleteSuccessAlreadyTerminal, readiness)
			require.ErrorIs(t, executions.Complete(ctx, run.ID, models.ExecFailed, "foreign output", "foreign error", 42, 50), persistence.ErrProjectDenied)
			_, err = repo.CompleteExecutionSuccess(ctx, run.ID, "foreign success", 1, 2)
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
			_, err = executions.CancelActiveByTaskThroughHistoryOrderReturningIDs(ctx, task.ID, 1<<62)
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
			changed := *task
			changed.Title = name
			require.ErrorIs(t, repo.Update(ctx, &changed), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateDetailProperty(ctx, task.ID, "prompt", "denied"), persistence.ErrProjectDenied)
			require.ErrorIs(t, NewExecutionRepo(db).Create(ctx, &models.Execution{TaskID: task.ID, Status: models.ExecQueued}), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateStatus(ctx, task.ID, models.StatusFailed), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateCategory(ctx, task.ID, models.CategoryBacklog), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateAutoMerge(ctx, task.ID, true, "main"), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateWorktreeInfo(ctx, task.ID, "/foreign", "other"), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.ClearWorktreeInfo(ctx, task.ID), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusMerged), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateMergeTargetBranch(ctx, task.ID, "other"), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.SetActiveMergeConflictOwner(ctx, task.ProjectID, task.ID), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.ClearActiveMergeConflictOwner(ctx, task.ID), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.Delete(ctx, task.ID), persistence.ErrProjectDenied)
			changed.ID = ""
			require.ErrorIs(t, repo.Create(ctx, &changed), persistence.ErrProjectDenied)
		})
	}
	require.ErrorIs(t, executions.SetAgentConfigIfEmpty(org, run.ID, foreign.ID), persistence.ErrProjectDenied)
	require.ErrorIs(t, executions.SetAgentConfigIfEmpty(server, run.ID, foreign.ID), persistence.ErrProjectDenied)
	var diff string
	var invalidated bool
	require.NoError(t, db.QueryRow(`SELECT diff_output, diff_output_invalidated FROM executions WHERE id=? AND agent_config_id IS NULL`, run.ID).Scan(&diff, &invalidated))
	require.Equal(t, "saved diff", diff)
	require.False(t, invalidated)
	require.NoError(t, executions.SetAgentConfigIfEmpty(org, run.ID, model.ID))
	stored, err := executions.GetByID(org, run.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, model.ID, stored.AgentConfigID)
	require.Equal(t, models.ExecRunning, stored.Status)
	require.Empty(t, stored.Output)
	require.Empty(t, stored.ErrorMessage)
	require.Zero(t, stored.TokensUsed)
	var closed bool
	require.NoError(t, db.QueryRow(`SELECT steering_closed FROM executions WHERE id=?`, run.ID).Scan(&closed))
	require.False(t, closed)
	ready, err := executions.SuccessCompletionReadiness(org, run.ID)
	require.NoError(t, err)
	require.Equal(t, persistence.CompleteSuccessCompleted, ready)
	require.NoError(t, executions.Complete(org, run.ID, models.ExecCompleted, "result", "", 10, 20))
	saved, err := repo.GetByID(org, task.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", saved.Title)
	require.Equal(t, "saved", saved.Prompt)
	require.Equal(t, "/saved", saved.WorktreePath)
	require.Equal(t, "task/saved", saved.WorktreeBranch)
	require.Equal(t, "main", saved.MergeTargetBranch)
	require.Equal(t, models.MergeStatusPending, saved.MergeStatus)
	conflict, err := repo.ActiveMergeConflictOwner(org, task.ProjectID)
	require.NoError(t, err)
	require.Equal(t, task.ID, conflict)
	require.NoError(t, repo.ClearActiveMergeConflictOwner(org, task.ID))
	require.ErrorIs(t, repo.SetActiveMergeConflictOwner(org, "default", task.ID), persistence.ErrProjectDenied)
	require.NoError(t, repo.ClearWorktreeInfo(server, task.ID))
	saved.Title = "Changed"
	require.NoError(t, repo.Update(org, saved))
	saved.ProjectID = "default"
	require.ErrorIs(t, repo.Update(wrong, saved), persistence.ErrProjectDenied)
	require.NoError(t, repo.UpdateStatus(server, task.ID, models.StatusFailed))
	require.NoError(t, repo.Delete(org, task.ID))
	chat := &models.Task{ProjectID: models.AllProjectsID, Title: "Personal", Category: models.CategoryChat, Status: models.StatusPending, Priority: 2}
	require.NoError(t, repo.Create(org, chat))
	require.ErrorIs(t, repo.Delete(wrong, chat.ID), persistence.ErrProjectDenied)
	require.NoError(t, repo.Delete(org, chat.ID))
}

func TestProjectCreationScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('owner','owner');
 INSERT INTO org_memberships VALUES('second','owner','owner'),('second','local-owner','member')`)
	require.NoError(t, err)
	repo := NewProjectRepo(db)
	org := persistence.WithMaintenanceOrg(t.Context(), "second")
	actor := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	for _, tc := range []struct {
		ctx   context.Context
		owner string
	}{{org, "owner"}, {actor, models.BootstrapUserID}} {
		project := &models.Project{Name: tc.owner}
		require.NoError(t, repo.Create(tc.ctx, project))
		var orgID, owner string
		require.NoError(t, db.QueryRow(`SELECT org_id,owner_user_id FROM project_organizations WHERE project_id=?`, project.ID).Scan(&orgID, &owner))
		require.Equal(t, "second", orgID)
		require.Equal(t, tc.owner, owner)
	}
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id='owner'; DELETE FROM org_memberships WHERE org_id='second' AND user_id='local-owner'`)
	require.NoError(t, err)
	for name, ctx := range map[string]context.Context{
		"missing": t.Context(), "server": persistence.WithServerMaintenance(t.Context()), "empty": persistence.WithMaintenanceOrg(t.Context(), ""),
		"no active owner": org, "revoked": actor, "disabled": models.WithPrincipal(t.Context(), models.Principal{UserID: "owner", OrgID: "second"}),
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, repo.Create(ctx, &models.Project{Name: "denied"}), persistence.ErrOrgDenied)
		})
	}
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM projects WHERE name='denied'`).Scan(&count))
	require.Zero(t, count)
}

func TestProjectMutationScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('owner','owner');
 INSERT INTO org_memberships VALUES('second','owner','owner'),('second','local-owner','member')`)
	require.NoError(t, err)
	repo := NewProjectRepo(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: "owner", OrgID: "second"})
	project := &models.Project{Name: "Original", RepoPath: "/original"}
	require.NoError(t, repo.Create(owner, project))
	org := persistence.WithMaintenanceOrg(t.Context(), "second")
	server := persistence.WithServerMaintenance(t.Context())
	wrong := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	member := models.WithPrincipal(org, models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	limit := 3
	for name, ctx := range map[string]context.Context{
		"missing": t.Context(), "foreign": wrong, "empty": persistence.WithMaintenanceOrg(t.Context(), ""),
		"nested": persistence.WithServerMaintenance(wrong), "member": member,
	} {
		t.Run(name, func(t *testing.T) {
			changed := *project
			changed.Name, changed.RepoPath = name, "/changed"
			require.ErrorIs(t, repo.UpdateSettings(ctx, &changed), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.Update(ctx, &changed), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.UpdateWorkerLimit(ctx, project.ID, &limit), persistence.ErrProjectDenied)
			_, deleted, err := repo.DeleteWithCleanupManifest(ctx, project.ID, func(persistence.TaskDeletionManifest) error {
				t.Fatal("unauthorized deletion reached cleanup")
				return nil
			})
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
			require.False(t, deleted)
		})
	}
	saved, err := repo.GetByID(org, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", saved.Name)
	require.Equal(t, "/original", saved.RepoPath)
	require.Nil(t, saved.MaxWorkers)
	saved.Name = "Updated"
	require.NoError(t, repo.UpdateSettings(org, saved))
	require.NoError(t, repo.UpdateWorkerLimit(server, project.ID, &limit))
	require.NoError(t, repo.Delete(org, project.ID))
}

func TestCatalogWriteScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('other','Other')`)
	require.NoError(t, err)
	configs, agents := NewLLMConfigRepo(db), NewAgentRepo(db)
	owner := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	model := &models.LLMConfig{Name: "Original", Provider: models.ProviderAnthropic, Model: "test", APIKey: "original"}
	agent := &models.Agent{Name: "Original", SystemPrompt: "original", Enabled: true}
	require.NoError(t, configs.Create(owner, model))
	require.NoError(t, agents.Create(owner, agent))
	model.APIKey, agent.SystemPrompt = "changed", "changed"
	other := persistence.WithMaintenanceOrg(t.Context(), "other")
	unscoped := []context.Context{
		t.Context(),
		persistence.WithServerMaintenance(t.Context()),
		persistence.WithMaintenanceOrg(t.Context(), ""),
		models.WithPrincipal(owner, models.Principal{UserID: "local-owner"}),
	}
	for _, ctx := range unscoped {
		require.ErrorIs(t, configs.Create(ctx, &models.LLMConfig{Name: "Unexpected", Provider: models.ProviderAnthropic, Model: "test"}), persistence.ErrProjectDenied)
		require.ErrorIs(t, agents.Create(ctx, &models.Agent{Name: "Unexpected"}), persistence.ErrOrgDenied)
	}
	oauth := &models.LLMConfig{Name: "Token", Provider: models.ProviderAnthropic, Model: "test", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "original"}
	require.NoError(t, configs.Create(owner, oauth))
	token, err := configs.GetByID(owner, oauth.ID)
	require.NoError(t, err)
	refresh := func(ctx context.Context) bool {
		changed, err := configs.UpdateStandardOAuthTokensIfRevision(ctx, token.ID, token.OAuthConfigRevision, token.Provider, "rotated", "", 0)
		require.NoError(t, err)
		return changed
	}
	for _, ctx := range append(unscoped, other) {
		require.False(t, refresh(ctx))
		require.Error(t, configs.BootstrapManagedGuest(ctx))
		require.Error(t, configs.Update(ctx, model))
		require.Error(t, agents.Update(ctx, agent))
		require.Error(t, agents.MarkArchived(ctx, agent.ID, "", ""))
		require.Error(t, agents.Delete(ctx, agent.ID))
		require.Error(t, configs.Delete(ctx, model.ID))
	}
	require.True(t, refresh(owner))
	saved, err := configs.GetByID(owner, model.ID)
	require.NoError(t, err)
	require.Equal(t, "original", saved.APIKey)
	stored, err := agents.GetByID(owner, agent.ID)
	require.NoError(t, err)
	require.Equal(t, "original", stored.SystemPrompt)
	require.True(t, stored.Enabled)
	require.ErrorIs(t, agents.Create(other, &models.Agent{Name: "Foreign", ProjectID: "default"}), persistence.ErrProjectDenied)
	require.NoError(t, agents.Update(owner, agent))
	require.NoError(t, configs.Update(owner, model))
}

func TestTaskGitActionInheritanceByOrganization(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO org_memberships VALUES('second','local-owner','owner');
 INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second' WHERE project_id='p2'`)
	require.NoError(t, err)
	owner := func(org string) context.Context {
		return models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org, Role: "owner"})
	}
	a, b := owner(models.DefaultOrgID), owner("second")
	tasks, settings := NewTaskRepo(db, nil), NewSettingsRepo(db)
	check := func(creator, ctx, other context.Context, project, want string) {
		t.Helper()
		key := persistence.RememberedGitActionKey(ctx, project)
		require.NoError(t, settings.Set(other, key, `{"method":"merge"}`))
		if want != "" {
			require.NoError(t, settings.Set(ctx, key, want))
		}
		task := &models.Task{ProjectID: project, Title: "Task " + want, Category: models.CategoryActive, Status: models.StatusPending, Priority: 2}
		require.NoError(t, tasks.Create(creator, task))
		require.NoError(t, settings.Set(ctx, key, `{"method":"rebase"}`))
		saved := persistence.TaskGitActionKey(task.ID)
		got, err := settings.Get(ctx, saved)
		require.NoError(t, err)
		require.Equal(t, want, got)
		foreign, err := settings.Get(other, saved)
		require.NoError(t, err)
		require.Empty(t, foreign)
	}
	check(a, a, b, "default", `{"method":"ff"}`)
	check(b, b, a, "p2", "")
	check(b, b, a, "p2", `{"method":"squash"}`)
	check(persistence.WithServerMaintenance(t.Context()), b, a, "p2", `{"method":"ff"}`)
}

func TestPersonalPreferenceOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewOrganizationRepo(db)
	ctx := t.Context()
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('bob','bob');
 INSERT INTO org_memberships VALUES('second','bob','member'),('default','bob','member')`)
	require.NoError(t, err)
	actor := func(id, org string) context.Context {
		return models.WithPrincipal(ctx, models.Principal{UserID: id, OrgID: org})
	}
	bob := actor("bob", "second")
	keys := []string{"ui.workspace_tabs", "ui.theme"}
	saved := map[string]string{"ui.workspace_tabs": "private", "ui.theme": "dark"}
	require.NoError(t, repo.SetPreferences(bob, "bob", saved))
	deny := func(c context.Context) {
		t.Helper()
		got, err := repo.Preferences(c, "bob", keys)
		require.Empty(t, got)
		if err != nil {
			require.ErrorIs(t, err, persistence.ErrOrgDenied)
		}
		require.ErrorIs(t, repo.SetPreferences(c, "bob", saved), persistence.ErrOrgDenied)
		photo := "replacement"
		require.ErrorIs(t, repo.UpdateProfile(c, "bob", "changed", &photo), persistence.ErrOrgDenied)
		ok, err := repo.ComparePreferences(c, "bob", nil, saved, nil)
		require.ErrorIs(t, err, persistence.ErrOrgDenied)
		require.False(t, ok)
	}
	for _, c := range []context.Context{ctx, persistence.WithServerMaintenance(ctx), persistence.WithMaintenanceOrg(ctx, "second"), actor("bob", ""), actor(models.BootstrapUserID, "default")} {
		deny(c)
	}
	other := actor("bob", "default")
	got, err := repo.Preferences(other, "bob", keys)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"ui.theme": "dark"}, got)
	raw := "workspace:second:ui.workspace_tabs"
	_, err = repo.Preferences(other, "bob", []string{raw})
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	require.ErrorIs(t, repo.SetPreferences(other, "bob", map[string]string{raw: "changed"}), persistence.ErrOrgDenied)
	_, err = repo.ComparePreferences(other, "bob", nil, nil, map[string]string{raw: "private"})
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	ok, err := repo.ComparePreferences(bob, "bob", saved, map[string]string{"ui.workspace_tabs": "updated"}, nil)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = db.Exec(`DELETE FROM org_memberships WHERE org_id='second' AND user_id='bob'`)
	require.NoError(t, err)
	deny(bob)
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id='bob'`)
	require.NoError(t, err)
	deny(other)
}
