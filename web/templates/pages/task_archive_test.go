package pages

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/taskstate"
)

func TestTaskArchiveSeparatesTrashAndLinksToThread(t *testing.T) {
	now := time.Now()
	project := &models.Project{ID: "project&a"}
	tasks := []models.Task{
		{ID: "current", Title: "Current"},
		{ID: "archived", Title: "<unsafe>", ArchivedAt: &now, Status: models.StatusCompleted, MergeStatus: models.MergeStatusPending},
		{ID: "both", Title: "From archive", ArchivedAt: &now, TrashedAt: &now},
		{ID: "deleted", Title: "From board", TrashedAt: &now, Category: models.CategoryScheduled},
	}
	for _, test := range []struct {
		trash      bool
		want, omit []string
	}{
		{false, []string{`href="/tasks/archived?from=archive&amp;project_id=project%26a"`, `&lt;unsafe&gt;`, `data-state="Unmerged"`, `data-filters popovertarget=`, `hx-post="/tasks/archive/trash"`}, []string{`data-id="both"`, `data-id="deleted"`, `<unsafe>`}},
		{true, []string{`href="/tasks/both?from=trash&amp;project_id=project%26a"`, `data-state="Archive"`, `data-state="Scheduled"`, `data-trashed-at="` + now.UTC().Format(time.RFC3339Nano) + `"`, `data-confirm-purge`, `hx-post="/tasks/archive/purge"`}, []string{`data-id="archived"`, `data-filters popovertarget=`}},
	} {
		var buf bytes.Buffer
		if err := TaskArchiveContent(project, tasks, test.trash).Render(context.Background(), &buf); err != nil {
			t.Fatal(err)
		}
		active, inactive, ok := strings.Cut(buf.String(), "<template data-other-view")
		if !ok || !strings.Contains(inactive, `data-task-archive=`) {
			t.Fatal("missing preloaded alternate tab")
		}
		for _, s := range append(test.want, `data-check="all"`, `hx-post="/tasks/archive/restore"`, `Archive <span>1</span>`, `Trash <span>2</span>`) {
			if !strings.Contains(active, s) {
				t.Errorf("trash=%v missing %q", test.trash, s)
			}
		}
		for _, s := range append(test.omit, `data-id="current"`) {
			if strings.Contains(active, s) {
				t.Errorf("trash=%v unexpected %q", test.trash, s)
			}
		}
	}
}

func TestArchiveRetentionLabels(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		elapsed time.Duration
		label   string
	}{
		{0, "14 days"}, {24 * time.Hour, "13 days"}, {13 * 24 * time.Hour, "1 day"}, {14 * 24 * time.Hour, "Due now"},
	} {
		start := now.Add(-test.elapsed)
		deadline, label := archiveTime(models.Task{TrashedAt: &start}, now)
		if !deadline.Equal(start.Add(14*24*time.Hour)) || label != test.label {
			t.Errorf("elapsed %s: %s, %s", test.elapsed, deadline, label)
		}
	}
}

func TestTaskArchiveCardAndListActions(t *testing.T) {
	var buf bytes.Buffer
	task := models.Task{ID: "task1", ProjectID: "owner", Category: models.CategoryBacklog}
	if err := components.TaskCard(task, "scope", "backlog", nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`hx-post="/tasks/task1/pin"`, `hx-post="/tasks/task1/archive"`, `aria-label="Delete task"`, `hx-delete="/tasks/task1"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("card missing %s", want)
		}
	}
	buf.Reset()
	task.Pinned = true
	if err := taskstate.ListMenu(task).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `hx-post="/tasks/task1/unpin"`) {
		t.Errorf("missing unpin: %s", buf.String())
	}
	buf.Reset()
	now := time.Now()
	task.ArchivedAt = &now
	if err := taskstate.ListMenu(task).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), `data-task-pin`) || !strings.Contains(buf.String(), `hx-post="/tasks/task1/restore"`) {
		t.Errorf("unexpected archive actions: %s", buf.String())
	}
}
