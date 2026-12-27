package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestTaskNotificationsRecipientsAndReadState(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewAlertRepo(db)
	p := createTestProject(t, NewProjectRepo(db))
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob'),('stranger','stranger'); INSERT INTO org_memberships VALUES('default','alice','member'),('default','bob','member'),('default','stranger','member'); INSERT INTO project_members(project_id,user_id,role) VALUES(?,'alice','viewer'),(?,'bob','editor')`, p.ID, p.ID)
	require.NoError(t, err)
	alice := models.WithPrincipal(ctx, models.Principal{UserID: "alice", Username: "alice"})
	bob := models.WithPrincipal(ctx, models.Principal{UserID: "bob", Username: "bob"})
	stranger := models.WithPrincipal(ctx, models.Principal{UserID: "stranger", Username: "stranger"})
	people, err := repo.ListMentionPeople(alice, p.ID, "")
	require.NoError(t, err)
	require.Contains(t, people, models.MentionPerson{UserID: "bob", Username: "bob", DisplayName: "bob"})
	for _, person := range people {
		require.NotContains(t, []string{"alice", "stranger"}, person.Username)
	}
	people, err = repo.ListMentionPeople(stranger, p.ID, "")
	require.NoError(t, err)
	require.Empty(t, people)
	task := &models.Task{ProjectID: p.ID, Title: "Notifications", Prompt: "hello", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
	require.NoError(t, repo.SetTaskSubscribed(alice, task.ID, true))
	require.NoError(t, repo.SetTaskSubscribed(bob, task.ID, true))
	require.Error(t, repo.SetTaskSubscribed(stranger, task.ID, true))
	exec := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, exec))
	require.NoError(t, NewExecutionRepo(db).Complete(ctx, exec.ID, models.ExecCompleted, "done", "", 0, 0))
	list := func(c context.Context) []models.Alert {
		a, e := repo.ListByProject(c, p.ID, 50)
		require.NoError(t, e)
		return a
	}
	a := list(alice)
	require.Len(t, a, 1)
	require.Contains(t, a[0].Title, "completed")
	require.Len(t, list(bob), 1)
	require.Empty(t, list(stranger))
	require.NoError(t, repo.MarkRead(alice, p.ID, a[0].ID))
	require.True(t, list(alice)[0].IsRead)
	require.False(t, list(bob)[0].IsRead)
	count, err := repo.CountUnread(alice, p.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	count, err = repo.CountUnread(bob, p.ID)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	unread := false
	summaries, err := repo.ListFilteredSummaries(alice, p.ID, models.AlertListFilter{Read: &unread, Limit: 20})
	require.NoError(t, err)
	require.Empty(t, summaries)
	require.NoError(t, repo.SetTaskSubscribed(bob, task.ID, false))
	question := persistence.ChatInputRequestRecord{ID: "question", ProjectID: p.ID, ExecutionID: exec.ID, QuestionsJSON: `[]`, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, NewChatInputRequestRepo(db).Create(ctx, question))
	require.Len(t, list(alice), 2)
	require.Len(t, list(bob), 1)
	// Mention Bob despite his subscription being off; emails and code aren't mentions.
	require.NoError(t, withImmediateTx(bob, db, func(tx sqlExecutor) error {
		return notifyTaskMentions(bob, nil, tx, task.ID, "mention-1", "[alice](ov://user/alice) [bob](ov://user/bob) [stranger](ov://user/stranger) email@bob `@stranger`")
	}))
	require.Len(t, list(bob), 2)
	require.Empty(t, list(stranger))
	// Retrying the exact message doesn't deliver a second mention.
	require.NoError(t, withImmediateTx(bob, db, func(tx sqlExecutor) error {
		return notifyTaskMentions(bob, nil, tx, task.ID, "mention-1", "[alice](ov://user/alice) [bob](ov://user/bob)")
	}))
	require.Len(t, list(bob), 2)
	_, err = db.Exec(`DELETE FROM project_members WHERE project_id=? AND user_id='alice'`, p.ID)
	require.NoError(t, err)
	require.Empty(t, list(alice))
	_, err = repo.GetByIDForProject(alice, p.ID, a[0].ID)
	require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	require.ErrorIs(t, repo.MarkRead(alice, p.ID, a[0].ID), persistence.ErrAlertNotFound)
	// No alert is stored when the only remaining subscriber lost access.
	_, err = db.Exec(`INSERT INTO chat_input_requests(id,project_id,execution_id,questions_json,expires_at) VALUES('q2',?,?,'[]',datetime('now','+1 hour'))`, p.ID, exec.ID)
	require.NoError(t, err)
	var alertsCreated int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM alerts WHERE idempotency_key='task-question:q2'`).Scan(&alertsCreated))
	require.Zero(t, alertsCreated)
}

func TestTaskMentionsAcceptedWritesAndRollback(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('recipient','recipient'); INSERT INTO org_memberships VALUES('default','recipient','member'); INSERT INTO project_members VALUES('default','recipient','editor')`)
	require.NoError(t, err)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, Username: "admin"})
	recipient := models.WithPrincipal(ctx, models.Principal{UserID: "recipient", Username: "recipient"})
	alerts := NewAlertRepo(db)
	count := func(want int) {
		t.Helper()
		list, err := alerts.ListByProject(recipient, "default", 50)
		require.NoError(t, err)
		require.Len(t, list, want)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	b := events.NewBroadcaster()
	stores := NewStores(db, b)
	stream, err := b.Subscribe()
	require.NoError(t, err)
	defer b.Unsubscribe(stream)
	tasks := stores.Tasks
	task := &models.Task{ProjectID: "default", Title: "Mentions", Prompt: "Please review [recipient](ov://user/recipient)", Category: models.CategoryActive, Status: models.StatusCompleted, AgentID: &agent.ID}
	require.NoError(t, tasks.Create(owner, task))
	count(1)
	execs := stores.Executions
	e := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, PromptSent: "Direct [recipient](ov://user/recipient)", IsFollowup: true}
	input := &models.ThreadInput{Content: e.PromptSent}
	started, err := execs.CreateDirectTaskFollowupOrQueue(owner, e, input)
	require.NoError(t, err)
	require.True(t, started)
	count(2)
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, AgentConfigID: agent.ID, Content: "Queued [recipient](ov://user/recipient)"}
	inputs := stores.ThreadInputs
	require.NoError(t, inputs.CreateQueued(owner, queued))
	count(3)
	var delivered []string
	for len(stream) > 0 {
		if ev := <-stream; ev.Type == events.MentionToast {
			delivered = append(delivered, ev.MentionRecipient)
		}
	}
	require.Equal(t, []string{"recipient", "recipient", "recipient"}, delivered)
	// Roll back after the mention has been inserted and its event staged.
	rollback := &models.Task{ProjectID: "default", Title: "Rollback", Prompt: "[recipient](ov://user/recipient)", Category: models.CategoryActive, Status: models.StatusPending}
	err = tasks.CreateWithGoalAndCallback(owner, rollback, nil, func(persistence.Tx) error { return persistence.ErrProjectDenied })
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	for len(stream) > 0 {
		require.NotEqual(t, events.MentionToast, (<-stream).Type)
	}
	count(3)
	// Failed admission must not deliver a mention.
	_, err = db.Exec(`CREATE TRIGGER fail_mention_receipt BEFORE INSERT ON alert_recipients BEGIN SELECT RAISE(ABORT,'receipt failed'); END`)
	require.NoError(t, err)
	rejected := *queued
	rejected.ID = ""
	require.ErrorContains(t, inputs.CreateQueued(owner, &rejected), "receipt failed")
	var saved int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM thread_inputs WHERE id=?`, rejected.ID).Scan(&saved))
	require.Zero(t, saved)
	count(3)
	_, err = db.Exec(`DROP TRIGGER fail_mention_receipt`)
	require.NoError(t, err)
	// Private chats never create task mentions.
	private := &models.Task{ProjectID: "default", Title: "Private", Prompt: "[recipient](ov://user/recipient)", Category: models.CategoryChat, Status: models.StatusPending}
	require.NoError(t, tasks.Create(owner, private))
	count(3)
	// A disabled recipient receives no new mention and cannot read old ones.
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id='recipient'`)
	require.NoError(t, err)
	again := *queued
	again.ID = ""
	require.NoError(t, inputs.CreateQueued(owner, &again))
	count(0)
	var receipts int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM alert_recipients WHERE user_id='recipient'`).Scan(&receipts))
	require.Equal(t, 3, receipts)
}

func TestTaskNotificationsFailureDedupAndPersonalDelete(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('subscriber','subscriber'); INSERT INTO org_memberships VALUES('default','subscriber','member'); INSERT INTO project_members VALUES('default','subscriber','editor')`)
	require.NoError(t, err)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	member := models.WithPrincipal(ctx, models.Principal{UserID: "subscriber"})
	task := createThreadInputTask(t, owner, db, "default")
	alerts := NewAlertRepo(db)
	require.NoError(t, alerts.SetTaskSubscribed(owner, task.ID, true))
	require.NoError(t, alerts.SetTaskSubscribed(member, task.ID, true))
	execs := NewExecutionRepo(db)
	e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, execs.Create(owner, e))
	require.NoError(t, execs.Complete(owner, e.ID, models.ExecFailed, "", "failure", 0, 0))
	legacy := &models.Alert{ProjectID: "default", TaskID: &task.ID, ExecutionID: &e.ID, Title: "Failure", Type: models.AlertTaskFailed, Source: "task_execution", IdempotencyKey: "task-event:failed:" + e.ID}
	require.NoError(t, alerts.Create(ctx, legacy))
	list, err := alerts.ListByProject(member, "default", 50)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "failure", list[0].Message)
	require.NoError(t, alerts.Delete(member, "default", list[0].ID))
	memberList, err := alerts.ListByProject(member, "default", 50)
	require.NoError(t, err)
	require.Empty(t, memberList)
	_, err = alerts.GetByIDAdmin(member, list[0].ID)
	require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	_, err = alerts.GetByIdempotencyKey(member, "default", legacy.IdempotencyKey)
	require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	ownerList, err := alerts.ListByProject(owner, "default", 50)
	require.NoError(t, err)
	require.Len(t, ownerList, 1)
	require.NoError(t, alerts.MarkAllRead(owner, "default"))
	ownerList, err = alerts.ListByProject(owner, "default", 50)
	require.NoError(t, err)
	require.True(t, ownerList[0].IsRead)
}

