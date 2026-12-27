package sqlite

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestThreadInputRepo_SubscribeSteeringWakeupsCoalescesConcurrentNotification(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	repo := NewThreadInputRepo(db)
	task := createThreadInputTask(t, ctx, db, "default")
	agent := createThreadInputLLMConfig(t, ctx, db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, active))
	input := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID,
		AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "pending",
	}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, input, active.ID))

	// Hold the only connection so a post-commit notification can arrive
	// after listener registration but before the pending-input query returns.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	waits := db.Stats().WaitCount
	ready := make(chan struct{})
	var wakeup <-chan struct{}
	var unsubscribe func()
	go func() {
		wakeup, unsubscribe = repo.SubscribeSteeringWakeups(active.ID)
		close(ready)
	}()
	require.Eventually(t, func() bool { return db.Stats().WaitCount > waits }, 5*time.Second, time.Millisecond)
	repo.notifySteeringWakeups(active.ID)
	require.NoError(t, conn.Close())

	select {
	case <-ready:
		defer unsubscribe()
	case <-time.After(5 * time.Second):
		t.Fatal("subscription blocked while seeding an already notified listener")
	}
	require.Len(t, wakeup, 1)
	<-wakeup
	repo.notifySteeringWakeups(active.ID)
	require.Len(t, wakeup, 1)
}
