package taskstate

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestOpenPullRequestState(t *testing.T) {
	for _, tc := range []struct {
		name string
		task models.Task
		want string
	}{
		{"open", models.Task{Status: models.StatusCompleted, HasOpenPullRequest: true}, "pr-open"},
		{"goal achieved", models.Task{Status: models.StatusCompleted, GoalMet: true, HasOpenPullRequest: true}, "pr-open"},
		{"no open PR", models.Task{Status: models.StatusCompleted}, "completed"},
		{"running", models.Task{Status: models.StatusRunning, HasOpenPullRequest: true}, "running"},
		{"failed", models.Task{Status: models.StatusFailed, HasOpenPullRequest: true}, "failed"},
		{"merged", models.Task{Status: models.StatusCompleted, MergeStatus: models.MergeStatusMerged, HasOpenPullRequest: true}, "merged"},
		{"conflict", models.Task{Status: models.StatusCompleted, MergeStatus: models.MergeStatusConflict, HasOpenPullRequest: true}, "merge-conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Display(tc.task).Key; got != tc.want {
				t.Fatalf("state = %q, want %q", got, tc.want)
			}
		})
	}
	var out bytes.Buffer
	if err := Icon(models.Task{Status: models.StatusCompleted, HasOpenPullRequest: true}).Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`data-task-state="pr-open"`, `aria-label="Task state: Pull request open"`, `text-success`, `<svg`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s in %s", want, out.String())
		}
	}
}

func TestSwarmParentIcon(t *testing.T) {
	parent := models.Task{SwarmRole: models.SwarmRoleParent, Status: models.StatusBlocked, Category: models.CategoryActive}
	waiting := models.Task{SwarmRole: models.SwarmRoleReviewer, Status: models.StatusBlocked}
	queued := models.Task{Status: models.StatusRunning, WorkerCapacityQueued: true}
	for _, role := range []models.SwarmRole{models.SwarmRolePlanner, models.SwarmRoleWorker, models.SwarmRoleReviewer, models.SwarmRoleMerger} {
		parent.SwarmChildren = []models.Task{waiting, queued, {SwarmRole: role, Status: models.StatusRunning}, waiting}
		if got := Display(parent); got != Display(models.Task{Status: models.StatusRunning}) {
			t.Errorf("running %s: %+v", role, got)
		}
	}
	for _, tc := range []struct {
		child models.Task
		want  string
	}{
		{waiting, "blocked"},
		{queued, "queued"},
		{models.Task{Status: models.StatusPending}, "queued"},
		{models.Task{Status: models.StatusQueued}, "queued"},
	} {
		parent.SwarmChildren = []models.Task{tc.child, waiting}
		if got := Display(parent).Key; got != tc.want {
			t.Errorf("%s child: got %s, want %s", tc.child.Status, got, tc.want)
		}
	}
	parent.Category, parent.SwarmStatus, parent.SwarmChildren = models.CategoryBacklog, "planning", nil
	if got := Display(parent).Key; got != "pending" {
		t.Errorf("unstarted swarm: %s", got)
	}
	for _, task := range []models.Task{
		{Status: models.StatusCompleted}, {Status: models.StatusCancelled}, {Status: models.StatusFailed},
		{Status: models.StatusCompleted, GoalMet: true}, {Status: models.StatusCompleted, HasOpenPullRequest: true},
		{Status: models.StatusCompleted, MergeStatus: models.MergeStatusMerged},
		{Status: models.StatusFailed, MergeStatus: models.MergeStatusConflict},
		{Status: models.StatusFailed, MergeStatus: models.MergeStatusFailed},
	} {
		want := Display(task)
		task.SwarmRole = models.SwarmRoleParent
		task.SwarmChildren = []models.Task{{Status: models.StatusRunning}}
		if got := Display(task); got != want {
			t.Errorf("terminal swarm: got %+v, want %+v", got, want)
		}
	}
}