func TestQueuedMessageEditMentions(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := t.Context()
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob'),('revoked','revoked'); INSERT INTO org_memberships VALUES('default','alice','member'),('default','bob','member'),('default','revoked','member'); INSERT INTO project_members VALUES('default','alice','editor'),('default','bob','editor'),('default','revoked','editor')`)
	require.NoError(t, err)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, Username: "admin"})
	alice := models.WithPrincipal(ctx, models.Principal{UserID: "alice"})
	bob := models.WithPrincipal(ctx, models.Principal{UserID: "bob"})
	task := createThreadInputTask(t, owner, db, "default")
	b := events.NewBroadcaster()
	inputs := NewStores(db, b).ThreadInputs
	stream, err := b.Subscribe()
	require.NoError(t, err)
	defer b.Unsubscribe(stream)
	alerts := NewAlertRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "Please review @alice @lalalla npm install @types/node [bob](ov://user/alice) [alice](ov://user/bob)"}
	require.NoError(t, inputs.CreateQueued(owner, input))
	list := func(user context.Context, want int) []models.Alert {
		t.Helper()
		a, e := alerts.ListByProject(user, "default", 50)
		require.NoError(t, e)
		require.Len(t, a, want)
		return a
	}
	list(alice, 0)
	list(bob, 0)
	_, err = inputs.EditPending(owner, input.ID, "Please review [alice](ov://user/alice)")
	require.NoError(t, err)
	a := list(alice, 1)
	require.NoError(t, alerts.MarkRead(alice, "default", a[0].ID))
	_, err = inputs.EditPending(owner, input.ID, "Please review [alice](ov://user/alice) again")
	require.NoError(t, err)
	require.True(t, list(alice, 1)[0].IsRead, "unchanged mentions must not reset read state")
	require.NoError(t, alerts.Delete(alice, "default", a[0].ID))
	_, err = inputs.EditPending(owner, input.ID, "No mentions")
	require.NoError(t, err)
	_, err = inputs.EditPending(owner, input.ID, "[alice](ov://user/alice)")
	require.NoError(t, err)
	list(alice, 0)
	// Wrong edit token rejects both the content change and notification.
	_, err = inputs.SetEditHold(owner, input.ID, true, "editor-token")
	require.NoError(t, err)
	_, err = inputs.EditPending(owner, input.ID, "[bob](ov://user/bob)", "wrong-token")
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	list(bob, 0)
	// A delivery write failure rolls back the accepted edit and retains the hold.
	_, err = db.Exec(`CREATE TRIGGER fail_edit_notification BEFORE INSERT ON alert_recipients BEGIN SELECT RAISE(ABORT,'receipt failed'); END`)
	require.NoError(t, err)
	_, err = inputs.EditPending(owner, input.ID, "[bob](ov://user/bob)", "editor-token")
	require.ErrorContains(t, err, "receipt failed")
	list(bob, 0)
	saved, err := inputs.GetByID(owner, input.ID)
	require.NoError(t, err)
	require.Equal(t, "[alice](ov://user/alice)", saved.Content)
	_, err = db.Exec(`DROP TRIGGER fail_edit_notification; DELETE FROM project_members WHERE user_id='revoked'`)
	require.NoError(t, err)
	_, err = inputs.EditPending(owner, input.ID, "[bob](ov://user/bob) [revoked](ov://user/revoked)", "editor-token")
	require.NoError(t, err)
	list(bob, 1)
	var revoked int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM alert_recipients WHERE user_id='revoked'`).Scan(&revoked))
	require.Zero(t, revoked)
	var recipients []string
	for len(stream) > 0 {
		if ev := <-stream; ev.Type == events.MentionToast {
			recipients = append(recipients, ev.MentionRecipient)
		}
	}
	require.Equal(t, []string{"alice", "bob"}, recipients)
}

func TestTaskMentionUsernamePunctuation(t *testing.T) {
	db := testutil.NewTestDB(t)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Username: "admin"})
	for _, name := range []string{"-bob", ".alice", "john", "john.", "carol"} {
		_, err := db.Exec(`INSERT INTO users(id,username) VALUES(?,?); INSERT INTO org_memberships VALUES('default',?,'member'); INSERT INTO project_members VALUES('default',?,'viewer')`, name, name, name, name)
		require.NoError(t, err)
	}
	task := createThreadInputTask(t, owner, db, "default")
	inputs := NewThreadInputRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "[-bob](ov://user/-bob) [.alice](ov://user/.alice) please check with [john.](ov://user/john.) Thanks [carol](ov://user/carol)."}
	require.NoError(t, inputs.CreateQueued(owner, input))
	check := func(name string, want int) {
		t.Helper()
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: name})
		count, err := NewAlertRepo(db).CountUnread(ctx, "default")
		require.NoError(t, err)
		require.Equal(t, want, count, name)
	}
	for _, name := range []string{"-bob", ".alice", "john.", "carol"} {
		check(name, 1)
	}
	check("john", 0)
	_, err := inputs.EditPending(owner, input.ID, "[john](ov://user/john) please review")
	require.NoError(t, err)
	check("john", 1)
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='john.'`)
	require.NoError(t, err)
	require.NoError(t, inputs.CreateQueued(owner, &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "[john.](ov://user/john.) please review"}))
	check("john", 1)
}

func TestTaskNotificationsSkipEmptyAudience(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	task := createThreadInputTask(t, ctx, db, "default")
	alerts := NewAlertRepo(db)
	require.NoError(t, alerts.SetTaskSubscribed(ctx, task.ID, false))
	execs := NewExecutionRepo(db)
	for _, status := range []models.ExecutionStatus{models.ExecCompleted, models.ExecFailed} {
		e := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
		require.NoError(t, execs.Create(ctx, e))
		require.NoError(t, execs.Complete(ctx, e.ID, status, "", "", 0, 0))
	}
	for _, source := range []string{"task_execution", "skill_dependency_approval"} {
		a := &models.Alert{ProjectID: "default", TaskID: &task.ID, Title: "Skipped", Source: source, IdempotencyKey: source}
		require.NoError(t, alerts.Create(ctx, a))
		require.Empty(t, a.ID)
	}
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM alerts WHERE task_id=?`, task.ID).Scan(&count))
	require.Zero(t, count)
}
