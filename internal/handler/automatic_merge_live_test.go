package handler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAutomaticMergeBroadcast(t *testing.T) {
	for _, scenario := range []string{"completion", "goal", "conflict"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := targetOwnerContext(t)
			tc := NewStoreTestContext(t)
			h := tc.handler
			h.broadcaster = events.NewBroadcaster()
			ws := service.NewWorktreeService(h.taskRepo, h.projectRepo, h.settingsRepo)
			h.SetWorktreeService(ws)
			repo := createHandlerTestGitRepo(t)
			project := &models.Project{Name: "Automatic merge", RepoPath: repo}
			require.NoError(t, h.projectSvc.Create(ctx, project))
			goal := scenario == "goal"
			if goal {
				require.NoError(t, h.settingsRepo.Set(ctx, "worktree_cleanup", "never"))
			}
			task := &models.Task{ProjectID: project.ID, Title: "Auto merge", Prompt: "p", Category: models.CategoryActive, Status: models.StatusPending, AutoMerge: !goal, AutoMergeOnGoalAchieved: goal, MergeTargetBranch: "main"}
			require.NoError(t, h.taskRepo.Create(ctx, task))
			wt, branch, err := ws.SetupWorktree(ctx, task, repo)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(wt, "README.md"), []byte("task edit\n"), 0644))
			require.NoError(t, service.CommitWorktreeChanges(wt, "Task edit"))
			if scenario == "conflict" {
				require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("target edit\n"), 0644))
				runGit(t, repo, "commit", "-am", "Target edit")
			}
			status := models.StatusRunning
			if goal {
				status = models.StatusCompleted
			}
			require.NoError(t, h.taskRepo.UpdateStatus(ctx, task.ID, status))
			task, err = h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			peer, err := h.broadcaster.SubscribeProject(project.ID)
			require.NoError(t, err)
			defer h.broadcaster.Unsubscribe(peer)
			if goal {
				goals := service.NewTaskGoalService(tc.stores.TaskGoals, h.taskRepo, nil)
				ws.SetTaskGoalService(goals)
				goals.SetGoalAchievedHandler(ws.AutoMergeOnGoalAchieved)
				g, err := goals.SetGoal(ctx, task.ID, "merge on achievement", service.GoalOptions{})
				require.NoError(t, err)
				_, err = goals.MarkAchieved(ctx, task.ID, g.GoalID, "verified")
				require.NoError(t, err)
				ws.ReconcileGoalAutoMerge(ctx, task.ID)
			} else {
				execution := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: task.Prompt}
				require.NoError(t, h.execRepo.Create(ctx, execution))
				err = ws.FinalizeGit(ctx, task.ID, execution, nil)
				if scenario == "conflict" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}
			stored, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			if scenario == "conflict" {
				require.NotEqual(t, models.MergeStatusMerged, stored.MergeStatus)
				require.Empty(t, peer)
				return
			}
			require.Equal(t, models.MergeStatusMerged, stored.MergeStatus)
			require.Len(t, peer, 1)
			event := <-peer
			require.Equal(t, events.TaskMerged, event.Type)
			require.Equal(t, task.ID, event.TaskID)
			require.Equal(t, project.ID, event.ProjectID)
			require.NotNil(t, event.Merge)
			require.NotEmpty(t, event.Merge.ConfirmationKey)
			require.Positive(t, event.Merge.MergeRevision)
			require.Equal(t, "merge", event.Merge.Method)
			require.Equal(t, "main", event.Merge.TargetBranch)
			payload, err := json.Marshal(event.Merge)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(payload, &fields))
			// Completion-triggered merges broadcast before terminal status and cleanup.
			require.Equal(t, true, fields["has_worktree"])
			require.Equal(t, branch, event.Merge.WorktreeBranch)
		})
	}
}
