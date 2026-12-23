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

func TestTaskNotificationsRecipientsAndReadState(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := context.Background()
	repo := NewAlertRepo(db)
	p := createTestProject(t, NewProjectRepo(db))
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob'),('stranger','stranger'); INSERT INTO org_memberships VALUES('default','alice','member'),('default','bob','member'),('default','stranger','member'); INSERT INTO project_members(project_id,user_id,role) VALUES(?,'alice','viewer'),(?,'bob','editor')`, p.ID, p.ID)
	require.NoError(t, err)
	alice := models.WithPrincipal(ctx, models.Principal{UserID: "alice", Username: "alice"})
	bob := models.WithPrincipal(ctx, models.Principal{UserID: "bob", Username: "bob"})
	stranger := models.WithPrincipal(ctx, models.Principal{UserID: "stranger", Username: "stranger"})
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
		return notifyTaskMentions(bob, tx, task.ID, "mention-1", "@alice @bob @stranger email@bob `@stranger`")
	}))
	require.Len(t, list(bob), 2)
	require.Empty(t, list(stranger))
	// Retrying the exact message doesn't deliver a second mention.
	require.NoError(t, withImmediateTx(bob, db, func(tx sqlExecutor) error { return notifyTaskMentions(bob, tx, task.ID, "mention-1", "@alice @bob") }))
	require.Len(t, list(bob), 2)
	_, err = db.Exec(`DELETE FROM project_members WHERE project_id=? AND user_id='alice'`, p.ID)
	require.NoError(t, err)
	require.Empty(t, list(alice))
	_, err = repo.GetByIDForProject(alice, p.ID, a[0].ID)
	require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	require.ErrorIs(t, repo.MarkRead(alice, p.ID, a[0].ID), persistence.ErrAlertNotFound)
	// No receipt is delivered to a revoked subscriber.
	_, err = db.Exec(`INSERT INTO chat_input_requests(id,project_id,execution_id,questions_json,expires_at) VALUES('q2',?,?,'[]',datetime('now','+1 hour'))`, p.ID, exec.ID)
	require.NoError(t, err)
	var receipts int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM alert_recipients r JOIN alerts a ON a.id=r.alert_id WHERE a.idempotency_key='task-question:q2'`).Scan(&receipts))
	require.Zero(t, receipts)
}

func TestTaskMentionNames(t *testing.T) {
	require.Equal(t, []string{"alice", "bob"}, taskMentionNames("@alice, (@bob) email@stranger `@code`\n```\n@fenced\n``` @alice"))
}

func TestTaskMentionsAcceptedWritesAndRollback(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := t.Context()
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
	tasks := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Mentions", Prompt: "Please review @recipient", Category: models.CategoryActive, Status: models.StatusCompleted, AgentID: &agent.ID}
	require.NoError(t, tasks.Create(owner, task))
	count(1)
	execs := NewExecutionRepo(db)
	e := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, PromptSent: "Direct @recipient", IsFollowup: true}
	input := &models.ThreadInput{Content: e.PromptSent}
	started, err := execs.CreateDirectTaskFollowupOrQueue(owner, e, input)
	require.NoError(t, err)
	require.True(t, started)
	count(2)
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, AgentConfigID: agent.ID, Content: "Queued @recipient"}
	inputs := NewThreadInputRepo(db)
	require.NoError(t, inputs.CreateQueued(owner, queued))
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
	private := &models.Task{ProjectID: "default", Title: "Private", Prompt: "@recipient", Category: models.CategoryChat, Status: models.StatusPending}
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
	ctx := t.Context()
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
