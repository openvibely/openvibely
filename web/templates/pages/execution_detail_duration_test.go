package pages

import (
	"bytes"
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

func TestExecutionDetailShowsReadableDurationAndCompletion(t *testing.T) {
	started := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	completed := started.Add(183245 * time.Millisecond)
	exec := &models.Execution{
		ID:          "exec-duration",
		TaskID:      "task-duration",
		Status:      models.ExecCompleted,
		StartedAt:   started,
		CompletedAt: &completed,
		DurationMs:  183245,
	}

	var buf bytes.Buffer
	if err := ExecutionDetail(nil, exec, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render execution detail: %v", err)
	}
	html := buf.String()

	duration := regexp.MustCompile(`Duration:</span> <span class="ml-2">([^<]*)</span>`).FindStringSubmatch(html)
	if duration == nil {
		t.Fatalf("Duration cell not found in rendered HTML: %s", html)
	}
	if duration[1] != "3m 3s" {
		t.Fatalf("Duration cell = %q, want %q", duration[1], "3m 3s")
	}

	completedCell := regexp.MustCompile(`Completed:</span> <span class="ml-2">([^<]*)</span>`).FindStringSubmatch(html)
	if completedCell == nil {
		t.Fatalf("Completed cell not found in rendered HTML: %s", html)
	}
	if want := completed.Local().Format("2006-01-02 15:04:05"); completedCell[1] != want {
		t.Fatalf("Completed cell = %q, want %q", completedCell[1], want)
	}
}

func TestExecutionDetailShowsInProgressForRunningExecution(t *testing.T) {
	exec := &models.Execution{
		ID:        "exec-running",
		TaskID:    "task-running",
		Status:    models.ExecRunning,
		StartedAt: time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC),
	}

	var buf bytes.Buffer
	if err := ExecutionDetail(nil, exec, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render execution detail: %v", err)
	}
	html := buf.String()

	duration := regexp.MustCompile(`Duration:</span> <span class="ml-2">([^<]*)</span>`).FindStringSubmatch(html)
	if duration == nil {
		t.Fatalf("Duration cell not found in rendered HTML: %s", html)
	}
	if duration[1] != "In progress" {
		t.Fatalf("Duration cell = %q, want %q", duration[1], "In progress")
	}
}
