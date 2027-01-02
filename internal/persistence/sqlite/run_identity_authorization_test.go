package sqlite

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestBindTaskRechecksRequiredRoleTransactionally(t *testing.T) {
	for _, kind := range []string{"ordinary", "merge", "goal-merge", "webhook", "automation"} {
		t.Run(kind, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := t.Context()
			owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
			task := createThreadInputTask(t, owner, db, "default")
			_, err := db.Exec(`INSERT INTO users(id,username) VALUES('runner','runner'); INSERT INTO org_memberships VALUES('default','runner','member'); INSERT INTO project_members VALUES('default','runner','viewer')`)
			require.NoError(t, err)
			switch kind {
			case "merge":
				_, err = db.Exec(`UPDATE tasks SET auto_merge=1 WHERE id=?`, task.ID)
			case "goal-merge":
				_, err = db.Exec(`UPDATE tasks SET auto_merge_on_goal_achieved=1 WHERE id=?`, task.ID)
			case "webhook":
				_, err = db.Exec(`UPDATE tasks SET created_via=? WHERE id=?`, models.TaskOriginWebhook, task.ID)
			case "automation":
				_, err = db.Exec(`UPDATE tasks SET created_via=? WHERE id=?`, persistence.AutomationCompilerTaskCreatedVia("automation", "node"), task.ID)
			}
			require.NoError(t, err)
			identities := NewRunIdentityRepo(db)
			require.NoError(t, identities.BindTask(owner, task.ID))
			actor := models.WithPrincipal(ctx, models.Principal{UserID: "runner", Role: "owner"})
			var before int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM project_audit_events WHERE target_id=? AND action='task.run_as'`, task.ID).Scan(&before))
			moves := []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}}
			admissions, err := NewTaskRepo(db, nil).MoveTasksToActiveLane(actor, task.ProjectID, moves, models.StatusPending)
			require.ErrorContains(t, err, "task not found in project")
			require.Empty(t, admissions)
			require.ErrorIs(t, identities.BindTask(actor, task.ID), persistence.ErrProjectDenied)
			saved, err := identities.TaskUser(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.BootstrapUserID, saved)
			var after int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM project_audit_events WHERE target_id=? AND action='task.run_as'`, task.ID).Scan(&after))
			require.Equal(t, before, after)
			access := NewProjectAccessRepo(db)
			require.NoError(t, access.SetMember(ctx, models.BootstrapUserID, "default", "runner", "editor"))
			require.NoError(t, identities.BindTask(actor, task.ID))
			require.NoError(t, identities.RequireGitTask(actor, task.ID, ""))
			saved, err = identities.TaskUser(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, "runner", saved)
			require.NoError(t, access.SetMember(ctx, models.BootstrapUserID, "default", "runner", ""))
			require.ErrorIs(t, identities.BindTask(actor, task.ID), persistence.ErrProjectDenied)
		})
	}
}

func TestTaskRunRolesAcrossActiveLaneAndSchedule(t *testing.T) {
	for _, role := range []string{"viewer", "editor", "maintainer", "owner"} {
		for _, action := range []string{models.GitCreatePR, models.GitMerge} {
			t.Run(role+"/"+action, func(t *testing.T) {
				db := testutil.NewTestDB(t)
				ctx := t.Context()
				owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
				actor := owner
				user := models.BootstrapUserID
				access := NewProjectAccessRepo(db)
				if role != "owner" {
					user = "runner"
					_, err := db.Exec(`INSERT INTO users(id,username) VALUES('runner','runner'); INSERT INTO org_memberships VALUES('default','runner','member')`)
					require.NoError(t, err)
					actor = models.WithPrincipal(ctx, models.Principal{UserID: user})
					require.NoError(t, access.SetMember(ctx, models.BootstrapUserID, "default", user, "editor"))
				}
				tasks := NewTaskRepo(db, nil)
				now := time.Now().UTC().Truncate(time.Second)
				scheduled := models.Task{ProjectID: "default", Title: "Scheduled", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2, GitAutoAction: action, GitAutoTrigger: models.GitCompletion, CreatedVia: persistence.AutomationCompilerTaskCreatedVia("example", "step")}
				require.NoError(t, tasks.Create(owner, &scheduled))
				schedule := models.Schedule{TaskID: scheduled.ID, RunAt: now.Add(-time.Minute), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
				require.NoError(t, NewScheduleRepo(db).Create(actor, &schedule))
				manual := models.Task{ProjectID: "default", Title: "Manual", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2, GitAutoAction: action, GitAutoTrigger: models.GitCompletion}
				require.NoError(t, tasks.Create(owner, &manual))
				future := models.Schedule{TaskID: manual.ID, RunAt: now.Add(time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
				require.NoError(t, NewScheduleRepo(db).Create(owner, &future))
				task := models.Task{ProjectID: "default", Title: "Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, GitAutoAction: action, GitAutoTrigger: models.GitCompletion, CreatedVia: models.TaskOriginWebhook}
				require.NoError(t, tasks.Create(owner, &task))
				if role != "owner" {
					require.NoError(t, access.SetMember(ctx, models.BootstrapUserID, "default", user, role))
				}
				moved, moveErr := tasks.MoveTasksToActiveLane(actor, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}}, models.StatusRunning)
				admission, runErr := tasks.ReserveScheduledRun(actor, manual.ID)
				saved, err := NewRunIdentityRepo(db).ScheduleUser(ctx, future.ID)
				require.NoError(t, err)
				require.Equal(t, models.BootstrapUserID, saved)
				claimed, claimErr := tasks.AdmitScheduledCalendarOccurrence(actor, schedule, now, schedule.ComputeNextRun(now))
				if role == "viewer" {
					require.ErrorIs(t, runErr, persistence.ErrProjectDenied)
					require.Nil(t, admission)
					require.Error(t, moveErr)
					require.Empty(t, moved)
					require.ErrorIs(t, claimErr, persistence.ErrProjectDenied)
					require.False(t, claimed)
					return
				}
				require.NoError(t, runErr)
				require.NotNil(t, admission)
				require.NoError(t, moveErr)
				require.Len(t, moved, 1)
				require.NoError(t, claimErr)
				require.True(t, claimed)
				for _, id := range []string{task.ID, scheduled.ID, manual.ID} {
					var executor string
					require.NoError(t, db.QueryRow(`SELECT r.user_id FROM execution_run_identities r JOIN executions e ON e.id=r.execution_id WHERE e.task_id=?`, id).Scan(&executor))
					require.Equal(t, user, executor)
				}
			})
		}
	}
}
