package pages

import (
	"bytes"
	"context"
	"regexp"
	"strings"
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

func TestExecutionDetailUnknownDurationAfterRestart(t *testing.T) {
	started := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		elapsed time.Duration
		message string
	}{
		{5 * time.Minute, "Recovered interrupted task-thread execution after restart"},
		{8 * time.Hour, "Earlier error"},
	} {
		t.Run(tc.elapsed.String(), func(t *testing.T) {
			completed := started.Add(tc.elapsed)
			exec := &models.Execution{Status: models.ExecFailed, StartedAt: started, CompletedAt: &completed, ErrorMessage: tc.message}
			var buf bytes.Buffer
			if err := ExecutionDetail(nil, exec, nil).Render(context.Background(), &buf); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`Duration:</span> <span class="ml-2">—</span>`, `>Failed</span>`, started.Local().Format(time.DateTime), completed.Local().Format(time.DateTime)} {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("execution detail missing %q", want)
				}
			}
		})
	}
}

func TestExecutionDurationText(t *testing.T) {
	started := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	later := started.Add(5 * time.Minute)
	for _, tc := range []struct {
		exec models.Execution
		want string
	}{
		{models.Execution{Status: models.ExecFailed, StartedAt: started, CompletedAt: &later, DurationMs: 850}, "850ms"},
		{models.Execution{Status: models.ExecFailed, StartedAt: started, CompletedAt: &started}, "0ms"},
		{models.Execution{Status: models.ExecCancelled, StartedAt: started, CompletedAt: &later}, "—"},
		{models.Execution{Status: models.ExecQueued}, "In progress"},
	} {
		if got := executionDurationText(&tc.exec); got != tc.want {
			t.Errorf("%s duration = %q, want %q", tc.exec.Status, got, tc.want)
		}
	}
}
