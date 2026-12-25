package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestDiscordQueuedInputProvenanceSurvivesRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := t.Context()
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	auth := NewDiscordAuthRepo(db)
	entry := &models.DiscordAuthorizedUser{ProjectID: "default", DiscordUserID: "123456789"}
	require.NoError(t, auth.Create(owner, entry))
	require.NoError(t, auth.BindApplicationUser(owner, "default", entry.ID, models.BootstrapUserID))
	admitted := models.WithDiscordIngressIdentity(owner, models.DiscordIngressIdentity{ExternalUserID: "123456789", ProjectID: "default", UserID: models.BootstrapUserID})
	task := createThreadInputTask(t, owner, db, "default")
	agent := createThreadInputLLMConfig(t, owner, db)
	require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(owner, task.ID, models.StatusCompleted))
	inputs := NewThreadInputRepo(db)
	input := models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, AgentConfigID: agent.ID, Content: "Continue"}
	identity, _ := models.DiscordIngressIdentityFromContext(admitted)
	candidate := input
	require.Error(t, inputs.CreateQueued(models.WithDiscordIngressIdentity(ctx, identity), &candidate))
	wrong := identity
	wrong.ProjectID = "foreign"
	candidate = input
	require.Error(t, inputs.CreateQueued(models.WithDiscordIngressIdentity(owner, wrong), &candidate))
	wrong = identity
	wrong.ExternalUserID = "999"
	candidate = input
	require.Error(t, inputs.CreateQueued(models.WithDiscordIngressIdentity(owner, wrong), &candidate))
	_, err := db.Exec(`CREATE TRIGGER fail_input_audit BEFORE INSERT ON project_audit_events WHEN NEW.action='discord.input_admitted' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	require.NoError(t, err)
	require.Error(t, inputs.CreateQueued(admitted, &input))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM discord_input_provenance`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM thread_inputs`).Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec(`DROP TRIGGER fail_input_audit`)
	require.NoError(t, err)
	require.NoError(t, inputs.CreateQueued(admitted, &input))
	require.NoError(t, auth.DeleteForProject(owner, "default", entry.ID))
	execution := models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true}
	require.Error(t, inputs.ClaimQueuedForTaskExecution(owner, input.ID, &execution))
	pending, err := inputs.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), input.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, pending.InputStatus)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM executions WHERE task_id=?`, task.ID).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, auth.Create(owner, entry))
	require.NoError(t, auth.BindApplicationUser(owner, "default", entry.ID, models.BootstrapUserID))
	_, err = db.Exec(`CREATE TRIGGER fail_promote_audit BEFORE INSERT ON project_audit_events WHEN NEW.action='execution.run_as' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	require.NoError(t, err)
	require.Error(t, inputs.ClaimQueuedForTaskExecution(owner, input.ID, &execution))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM discord_execution_provenance`).Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec(`DROP TRIGGER fail_promote_audit`)
	require.NoError(t, err)
	require.NoError(t, inputs.ClaimQueuedForTaskExecution(owner, input.ID, &execution))
	identities := NewRunIdentityRepo(db)
	require.NoError(t, identities.CheckExecutionGoal(ctx, execution.ID, task.ID))
	require.NoError(t, auth.DeleteForProject(owner, "default", entry.ID))
	require.Error(t, identities.CheckExecutionGoal(ctx, execution.ID, task.ID))
	require.Error(t, NewExecutionRepo(db).MarkRunning(ctx, execution.ID))
}
