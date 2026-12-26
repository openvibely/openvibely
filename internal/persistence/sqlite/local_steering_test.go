package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestCommitLocalSteeringIsAtomicAndSurvivesRequeue(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	executions := NewExecutionRepo(db)
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning}
	require.NoError(t, executions.Create(ctx, execution))
	repo := NewThreadInputRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: execution.ID, Content: "steer"}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, input, execution.ID))
	history := []any{map[string]any{"type": "message", "role": "user", "content": "steer"}}
	require.Error(t, repo.CommitLocalSteering(ctx, persistence.LocalSteeringCommit{ExecutionID: execution.ID, InputIDs: []string{input.ID, "missing"}, ResponsesHistory: history}))
	stored, err := repo.GetByID(ctx, input.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
	require.NoError(t, repo.CommitLocalSteering(ctx, persistence.LocalSteeringCommit{ExecutionID: execution.ID, InputIDs: []string{input.ID}, ResponsesHistory: history}))
	require.NoError(t, repo.CommitLocalSteering(ctx, persistence.LocalSteeringCommit{ExecutionID: execution.ID, InputIDs: []string{input.ID}, ResponsesHistory: history}))
	requeued, err := repo.CloseWorkerSteering(ctx, execution.ID)
	require.NoError(t, err)
	require.Empty(t, requeued)
	replay, err := executions.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
	require.NoError(t, err)
	require.Len(t, replay[execution.ID], 1)
	require.Contains(t, replay[execution.ID][0].TranscriptJSON, "steer")
}

func TestCommitLocalSteeringRequiresExecutionEditor(t *testing.T) {
	db := testutil.NewTestDB(t)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	task := createThreadInputTask(t, owner, db, "default")
	executions := NewExecutionRepo(db)
	run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, executions.Create(owner, run))
	inputs := NewThreadInputRepo(db)
	original := persistence.LocalSteeringCommit{ExecutionID: run.ID, ResponsesHistory: []any{"original"}}
	require.NoError(t, inputs.CommitLocalSteering(owner, original))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, ExpectedTurnID: run.ID, Content: "instruction"}
	require.NoError(t, inputs.CreateSteeringForActiveExecution(owner, input, run.ID))
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
 INSERT INTO users(id,username) VALUES('worker','worker');
 INSERT INTO org_memberships VALUES('default','worker','member'),('second','worker','owner');
 INSERT INTO project_members VALUES('default','worker','viewer')`)
	require.NoError(t, err)
	worker := models.WithPrincipal(t.Context(), models.Principal{UserID: "worker", OrgID: models.DefaultOrgID})
	commit := persistence.LocalSteeringCommit{ExecutionID: run.ID, InputIDs: []string{input.ID}, ResponsesHistory: []any{"replacement"}}
	deny := func(ctx context.Context) {
		t.Helper()
		require.ErrorIs(t, inputs.CommitLocalSteering(ctx, commit), persistence.ErrProjectDenied)
		historyOnly := commit
		historyOnly.InputIDs = nil
		require.ErrorIs(t, inputs.CommitLocalSteering(ctx, historyOnly), persistence.ErrProjectDenied)
		stored, err := inputs.GetByID(owner, input.ID)
		require.NoError(t, err)
		require.Equal(t, models.ThreadInputPending, stored.InputStatus)
		replay, err := executions.ReplayMessagesByExecutionIDs(owner, []string{run.ID})
		require.NoError(t, err)
		require.Len(t, replay[run.ID], 1)
		require.JSONEq(t, `{"responses_input":["original"]}`, replay[run.ID][0].TranscriptJSON)
	}
	deny(t.Context())
	deny(persistence.WithMaintenanceOrg(t.Context(), "second"))
	deny(worker)
	_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE user_id='worker'`)
	require.NoError(t, err)
	deny(models.WithPrincipal(t.Context(), models.Principal{UserID: "worker", OrgID: "second"}))
	require.NoError(t, inputs.CommitLocalSteering(worker, commit))
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='worker'`)
	require.NoError(t, err)
	require.ErrorIs(t, inputs.CommitLocalSteering(worker, original), persistence.ErrProjectDenied)
	replay, err := executions.ReplayMessagesByExecutionIDs(owner, []string{run.ID})
	require.NoError(t, err)
	require.Len(t, replay[run.ID], 1)
	require.JSONEq(t, `{"responses_input":["replacement"]}`, replay[run.ID][0].TranscriptJSON)
}
