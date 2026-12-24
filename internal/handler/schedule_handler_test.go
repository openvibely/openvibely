package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

// futureScheduleFormTime returns an unambiguous future local time for forms
// that omit the UTC offset. Adding an hour can land in the repeated DST hour
// and parse back as a time in the past.
func futureScheduleFormTime() time.Time {
	tomorrow := time.Now().In(time.Local).AddDate(0, 0, 1)
	return time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 12, 0, 0, 0, time.Local)
}

// ---- CreateSchedule ----

func TestParseScheduleForm_ValidatesIntervalBeforeDate(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{
		"run_at":          {"not-a-date"},
		"repeat_interval": {"366"},
	}.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)

	_, err := parseScheduleForm(e.NewContext(req, httptest.NewRecorder()), models.RepeatDaily)
	httpErr, ok := err.(*echo.HTTPError)
	if !ok {
		t.Fatalf("expected interval HTTP error before date error, got %T: %v", err, err)
	}
	if httpErr.Code != http.StatusBadRequest || httpErr.Message != "repeat interval must be between 1 and 365" {
		t.Fatalf("unexpected interval error: %#v", httpErr)
	}
}

func assertSchedulesTaskDetailFragment(t *testing.T, body string) {
	t.Helper()
	if !strings.Contains(body, `id="task-detail-content"`) {
		t.Fatal("expected task-detail-content in HTMX response")
	}
	if !strings.Contains(body, `data-initial-tab="schedules"`) || !strings.Contains(body, `aria-controls="tab-schedules"`) {
		t.Fatal("expected schedules inspector tab to be selected in HTMX response")
	}
}

func TestCreateSchedule_InvalidDate(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()

	rec := tc.HTMX().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {"not-a-date"},
		"repeat_type":     {"once"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid date, got %d", rec.Code)
	}
}

func TestCreateSchedule_RejectsOversizedIntervalWithoutPersistence(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()

	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {futureScheduleFormTime().Format("2006-01-02T15:04")},
		"repeat_type":     {"seconds"},
		"repeat_interval": {"366"},
	}).Execute()

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized interval, got %d body=%s", rec.Code, rec.Body.String())
	}
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 0 {
		t.Fatalf("expected oversized schedule not to be persisted, got %d schedules", len(schedules))
	}
}

func TestScheduleMutationRoutesRejectForeignProjectContext(t *testing.T) {
	validScheduleForm := func(runAt time.Time) url.Values {
		return url.Values{
			"run_at":          {runAt.Format("2006-01-02T15:04")},
			"repeat_type":     {"daily"},
			"repeat_interval": {"1"},
		}
	}

	scheduleUnchanged := func(t *testing.T, got, want *models.Schedule) {
		t.Helper()
		if got == nil {
			t.Fatal("expected schedule to remain present")
		}
		if got.TaskID != want.TaskID || !got.RunAt.Equal(want.RunAt) || got.RepeatType != want.RepeatType || got.RepeatInterval != want.RepeatInterval || got.Enabled != want.Enabled || got.ClearContextOnStart != want.ClearContextOnStart {
			t.Fatalf("schedule changed unexpectedly: got=%+v want=%+v", got, want)
		}
		if (got.NextRun == nil) != (want.NextRun == nil) {
			t.Fatalf("next_run changed unexpectedly: got=%v want=%v", got.NextRun, want.NextRun)
		}
		if got.NextRun != nil && !got.NextRun.Equal(*want.NextRun) {
			t.Fatalf("next_run changed unexpectedly: got=%v want=%v", got.NextRun, want.NextRun)
		}
	}

	t.Run("create without agent assignment field", func(t *testing.T) {
		tc := NewStoreTestContext(t)
		projectA := tc.CreateProject().WithName("Project A").Build()
		projectB := tc.CreateProject().WithName("Project B").Build()
		task := tc.CreateTask(projectA.ID).Build()

		rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule?project_id=" + projectB.ID).WithForm(validScheduleForm(time.Now().Add(time.Hour))).Execute()
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d body=%s", rec.Code, rec.Body.String())
		}
		schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(schedules) != 0 {
			t.Fatalf("foreign create persisted %d schedules", len(schedules))
		}
	})

	for _, method := range []string{http.MethodPut, http.MethodPost} {
		t.Run("update "+method, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			projectA := tc.CreateProject().WithName("Project A").Build()
			projectB := tc.CreateProject().WithName("Project B").Build()
			task := tc.CreateTask(projectA.ID).Build()
			originalRunAt := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
			schedule := tc.CreateSchedule(task.ID).WithRunAt(originalRunAt).WithRepeatType(models.RepeatOnce).Build()
			before, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
			if err != nil {
				t.Fatal(err)
			}

			path := "/schedules/" + schedule.ID + "?project_id=" + projectB.ID
			var rec *httptest.ResponseRecorder
			if method == http.MethodPut {
				rec = tc.HTTP().Put(path).WithForm(validScheduleForm(time.Now().Add(3 * time.Hour))).Execute()
			} else {
				rec = tc.HTTP().Post(path).WithForm(validScheduleForm(time.Now().Add(3 * time.Hour))).Execute()
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d body=%s", rec.Code, rec.Body.String())
			}
			after, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
			if err != nil {
				t.Fatal(err)
			}
			scheduleUnchanged(t, after, before)
		})
	}

	for _, endpoint := range []struct {
		name               string
		path               func(string, string) string
		useSelectedProject bool
	}{
		{name: "browser toggle", path: func(scheduleID, projectID string) string {
			return "/schedules/" + scheduleID + "/toggle?project_id=" + projectID
		}},
		{name: "api toggle query", path: func(scheduleID, projectID string) string {
			return "/api/schedules/" + scheduleID + "/toggle?project_id=" + projectID
		}},
		{name: "api toggle selected project", useSelectedProject: true, path: func(scheduleID, projectID string) string {
			return "/api/schedules/" + scheduleID + "/toggle"
		}},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			projectA := tc.CreateProject().WithName("Project A").Build()
			projectB := tc.CreateProject().WithName("Project B").Build()
			task := tc.CreateTask(projectA.ID).Build()
			schedule := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()
			if endpoint.useSelectedProject {
				if err := tc.settingsRepo.Set(context.Background(), uiPreferenceSelectedProjectIDKey, projectB.ID); err != nil {
					t.Fatal(err)
				}
			}
			before, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
			if err != nil {
				t.Fatal(err)
			}

			rec := tc.HTTP().Post(endpoint.path(schedule.ID, projectB.ID)).Execute()
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d body=%s", rec.Code, rec.Body.String())
			}
			after, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
			if err != nil {
				t.Fatal(err)
			}
			scheduleUnchanged(t, after, before)
		})
	}

	t.Run("delete", func(t *testing.T) {
		tc := NewStoreTestContext(t)
		projectA := tc.CreateProject().WithName("Project A").Build()
		projectB := tc.CreateProject().WithName("Project B").Build()
		task := tc.CreateTask(projectA.ID).Build()
		schedule := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()
		before, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
		if err != nil {
			t.Fatal(err)
		}

		rec := tc.HTTP().Delete("/schedules/" + schedule.ID + "?project_id=" + projectB.ID).Execute()
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d body=%s", rec.Code, rec.Body.String())
		}
		after, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
		if err != nil {
			t.Fatal(err)
		}
		scheduleUnchanged(t, after, before)
	})

	t.Run("reschedule", func(t *testing.T) {
		tc := NewStoreTestContext(t)
		projectA := tc.CreateProject().WithName("Project A").Build()
		projectB := tc.CreateProject().WithName("Project B").Build()
		task := tc.CreateTask(projectA.ID).Build()
		originalRunAt := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
		schedule := tc.CreateSchedule(task.ID).WithRunAt(originalRunAt).WithRepeatType(models.RepeatDaily).Build()
		before, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
		if err != nil {
			t.Fatal(err)
		}

		rec := tc.HTMX().Patch("/schedules/" + schedule.ID + "/reschedule?project_id=" + projectB.ID).WithForm(url.Values{
			"new_date": {time.Now().AddDate(0, 0, 2).Format("2006-01-02")},
			"hour":     {"10"},
		}).Execute()
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d body=%s", rec.Code, rec.Body.String())
		}
		after, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
		if err != nil {
			t.Fatal(err)
		}
		scheduleUnchanged(t, after, before)
	})
}

func TestCreateAndUpdateSchedule_NativeRedirectParity(t *testing.T) {
	for _, tcse := range []struct {
		name            string
		operation       string
		explicitProject bool
	}{
		{name: "create explicit project", operation: "create", explicitProject: true},
		{name: "update explicit project", operation: "update", explicitProject: true},
		{name: "create inferred project", operation: "create"},
		{name: "update inferred project", operation: "update"},
	} {
		t.Run(tcse.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			task := tc.CreateTask(project.ID).Build()
			runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
			form := url.Values{
				"run_at":          {runAt},
				"repeat_type":     {"once"},
				"repeat_interval": {"1"},
			}
			projectQuery := ""
			if tcse.explicitProject {
				projectQuery = "?project_id=" + project.ID
			}

			var rec *httptest.ResponseRecorder
			if tcse.operation == "create" {
				rec = tc.HTTP().Post("/tasks/" + task.ID + "/schedule" + projectQuery).WithForm(form).Execute()
			} else {
				schedule := tc.CreateSchedule(task.ID).Build()
				rec = tc.HTTP().Put("/schedules/" + schedule.ID + projectQuery).WithForm(form).Execute()
			}

			if rec.Code != http.StatusSeeOther {
				t.Fatalf("expected 303 redirect, got %d body=%s", rec.Code, rec.Body.String())
			}
			wantLocation := "/tasks/" + task.ID + "?tab=schedules&project_id=" + project.ID
			if location := rec.Header().Get("Location"); location != wantLocation {
				t.Fatalf("redirect location = %q, want %q", location, wantLocation)
			}
		})
	}
}

func TestCreateSchedule_Success_Redirect(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_type":     {"once"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d", rec.Code)
	}

	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list schedules: %v", err)
	}
	if len(schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(schedules))
	}
	if !schedules[0].Enabled {
		t.Fatal("new schedules must default Enabled to true")
	}
	if schedules[0].RepeatInterval != 1 {
		t.Fatalf("new schedules must default repeat interval to 1, got %d", schedules[0].RepeatInterval)
	}
	if !schedules[0].ClearContextOnStart {
		t.Fatal("new schedules must default ClearContextOnStart to true")
	}
	if schedules[0].NextRun == nil || !schedules[0].NextRun.Equal(schedules[0].RunAt) {
		t.Fatalf("new schedules must start NextRun at RunAt, run_at=%v next_run=%v", schedules[0].RunAt, schedules[0].NextRun)
	}
}

func TestCreateSchedule_OneTimeResetsCompletedScheduledTask(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).
		WithCategory(models.CategoryScheduled).
		WithStatus(models.StatusCompleted).
		Build()

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_type":     {"once"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d body=%s", rec.Code, rec.Body.String())
	}
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list schedules: %v", err)
	}
	if len(schedules) != 1 {
		t.Fatalf("expected one persisted schedule, got %d", len(schedules))
	}
	if schedules[0].RepeatType != models.RepeatOnce || schedules[0].NextRun == nil {
		t.Fatalf("expected runnable one-time schedule, got repeat=%s next_run=%v", schedules[0].RepeatType, schedules[0].NextRun)
	}
	stored, err := tc.taskRepo.GetByID(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Category != models.CategoryScheduled {
		t.Fatalf("category = %s, want %s", stored.Category, models.CategoryScheduled)
	}
	if stored.Status != models.StatusPending {
		t.Fatalf("status = %s, want %s", stored.Status, models.StatusPending)
	}
}

func TestCreateSchedule_HTMX_Success(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTMX().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTMX create, got %d body=%s", rec.Code, rec.Body.String())
	}
	assertSchedulesTaskDetailFragment(t, rec.Body.String())
}

func TestCreateSchedule_HTMX_UsesMainTaskDetailExecutionOrdering(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	project := tc.CreateProject().Build()
	agent := tc.CreateLLMConfig().Build()
	task := tc.CreateTask(project.ID).
		WithStatus(models.StatusCompleted).
		WithCategory(models.CategoryCompleted).
		Build()

	older := tc.CreateExecution(task.ID, agent.ID).WithStatus(models.ExecCompleted).Build()
	if err := tc.execRepo.Complete(ctx, older.ID, models.ExecCompleted, "older output", "", 10, 1000); err != nil {
		t.Fatalf("complete older execution: %v", err)
	}
	newer := tc.CreateExecution(task.ID, agent.ID).WithStatus(models.ExecCompleted).Build()
	if err := tc.execRepo.Complete(ctx, newer.ID, models.ExecCompleted, "newer output", "", 10, 5000); err != nil {
		t.Fatalf("complete newer execution: %v", err)
	}
	baseStartedAt := time.Now().UTC().Add(-2 * time.Hour)
	if err := tc.stores.Fixtures.SetExecutionStartedAt(ctx, older.ID, baseStartedAt); err != nil {
		t.Fatalf("set older execution start: %v", err)
	}
	if err := tc.stores.Fixtures.SetExecutionStartedAt(ctx, newer.ID, baseStartedAt.Add(time.Hour)); err != nil {
		t.Fatalf("set newer execution start: %v", err)
	}

	mainRec := tc.HTMX().Get("/tasks/" + task.ID).Execute()
	if mainRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTMX task detail, got %d body=%s", mainRec.Code, mainRec.Body.String())
	}
	if !strings.Contains(mainRec.Body.String(), ">5s</span>") {
		t.Fatalf("expected main task detail to show latest execution duration; body=%s", mainRec.Body.String())
	}
	if strings.Contains(mainRec.Body.String(), ">1s</span>") {
		t.Fatalf("main task detail showed older execution duration; body=%s", mainRec.Body.String())
	}

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	scheduleRec := tc.HTMX().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}).Execute()
	if scheduleRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTMX create, got %d body=%s", scheduleRec.Code, scheduleRec.Body.String())
	}
	body := scheduleRec.Body.String()
	assertSchedulesTaskDetailFragment(t, body)
	if !strings.Contains(body, ">5s</span>") {
		t.Fatalf("expected schedule HTMX refresh to show latest execution duration like main task detail; body=%s", body)
	}
	if strings.Contains(body, ">1s</span>") {
		t.Fatalf("schedule HTMX refresh used non-chronological execution ordering; body=%s", body)
	}
}

func TestCreateSchedule_DefaultRepeatType(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule").WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_interval": {"1"},
		// omit repeat_type — should default to "once"
	}).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rec.Code)
	}

	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list schedules: %v", err)
	}
	if len(schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(schedules))
	}
	if schedules[0].RepeatType != models.RepeatOnce {
		t.Errorf("expected RepeatOnce default, got %q", schedules[0].RepeatType)
	}
}

func TestViewSchedule_UsesCompactAgentScheduleProjection(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	wired := wireTestHandler(t, db.Stores, testHandlerOptions{})
	h, e := wired.Handler, wired.Echo
	project := createProject(t, h, "Schedule Agent Projection")
	agentRepo := db.Agents
	h.SetAgentRepo(agentRepo)
	agent := &models.Agent{
		Name:                "Rich Schedule Runner",
		SystemPrompt:        strings.Repeat("schedule agent prompt ", 512),
		Model:               "sonnet",
		Tools:               []string{"Read", "Write"},
		ToolConfig:          models.AgentToolConfig{ScopedFiles: []models.ScopedFilesConfig{{Directory: "src", Permissions: []string{"read"}}}},
		Plugins:             []string{"github@marketplace"},
		MCPServers:          []models.MCPServerConfig{{Name: "playwright", Command: []string{"npx", "server"}}},
		Skills:              []models.SkillConfig{{Name: "schedule", Content: strings.Repeat("skill content ", 256)}},
		PermissionDefaults:  models.AgentPermissionDefaults{ReadAgents: true, ReadSkills: true},
		ModelDefaults:       models.AgentModelDefaults{Model: "gpt-5", MaxTokens: 8192},
		SourceRefs:          []string{"agents/schedule/SKILLS.md"},
		Scope:               models.AgentScopeGlobal,
		Enabled:             true,
		SelectableAsPrimary: true,
	}
	if err := agentRepo.Create(context.Background(), agent); err != nil {
		t.Fatalf("create rich schedule agent: %v", err)
	}

	for _, tc := range []struct {
		name string
		htmx bool
		path string
	}{
		{name: "full page", path: "/schedule?project_id=" + project.ID},
		{name: "HTMX week navigation", htmx: true, path: "/schedule?project_id=" + project.ID + "&week=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter.Reset()
			counter.SetEnabled(true)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.htmx {
				req.Header.Set("HX-Request", "true")
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			counter.SetEnabled(false)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, expected := range []string{agent.Name, "(" + agent.Model + ")", `>No Agent</option>`} {
				if !strings.Contains(body, expected) {
					t.Fatalf("schedule response missing %q", expected)
				}
			}

			if got := counter.Snapshot().AgentReads; got != 1 {
				t.Fatalf("physical agent reads = %d, want 1", got)
			}

		})
	}

	full, err := agentRepo.GetByID(context.Background(), agent.ID)
	if err != nil {
		t.Fatalf("get full schedule agent: %v", err)
	}
	if full == nil || full.SystemPrompt == "" || len(full.Tools) == 0 || len(full.ToolConfig.ScopedFiles) == 0 || len(full.Plugins) == 0 || len(full.MCPServers) == 0 || len(full.Skills) == 0 || len(full.SourceRefs) == 0 || !full.PermissionDefaults.ReadAgents || full.ModelDefaults.Model != "gpt-5" {
		t.Fatalf("full detail path lost hydrated fields: %#v", full)
	}
}

func TestCreateScheduledTaskFromScheduleUsesCompactAgentProjection(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	wired := wireTestHandler(t, db.Stores, testHandlerOptions{})
	h, e := wired.Handler, wired.Echo
	project := createProject(t, h, "Schedule Create Projection")
	agentRepo := db.Agents
	h.SetAgentRepo(agentRepo)
	agent := createScheduleTestAgent(t, agentRepo, "Schedule Create Runner", models.AgentScopeGlobal, "", true)
	agent.Model = "opus"
	if err := agentRepo.Update(context.Background(), agent); err != nil {
		t.Fatalf("update schedule create agent: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	req := httptest.NewRequest(http.MethodPost, "/tasks?project_id="+project.ID+"&from=schedule&week=2", strings.NewReader(url.Values{
		"title":           {"Schedule Create Projection Task"},
		"prompt":          {"Run the scheduled task"},
		"category":        {"scheduled"},
		"priority":        {"2"},
		"run_at":          {futureScheduleFormTime().Format("2006-01-02T15:04")},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}.Encode()))
	req.Header.Set("HX-Request", "true")
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	counter.SetEnabled(false)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), agent.Name) || !strings.Contains(rec.Body.String(), "("+agent.Model+")") {
		t.Fatalf("schedule create refresh omitted the selected Agent option: %s", rec.Body.String())
	}

	if got := counter.Snapshot().AgentReads; got != 1 {
		t.Fatalf("physical agent reads = %d, want 1", got)
	}

}

func BenchmarkScheduleAgentOptionProjectionAndContent(b *testing.B) {
	env := teststores.New(b)
	agentRepo := env.Agents
	projectRepo := env.Projects
	project := &models.Project{Name: "Schedule Benchmark Project"}
	if err := projectRepo.Create(context.Background(), project); err != nil {
		b.Fatalf("create benchmark project: %v", err)
	}
	teststores.ClearAgents(b, env.Agents)
	for i := 0; i < 1000; i++ {
		agent := &models.Agent{
			Name:                fmt.Sprintf("Schedule Agent %04d", i),
			SystemPrompt:        strings.Repeat("large schedule benchmark prompt with instructions and examples. ", 320),
			Model:               "inherit",
			Tools:               []string{"Read", "Write", "Edit", "Bash", models.AgentToolScopedFiles},
			ToolConfig:          models.AgentToolConfig{ScopedFiles: []models.ScopedFilesConfig{{Directory: "src", Permissions: []string{"read", "write"}}}},
			Plugins:             []string{"github@marketplace", "playwright@claude-plugins-official"},
			MCPServers:          []models.MCPServerConfig{{Name: "playwright", Command: []string{"npx", "-y", "@playwright/mcp"}}},
			Skills:              []models.SkillConfig{{Name: "schedule", Description: "schedule benchmark skill", Content: strings.Repeat("schedule skill instructions ", 256)}},
			PermissionDefaults:  models.AgentPermissionDefaults{ReadAgents: true, ReadSkills: true, ReadRepositoryFiles: true, UseShellOrTools: true},
			ModelDefaults:       models.AgentModelDefaults{Model: "gpt-5", Temperature: 0.3, MaxTokens: 8192},
			SourceRefs:          []string{fmt.Sprintf("agents/schedule-%04d/SKILLS.md", i)},
			Enabled:             true,
			SelectableAsPrimary: true,
		}
		if err := agentRepo.Create(context.Background(), agent); err != nil {
			b.Fatalf("create benchmark agent %d: %v", i, err)
		}
	}

	ctx := context.Background()
	renderScheduleContent := func(options []persistence.AgentScheduleOption) error {
		return pages.ScheduleContent(project, nil, 0, nil, options).Render(ctx, io.Discard)
	}

	b.Run("agent_loading", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			options, err := agentRepo.ListScheduleOptions(ctx, project.ID)
			if err != nil {
				b.Fatal(err)
			}
			if len(options) != 1000 {
				b.Fatalf("compact schedule options len = %d, want 1000", len(options))
			}
		}
	})

	b.Run("schedule_content", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			options, err := agentRepo.ListScheduleOptions(ctx, project.ID)
			if err != nil {
				b.Fatal(err)
			}
			if err := renderScheduleContent(options); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func createScheduleTestAgent(t *testing.T, repo persistence.AgentStore, name string, scope models.AgentScope, projectID string, selectable bool) *models.Agent {
	t.Helper()
	agent := &models.Agent{
		Name:                name,
		Key:                 strings.ToLower(strings.ReplaceAll(name, " ", "-")),
		SystemPrompt:        "Act as " + name,
		Model:               "inherit",
		Scope:               scope,
		ProjectID:           projectID,
		Enabled:             true,
		SelectableAsPrimary: selectable,
		GeneratedStatus:     models.AgentStatusUserEdited,
	}
	if err := repo.Create(context.Background(), agent); err != nil {
		t.Fatalf("create agent %q: %v", name, err)
	}
	return agent
}

func TestCreateSchedule_AssignsPrimaryAgent(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	agent := createScheduleTestAgent(t, agentRepo, "Schedule Runner", models.AgentScopeProject, project.ID, true)

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule?project_id=" + project.ID).WithForm(url.Values{
		"run_at":                            {runAt},
		"repeat_type":                       {"once"},
		"repeat_interval":                   {"1"},
		"schedule_agent_definition_present": {"1"},
		"agent_definition_id":               {agent.ID},
	}).Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}

	stored, err := tc.taskRepo.GetByID(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.AgentDefinitionID == nil || *stored.AgentDefinitionID != agent.ID {
		t.Fatalf("primary agent = %v, want %s", stored.AgentDefinitionID, agent.ID)
	}
}

func TestCreateSchedule_ExplicitNoAgentClearsPrimaryAgent(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	agent := createScheduleTestAgent(t, agentRepo, "Existing Runner", models.AgentScopeGlobal, "", true)
	task := tc.CreateTask(project.ID).Build()
	if err := tc.taskRepo.UpdateAgentDefinition(context.Background(), task.ID, &agent.ID); err != nil {
		t.Fatal(err)
	}

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule?project_id=" + project.ID).WithForm(url.Values{
		"run_at":                            {runAt},
		"repeat_type":                       {"once"},
		"repeat_interval":                   {"1"},
		"schedule_agent_definition_present": {"1"},
		"agent_definition_id":               {""},
	}).Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}
	stored, _ := tc.taskRepo.GetByID(context.Background(), task.ID)
	if stored.AgentDefinitionID != nil {
		t.Fatalf("expected no primary agent, got %v", *stored.AgentDefinitionID)
	}
}

func TestUpdateSchedule_PersistsAndClearsPrimaryAgentWithoutChangingModel(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	model := tc.CreateLLMConfig().Build()
	taskBuilder := tc.CreateTask(project.ID)
	taskBuilder.task.AgentID = &model.ID
	task := taskBuilder.Build()
	schedule := tc.CreateSchedule(task.ID).Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	agent := createScheduleTestAgent(t, agentRepo, "Updated Runner", models.AgentScopeProject, project.ID, true)
	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")

	for _, agentID := range []string{agent.ID, ""} {
		rec := tc.HTTP().Put("/schedules/" + schedule.ID + "?project_id=" + project.ID).WithForm(url.Values{
			"run_at":                            {runAt},
			"repeat_type":                       {"daily"},
			"repeat_interval":                   {"1"},
			"schedule_agent_definition_present": {"1"},
			"agent_definition_id":               {agentID},
		}).Execute()
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("agent %q: expected 303, got %d body=%s", agentID, rec.Code, rec.Body.String())
		}
		stored, err := tc.taskRepo.GetByID(context.Background(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.AgentID == nil || *stored.AgentID != model.ID {
			t.Fatalf("model assignment changed: got %v, want %s", stored.AgentID, model.ID)
		}
		if agentID == "" && stored.AgentDefinitionID != nil {
			t.Fatalf("expected no primary agent, got %v", *stored.AgentDefinitionID)
		}
		if agentID != "" && (stored.AgentDefinitionID == nil || *stored.AgentDefinitionID != agentID) {
			t.Fatalf("primary agent = %v, want %s", stored.AgentDefinitionID, agentID)
		}
	}
}

func TestUpdateSchedule_RejectsIneligibleAndCrossProjectAgents(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	otherProject := tc.CreateProject().WithName("Other Project").Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	ineligible := createScheduleTestAgent(t, agentRepo, "Maintenance Agent", models.AgentScopeGlobal, "", false)
	otherProjectAgent := createScheduleTestAgent(t, agentRepo, "Other Project Agent", models.AgentScopeProject, otherProject.ID, true)
	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")

	for _, agentID := range []string{ineligible.ID, otherProjectAgent.ID} {
		rec := tc.HTTP().Put("/schedules/" + schedule.ID + "?project_id=" + project.ID).WithForm(url.Values{
			"run_at":                            {runAt},
			"repeat_type":                       {"daily"},
			"repeat_interval":                   {"1"},
			"schedule_agent_definition_present": {"1"},
			"agent_definition_id":               {agentID},
		}).Execute()
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("agent %s: expected 400, got %d body=%s", agentID, rec.Code, rec.Body.String())
		}
	}
	stored, _ := tc.taskRepo.GetByID(context.Background(), task.ID)
	if stored.AgentDefinitionID != nil {
		t.Fatalf("rejected assignment must not persist, got %v", *stored.AgentDefinitionID)
	}
}

func TestViewSchedule_PrimaryAgentOptionsAreEligibleAndProjectScoped(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	otherProject := tc.CreateProject().WithName("Other Project").Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	global := createScheduleTestAgent(t, agentRepo, "Global Runner", models.AgentScopeGlobal, "", true)
	projectAgent := createScheduleTestAgent(t, agentRepo, "Project Runner", models.AgentScopeProject, project.ID, true)
	ineligible := createScheduleTestAgent(t, agentRepo, "Protected Maintenance", models.AgentScopeGlobal, "", false)
	other := createScheduleTestAgent(t, agentRepo, "Other Runner", models.AgentScopeProject, otherProject.ID, true)
	_ = global
	_ = projectAgent

	rec := tc.HTTP().Get("/schedule?project_id=" + project.ID).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`name="agent_id"`,
		`>Model</span>`,
		`name="agent_definition_id"`,
		`>Primary Agent</span>`,
		`>No Agent</option>`,
		global.Name,
		projectAgent.Name,
		`/tasks?project_id=` + project.ID + `&amp;from=schedule`,
		`action="/tasks?project_id=` + project.ID + `&amp;from=schedule"`,
		`grid grid-cols-1 gap-3 sm:grid-cols-2`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected schedule modal to contain %q", want)
		}
	}
	for _, excluded := range []string{ineligible.Name, other.Name} {
		if strings.Contains(body, excluded) {
			t.Fatalf("schedule modal exposed unavailable agent %q", excluded)
		}
	}
}

func TestViewSchedule_AutoMergeOptionRendered(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()

	rec := tc.HTTP().Get("/schedule?project_id=" + project.ID).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	modalStart := strings.Index(body, `id="new_scheduled_task_modal"`)
	if modalStart < 0 {
		t.Fatal("expected new scheduled task modal")
	}
	modal := body[modalStart:]
	for _, want := range []string{
		`name="git_auto_action"`, `value="merge"`, `value="create_pr"`,
		`name="git_auto_trigger"`, `value="goal_achieved"`, `name="merge_target_branch"`,
	} {
		if !strings.Contains(modal, want) {
			t.Fatalf("scheduled task modal missing %q", want)
		}
	}
}

func TestCreateScheduledTask_AutoMergeIntent(t *testing.T) {
	for _, tcse := range []struct {
		name                    string
		htmx                    bool
		autoMerge               bool
		autoMergeOnGoalAchieved bool
		wantStatus              int
	}{
		{name: "HTMX both enabled", htmx: true, autoMerge: true, autoMergeOnGoalAchieved: true, wantStatus: http.StatusOK},
		{name: "native goal enabled", autoMergeOnGoalAchieved: true, wantStatus: http.StatusSeeOther},
		{name: "HTMX omitted", htmx: true, wantStatus: http.StatusOK},
		{name: "native omitted", wantStatus: http.StatusSeeOther},
	} {
		t.Run(tcse.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			title := "Scheduled Auto-Merge " + tcse.name
			form := url.Values{
				"title":           {title},
				"prompt":          {"Run later"},
				"category":        {"scheduled"},
				"priority":        {"2"},
				"run_at":          {futureScheduleFormTime().Format("2006-01-02T15:04")},
				"repeat_type":     {"daily"},
				"repeat_interval": {"1"},
			}
			if tcse.autoMerge {
				form.Set("auto_merge", "on")
			}
			if tcse.autoMergeOnGoalAchieved {
				form.Set("auto_merge_on_goal_achieved", "on")
			}

			path := "/tasks?project_id=" + project.ID + "&from=schedule"
			var rec *httptest.ResponseRecorder
			if tcse.htmx {
				rec = tc.HTMX().Post(path).WithForm(form).Execute()
			} else {
				rec = tc.HTTP().Post(path).WithForm(form).Execute()
			}
			if rec.Code != tcse.wantStatus {
				t.Fatalf("expected %d, got %d body=%s", tcse.wantStatus, rec.Code, rec.Body.String())
			}

			tasks, err := tc.taskRepo.ListByProject(context.Background(), project.ID, "")
			if err != nil {
				t.Fatalf("list tasks: %v", err)
			}
			if len(tasks) != 1 {
				t.Fatalf("expected one scheduled task, got %d", len(tasks))
			}
			created := tasks[0]
			if created.AutoMerge != tcse.autoMerge {
				t.Fatalf("AutoMerge = %t, want %t", created.AutoMerge, tcse.autoMerge)
			}
			if created.AutoMergeOnGoalAchieved != tcse.autoMergeOnGoalAchieved {
				t.Fatalf("AutoMergeOnGoalAchieved = %t, want %t", created.AutoMergeOnGoalAchieved, tcse.autoMergeOnGoalAchieved)
			}

			schedules, err := tc.scheduleRepo.ListByTask(context.Background(), created.ID)
			if err != nil {
				t.Fatalf("list schedules: %v", err)
			}
			if len(schedules) != 1 {
				t.Fatalf("expected one schedule, got %d", len(schedules))
			}
			schedule := schedules[0]
			if schedule.RepeatType != models.RepeatDaily || schedule.RepeatInterval != 1 || !schedule.Enabled || !schedule.ClearContextOnStart {
				t.Fatalf("scheduled fields changed unexpectedly: %+v", schedule)
			}
			if schedule.NextRun == nil || !schedule.NextRun.Equal(schedule.RunAt) {
				t.Fatalf("scheduled task must start NextRun at RunAt, run_at=%v next_run=%v", schedule.RunAt, schedule.NextRun)
			}

			if tcse.autoMerge {
				detail := tc.HTMX().Get("/tasks/" + created.ID + "?project_id=" + project.ID).Execute()
				if detail.Code != http.StatusOK {
					t.Fatalf("expected task detail 200, got %d body=%s", detail.Code, detail.Body.String())
				}
				detailBody := detail.Body.String()
				if !strings.Contains(detailBody, `data-detail-property="git_auto_action"`) || !strings.Contains(detailBody, `data-value="merge"`) || !strings.Contains(detailBody, `data-property-label>Auto-merge</span>`) {
					t.Fatal("scheduled merge selection missing in Details")
				}
			}
		})
	}
}

func TestCreateScheduledTask_CalendarValidatesStartInSelectedTimezone(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	endpoint := "/tasks?project_id=" + project.ID + "&from=schedule"
	// The same clock reading is still ahead in UTC but already past in Tokyo.
	form := url.Values{"title": {"Calendar start"}, "prompt": {"Run later"}, "category": {"scheduled"}, "priority": {"2"},
		"run_at": {time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04")}, "timezone": {"Asia/Tokyo"}}
	for _, repeat := range []string{"once", "daily"} {
		form.Set("repeat_type", repeat)
		rec := tc.HTMX().Post(endpoint).WithForm(form).Execute()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "Run at must be in the future")
	}
	tasks, err := tc.taskRepo.ListByProject(context.Background(), project.ID, "")
	require.NoError(t, err)
	require.Empty(t, tasks)
	form.Set("timezone", "UTC")
	rec := tc.HTMX().Post(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCreateScheduledTask_NativeFormRedirectsToProjectSchedule(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")

	rec := tc.HTTP().Post("/tasks?project_id=" + project.ID + "&from=schedule").WithForm(url.Values{
		"title":           {"Native Scheduled Task"},
		"prompt":          {"Run later"},
		"category":        {"scheduled"},
		"priority":        {"2"},
		"run_at":          {runAt},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 from native schedule creation, got %d body=%s", rec.Code, rec.Body.String())
	}
	if location := rec.Header().Get("Location"); location != "/schedule?project_id="+project.ID {
		t.Fatalf("native redirect lost project scope: %q", location)
	}
	tasks, err := tc.taskRepo.ListByProject(context.Background(), project.ID, "")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("list tasks: count=%d err=%v", len(tasks), err)
	}
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), tasks[0].ID)
	if err != nil || len(schedules) != 1 {
		t.Fatalf("list schedules: count=%d err=%v", len(schedules), err)
	}
	if schedules[0].RepeatType != models.RepeatDaily {
		t.Fatalf("scheduled task repeat type = %q, want daily", schedules[0].RepeatType)
	}
	if schedules[0].RepeatInterval != 1 {
		t.Fatalf("scheduled task repeat interval = %d, want 1", schedules[0].RepeatInterval)
	}
	if !schedules[0].Enabled {
		t.Fatal("scheduled task schedule must default Enabled to true")
	}
	if !schedules[0].ClearContextOnStart {
		t.Fatal("scheduled task schedule must default ClearContextOnStart to true")
	}
	if schedules[0].NextRun == nil || !schedules[0].NextRun.Equal(schedules[0].RunAt) {
		t.Fatalf("scheduled task schedule must start NextRun at RunAt, run_at=%v next_run=%v", schedules[0].RunAt, schedules[0].NextRun)
	}
}

func TestCreateScheduledTask_PersistsPrimaryAgentAndExplicitNoAgent(t *testing.T) {
	for _, tcse := range []struct {
		name        string
		assignAgent bool
	}{
		{name: "assigned", assignAgent: true},
		{name: "no agent", assignAgent: false},
	} {
		t.Run(tcse.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			agentRepo := tc.stores.Agents
			tc.handler.agentRepo = agentRepo
			agent := createScheduleTestAgent(t, agentRepo, "Scheduled Creator", models.AgentScopeProject, project.ID, true)
			agentID := ""
			if tcse.assignAgent {
				agentID = agent.ID
			}
			runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
			rec := tc.HTMX().Post("/tasks?project_id=" + project.ID + "&from=schedule").WithForm(url.Values{
				"title":               {"Scheduled Assignment " + tcse.name},
				"prompt":              {"Run later"},
				"category":            {"scheduled"},
				"priority":            {"2"},
				"run_at":              {runAt},
				"repeat_type":         {"daily"},
				"repeat_interval":     {"1"},
				"agent_definition_id": {agentID},
			}).Execute()
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
			}
			tasks, err := tc.taskRepo.ListByProject(context.Background(), project.ID, "")
			if err != nil || len(tasks) != 1 {
				t.Fatalf("list tasks: count=%d err=%v", len(tasks), err)
			}
			if tcse.assignAgent && (tasks[0].AgentDefinitionID == nil || *tasks[0].AgentDefinitionID != agent.ID) {
				t.Fatalf("primary agent = %v, want %s", tasks[0].AgentDefinitionID, agent.ID)
			}
			if !tcse.assignAgent && tasks[0].AgentDefinitionID != nil {
				t.Fatalf("expected explicit no-agent assignment, got %v", *tasks[0].AgentDefinitionID)
			}
		})
	}
}

// ---- UpdateSchedule ----

func TestUpdateSchedule_InvalidDate(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()

	rec := tc.HTTP().Put("/schedules/" + schedule.ID).WithForm(url.Values{
		"run_at":          {"bad-date"},
		"repeat_type":     {"once"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestUpdateSchedule_RejectsOversizedIntervalWithoutPersistence(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatDaily).WithRepeatInterval(2).Build()
	originalRunAt := schedule.RunAt

	rec := tc.HTTP().Put("/schedules/" + schedule.ID).WithForm(url.Values{
		"run_at":          {futureScheduleFormTime().Format("2006-01-02T15:04")},
		"repeat_type":     {"hours"},
		"repeat_interval": {"366"},
	}).Execute()

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized interval, got %d body=%s", rec.Code, rec.Body.String())
	}
	persisted, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.RepeatInterval != 2 || persisted.RepeatType != models.RepeatDaily || !persisted.RunAt.Equal(originalRunAt) {
		t.Fatalf("oversized update changed persisted schedule: %+v", persisted)
	}
}

func TestUpdateSchedule_ClearsCancellationRequestWhenResettingScheduledTaskPending(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).
		WithCategory(models.CategoryScheduled).
		WithStatus(models.StatusCancelled).
		Build()
	schedule := tc.CreateSchedule(task.ID).Build()
	tc.handler.workerSvc.MarkCancellationRequested(task.ID)
	if !tc.handler.workerSvc.IsCancellationRequested(task.ID) {
		t.Fatal("expected test setup cancellation marker")
	}

	rec := tc.HTTP().Put("/schedules/" + schedule.ID).WithForm(url.Values{
		"run_at":          {futureScheduleFormTime().Format("2006-01-02T15:04")},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected redirect, got %d body=%s", rec.Code, rec.Body.String())
	}
	if tc.handler.workerSvc.IsCancellationRequested(task.ID) {
		t.Fatal("schedule edit pending reset should clear stale cancellation marker")
	}
	updated, err := tc.taskRepo.GetByID(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != models.StatusPending {
		t.Fatalf("status=%s, want pending", updated.Status)
	}
}

func TestUpdateSchedule_HTMX_Success(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()

	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")
	rec := tc.HTMX().Put("/schedules/" + schedule.ID).WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}).Execute()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTMX update, got %d body=%s", rec.Code, rec.Body.String())
	}
	assertSchedulesTaskDetailFragment(t, rec.Body.String())
}

func TestUpdateSchedule_WithoutAgentFieldPreservesExistingAssignment(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	protected := createScheduleTestAgent(t, agentRepo, "Protected Scheduled Maintenance", models.AgentScopeGlobal, "", false)
	task := tc.CreateTask(project.ID).Build()
	if err := tc.taskRepo.UpdateAgentDefinition(context.Background(), task.ID, &protected.ID); err != nil {
		t.Fatal(err)
	}
	schedule := tc.CreateSchedule(task.ID).Build()
	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")

	rec := tc.HTTP().Put("/schedules/" + schedule.ID + "?project_id=" + project.ID).WithForm(url.Values{
		"run_at":          {runAt},
		"repeat_type":     {"daily"},
		"repeat_interval": {"1"},
	}).Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}
	stored, _ := tc.taskRepo.GetByID(context.Background(), task.ID)
	if stored.AgentDefinitionID == nil || *stored.AgentDefinitionID != protected.ID {
		t.Fatalf("timing-only update changed protected assignment: got %v, want %s", stored.AgentDefinitionID, protected.ID)
	}
}

func TestUpdateSchedule_HTMXResponseHydratesSavedPrimaryAgent(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	agent := createScheduleTestAgent(t, agentRepo, "HTMX Scheduled Runner", models.AgentScopeProject, project.ID, true)
	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")

	rec := tc.HTMX().Put("/schedules/" + schedule.ID + "?project_id=" + project.ID).WithForm(url.Values{
		"run_at":                            {runAt},
		"repeat_type":                       {"daily"},
		"repeat_interval":                   {"1"},
		"schedule_agent_definition_present": {"1"},
		"agent_definition_id":               {agent.ID},
	}).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `value="`+agent.ID+`" selected`) {
		t.Fatalf("HTMX response did not hydrate saved primary agent %s", agent.ID)
	}
	if !strings.Contains(body, `/schedules/`+schedule.ID+`?project_id=`+project.ID) {
		t.Fatal("HTMX response lost project-scoped schedule edit URL")
	}
}

func TestUpdateSchedule_NativeFormMethodOverridePersistsPrimaryAgent(t *testing.T) {
	tc := NewStoreTestContext(t)
	tc.echo.Pre(middleware.MethodOverride())
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()
	agentRepo := tc.stores.Agents
	tc.handler.agentRepo = agentRepo
	agent := createScheduleTestAgent(t, agentRepo, "Native Scheduled Runner", models.AgentScopeProject, project.ID, true)
	runAt := futureScheduleFormTime().Format("2006-01-02T15:04")

	rec := tc.HTTP().Post("/schedules/" + schedule.ID + "?project_id=" + project.ID).WithForm(url.Values{
		"_method":                           {"PUT"},
		"run_at":                            {runAt},
		"repeat_type":                       {"daily"},
		"repeat_interval":                   {"1"},
		"schedule_agent_definition_present": {"1"},
		"agent_definition_id":               {agent.ID},
	}).Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 from native form fallback, got %d body=%s", rec.Code, rec.Body.String())
	}
	stored, _ := tc.taskRepo.GetByID(context.Background(), task.ID)
	if stored.AgentDefinitionID == nil || *stored.AgentDefinitionID != agent.ID {
		t.Fatalf("native form primary agent = %v, want %s", stored.AgentDefinitionID, agent.ID)
	}
	if location := rec.Header().Get("Location"); !strings.Contains(location, "project_id="+project.ID) || !strings.Contains(location, "tab=schedules") {
		t.Fatalf("native redirect lost project/schedule context: %q", location)
	}
}

// ---- DeleteSchedule ----

func TestDeleteSchedule_HTMX(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()

	rec := tc.HTMX().Delete("/schedules/" + schedule.ID).Execute()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTMX delete, got %d", rec.Code)
	}
}

func TestDeleteSchedule_HTMXFromScheduleRefreshesSchedulePage(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).WithTitle("Deleted schedule card").Build()
	schedule := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()

	rec := tc.HTMX().Delete("/schedules/" + schedule.ID + "?project_id=" + project.ID + "&from=schedule").Execute()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for schedule-page HTMX delete, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="schedule-content"`) || !strings.Contains(body, `id="schedule-context-menu"`) {
		t.Fatalf("expected refreshed Schedule page fragment, body=%s", body)
	}
	if strings.Contains(body, task.Title) {
		t.Fatalf("deleted schedule card still rendered in refreshed Schedule page fragment: %s", body)
	}
	stored, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
	if err != nil {
		t.Fatalf("get deleted schedule: %v", err)
	}
	if stored != nil {
		t.Fatal("expected schedule to be deleted")
	}
	if !strings.Contains(rec.Header().Get("HX-Trigger"), "Schedule deleted") {
		t.Fatalf("expected delete toast trigger, got %q", rec.Header().Get("HX-Trigger"))
	}
}

func TestDeleteSchedule_Redirect(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()

	rec := tc.HTTP().Delete("/schedules/" + schedule.ID).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for non-HTMX delete, got %d", rec.Code)
	}
}

func TestDeleteSchedule_BrowserDeletePreservesScheduledTaskCategory(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).
		WithCategory(models.CategoryScheduled).
		WithStatus(models.StatusPending).
		Build()
	schedule := tc.CreateSchedule(task.ID).Build()

	rec := tc.HTTP().Delete("/schedules/" + schedule.ID).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for non-HTMX delete, got %d", rec.Code)
	}
	stored, err := tc.taskRepo.GetByID(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Category != models.CategoryScheduled {
		t.Fatalf("browser delete changed category to %s, want %s", stored.Category, models.CategoryScheduled)
	}
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 0 {
		t.Fatalf("expected browser delete to remove schedule row, got %d", len(schedules))
	}
}

// ---- RescheduleTask ----

func TestRescheduleTask_Success_HTMX(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatDaily).Build()

	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	rec := tc.HTMX().Patch("/schedules/" + schedule.ID + "/reschedule").WithForm(url.Values{
		"new_date": {tomorrow},
		"hour":     {"10"},
	}).Execute()

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRescheduleTask_Success_Redirect(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatDaily).Build()

	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	rec := tc.HTTP().Patch("/schedules/" + schedule.ID + "/reschedule").WithForm(url.Values{
		"new_date": {tomorrow},
		"hour":     {"10"},
	}).Execute()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rec.Code)
	}
}

// ---- GetExecution ----

func TestGetExecution_NotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/executions/nonexistent").Execute()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestGetExecution_Success(t *testing.T) {
	tc := NewStoreTestContext(t)
	agent := tc.CreateLLMConfig().Build()
	project := tc.CreateProject().WithName("Execution Detail Project").Build()
	task := tc.CreateTask(project.ID).WithPrompt("same-project task prompt").Build()
	exec := tc.CreateExecution(task.ID, agent.ID).
		WithStatus(models.ExecRunning).
		WithPromptSent("same-project prompt sent").
		Build()
	if err := tc.execRepo.Complete(context.Background(), exec.ID, models.ExecCompleted, "same-project output", "", 0, 0); err != nil {
		t.Fatalf("complete execution: %v", err)
	}

	rec := tc.HTTP().Get("/executions/" + exec.ID + "?project_id=" + url.QueryEscape(project.ID)).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	tc.Assert(rec).
		Contains("same-project prompt sent").
		Contains("same-project output")
}

func TestGetExecution_RejectsForeignProjectExecution(t *testing.T) {
	tc := NewStoreTestContext(t)
	agent := tc.CreateLLMConfig().Build()
	projectA := tc.CreateProject().WithName("Execution Detail Project A").Build()
	projectB := tc.CreateProject().WithName("Execution Detail Project B").Build()
	foreignTask := tc.CreateTask(projectA.ID).
		WithTitle("foreign execution task").
		WithPrompt("foreign task prompt sentinel").
		Build()
	exec := tc.CreateExecution(foreignTask.ID, agent.ID).
		WithStatus(models.ExecRunning).
		WithPromptSent("foreign prompt sentinel").
		Build()
	if err := tc.execRepo.Complete(context.Background(), exec.ID, models.ExecFailed, "foreign output sentinel", "foreign error sentinel", 0, 0); err != nil {
		t.Fatalf("complete foreign execution: %v", err)
	}

	rec := tc.HTTP().Get("/executions/" + exec.ID + "?project_id=" + url.QueryEscape(projectB.ID)).Execute()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d body=%s", rec.Code, rec.Body.String())
	}
	tc.Assert(rec).
		NotContains("foreign task prompt sentinel").
		NotContains("foreign prompt sentinel").
		NotContains("foreign output sentinel").
		NotContains("foreign error sentinel")
}

// ---- WorkerSettings ----

func TestWorkerSettings_NonHTMX(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/workers").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	tc.Assert(rec).Contains("max_workers")
}

func TestWorkerSettings_HTMX(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTMX().Get("/workers").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

// ---- UpdateWorkerSettings ----

// ---- UpdateProjectWorkerLimit ----

func TestUpdateProjectWorkerLimit_Zero_RemovesLimit(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()

	rec := tc.HTMX().Post("/workers/projects/" + project.ID + "/limit").WithForm(url.Values{
		"max_workers": {"0"},
	}).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

// ---- GlobalWorkerStats / ProjectWorkerStats / ModelWorkerStats ----

func TestGlobalWorkerStats(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/workers/stats/global").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestProjectWorkerStats(t *testing.T) {
	tc := NewStoreTestContext(t)
	tc.CreateProject().Build()
	rec := tc.HTTP().Get("/workers/stats/projects").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestModelWorkerStats(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/workers/stats/models").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

// ---- Capacity API ----

func TestGetProjectCapacity_NotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/api/capacity/projects/nonexistent").Execute()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestGetModelCapacities(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/api/capacity/models").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestGetModelCapacity_NotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Get("/api/capacity/models/nonexistent").Execute()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// ---- ToggleScheduleEnabled ----

func TestToggleScheduleEnabled_NotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Post("/schedules/nonexistent/toggle").Execute()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestToggleScheduleEnabled_DisableAndEnable(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	future := time.Now().Add(time.Hour)
	s := tc.CreateSchedule(task.ID).WithRunAt(future).WithRepeatType("daily").Build()

	if !s.Enabled {
		t.Fatal("expected schedule to start enabled")
	}

	// Disable
	rec := tc.HTTP().Post("/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d (body: %s)", rec.Code, rec.Body.String())
	}
	got, _ := tc.scheduleRepo.GetByID(context.Background(), s.ID)
	if got.Enabled {
		t.Error("expected schedule to be disabled")
	}

	// Re-enable
	rec = tc.HTTP().Post("/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rec.Code)
	}
	got, _ = tc.scheduleRepo.GetByID(context.Background(), s.ID)
	if !got.Enabled {
		t.Error("expected schedule to be enabled")
	}
}

func TestToggleScheduleEnabled_HTMX_Returns200(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	s := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()

	rec := tc.HTMX().Post("/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 HTMX response, got %d", rec.Code)
	}
	assertSchedulesTaskDetailFragment(t, rec.Body.String())
	if !strings.Contains(rec.Body.String(), `Paused`) ||
		!strings.Contains(rec.Body.String(), `aria-label="Schedule enabled"`) {
		t.Fatalf("expected refreshed paused schedule fragment, body=%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "/schedules/"+s.ID+"/toggle?project_id="+project.ID) {
		t.Fatalf("expected project-scoped toggle URL in refreshed fragment, body=%s", rec.Body.String())
	}
	var trigger struct {
		Toast struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"openvibelyToast"`
	}
	if err := json.Unmarshal([]byte(rec.Header().Get("HX-Trigger")), &trigger); err != nil {
		t.Fatalf("expected JSON toast trigger, got %q: %v", rec.Header().Get("HX-Trigger"), err)
	}
	if trigger.Toast.Message != "Schedule paused" || trigger.Toast.Status != "success" {
		t.Fatalf("unexpected pause toast: %#v", trigger.Toast)
	}

	rec = tc.HTMX().Post("/schedules/" + s.ID + "/toggle?project_id=" + project.ID).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 HTMX resume response, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `checked aria-label="Schedule enabled"`) {
		t.Fatalf("expected refreshed enabled schedule fragment, body=%s", rec.Body.String())
	}
	trigger = struct {
		Toast struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"openvibelyToast"`
	}{}
	if err := json.Unmarshal([]byte(rec.Header().Get("HX-Trigger")), &trigger); err != nil {
		t.Fatalf("expected JSON resume toast trigger, got %q: %v", rec.Header().Get("HX-Trigger"), err)
	}
	if trigger.Toast.Message != "Schedule resumed" || trigger.Toast.Status != "success" {
		t.Fatalf("unexpected resume toast: %#v", trigger.Toast)
	}
}

func TestToggleScheduleEnabled_HTMXFromScheduleRefreshesSchedulePage(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).WithTitle("Schedule page toggle").Build()
	now := time.Now().Local()
	runAt := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	s := tc.CreateSchedule(task.ID).WithRunAt(runAt).Build()

	rec := tc.HTMX().Post("/schedules/" + s.ID + "/toggle?project_id=" + project.ID + "&from=schedule").Execute()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 schedule-page HTMX response, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="schedule-content"`) || strings.Contains(body, `id="task-detail-content"`) {
		t.Fatalf("expected Schedule page fragment instead of task detail, body=%s", body)
	}
	if !strings.Contains(body, `data-schedule-enabled="false"`) || !strings.Contains(body, "paused") {
		t.Fatalf("expected authoritative paused card state in Schedule page fragment, body=%s", body)
	}
}

func TestToggleScheduleEnabled_FiredOneTimeReturnsBadRequestWithoutMutation(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	s := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(-time.Hour)).Build()
	if err := tc.stores.Fixtures.SetScheduleRunTimes(context.Background(), s.ID, time.Now(), nil); err != nil {
		t.Fatalf("mark one-time schedule ran: %v", err)
	}
	if _, err := tc.scheduleRepo.SetEnabledForTask(context.Background(), s.ID, s.TaskID, false); err != nil {
		t.Fatalf("pause one-time schedule: %v", err)
	}

	rec := tc.HTMX().Post("/schedules/" + s.ID + "/toggle?project_id=" + project.ID).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 HTMX response with visible validation feedback, got %d body=%s", rec.Code, rec.Body.String())
	}
	assertSchedulesTaskDetailFragment(t, rec.Body.String())
	if !strings.Contains(rec.Body.String(), `aria-label="Schedule enabled"`) {
		t.Fatalf("expected fired schedule to remain resumable after rejected toggle, body=%s", rec.Body.String())
	}
	var trigger struct {
		Toast struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"openvibelyToast"`
	}
	if err := json.Unmarshal([]byte(rec.Header().Get("HX-Trigger")), &trigger); err != nil {
		t.Fatalf("expected JSON failure toast trigger, got %q: %v", rec.Header().Get("HX-Trigger"), err)
	}
	if trigger.Toast.Message != "one-time schedule has already run; supply a new time before resuming" || trigger.Toast.Status != "failed" {
		t.Fatalf("unexpected fired-schedule toast: %#v", trigger.Toast)
	}
	stored, err := tc.scheduleRepo.GetByID(context.Background(), s.ID)
	if err != nil {
		t.Fatalf("get schedule after rejected HTMX resume: %v", err)
	}
	if stored.Enabled || stored.NextRun != nil {
		t.Fatalf("rejected HTMX resume changed fired schedule: %#v", stored)
	}

	rec = tc.HTTP().Post("/schedules/" + s.ID + "/toggle?project_id=" + project.ID).Execute()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for native resume of fired one-time schedule, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "supply a new time") {
		t.Fatalf("expected actionable native time error, body=%s", rec.Body.String())
	}
}

func TestToggleScheduleEnabled_NonHTMX_RedirectContainsTaskID(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	s := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()

	rec := tc.HTTP().Post("/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	expected := "/tasks/" + task.ID + "?tab=schedules&project_id=" + project.ID
	if loc != expected {
		t.Errorf("expected redirect to %q, got %q", expected, loc)
	}
}

func TestToggleScheduleEnabled_DisabledExcludedFromListDue(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	past := time.Now().Add(-time.Hour)
	s := tc.CreateSchedule(task.ID).WithRunAt(past).Build()

	// Confirm it's due while enabled
	due, _ := tc.scheduleRepo.ListDue(context.Background(), time.Now())
	found := false
	for _, d := range due {
		if d.ID == s.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("expected schedule to be due when enabled")
	}

	// Disable via toggle
	rec := tc.HTTP().Post("/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rec.Code)
	}

	// Confirm it's no longer due
	due, _ = tc.scheduleRepo.ListDue(context.Background(), time.Now())
	for _, d := range due {
		if d.ID == s.ID {
			t.Error("expected disabled schedule to be excluded from ListDue")
		}
	}
}

func TestScheduleToggleEndpoints_StaleNextRunParity(t *testing.T) {
	endpoints := []struct {
		name       string
		path       func(string) string
		statusCode int
	}{
		{
			name:       "browser",
			path:       func(id string) string { return "/schedules/" + id + "/toggle" },
			statusCode: http.StatusSeeOther,
		},
		{
			name:       "API",
			path:       func(id string) string { return "/api/schedules/" + id + "/toggle" },
			statusCode: http.StatusOK,
		},
	}

	for _, endpoint := range endpoints {
		t.Run(endpoint.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			task := tc.CreateTask(project.ID).Build()
			stale := time.Now().Add(-25 * time.Hour)
			schedule := tc.CreateSchedule(task.ID).WithRunAt(stale).WithRepeatType("daily").Build()

			rec := tc.HTTP().Post(endpoint.path(schedule.ID)).Execute()
			if rec.Code != endpoint.statusCode {
				t.Fatalf("disable: expected %d, got %d (body: %s)", endpoint.statusCode, rec.Code, rec.Body.String())
			}
			disabled, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
			if err != nil {
				t.Fatalf("disable: get schedule: %v", err)
			}
			if disabled.Enabled {
				t.Fatal("disable: expected schedule to be disabled")
			}
			if disabled.NextRun == nil || !disabled.NextRun.Equal(stale) {
				t.Fatalf("disable: expected stale NextRun %v to be preserved, got %v", stale, disabled.NextRun)
			}

			rec = tc.HTTP().Post(endpoint.path(schedule.ID)).Execute()
			if rec.Code != endpoint.statusCode {
				t.Fatalf("re-enable: expected %d, got %d (body: %s)", endpoint.statusCode, rec.Code, rec.Body.String())
			}
			reEnabled, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
			if err != nil {
				t.Fatalf("re-enable: get schedule: %v", err)
			}
			if !reEnabled.Enabled {
				t.Fatal("re-enable: expected schedule to be enabled")
			}
			if reEnabled.NextRun == nil || !reEnabled.NextRun.After(time.Now()) {
				t.Fatalf("re-enable: expected NextRun to be recomputed into the future, got %v", reEnabled.NextRun)
			}
		})
	}
}

// ---- APIToggleScheduleEnabled ----

func TestAPIToggleScheduleEnabled_NotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Post("/api/schedules/nonexistent/toggle").Execute()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestAPIToggleScheduleEnabled_RoundTrip(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	s := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()

	// Toggle to disabled
	rec := tc.HTTP().Post("/api/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body: %s)", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["enabled"] != false {
		t.Errorf("expected enabled=false, got %v", resp["enabled"])
	}

	// Toggle back to enabled
	rec = tc.HTTP().Post("/api/schedules/" + s.ID + "/toggle").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	resp = nil
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", resp["enabled"])
	}
}

func TestDeleteSchedule_TaskPanelRestoresEmptyState(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).Build()
	rec := tc.HTMX().Delete("/schedules/" + schedule.ID + "?project_id=" + project.ID + "&from=task-panel").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`id="task-schedule-panel"`, `No schedule configured.`, `aria-label="Add schedule"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
	stored, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
	if err != nil || stored != nil {
		t.Fatalf("delete failed: %v, %v", stored, err)
	}
}

func TestTaskPanelScheduleRejectsPastStart(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	form := url.Values{"run_at": {time.Now().Add(-11 * time.Hour).Format("2006-01-02T15:04")}, "repeat_type": {"weekly"}, "repeat_interval": {"1"}}
	endpoint := "/tasks/" + task.ID + "/schedule?project_id=" + project.ID + "&from=task-panel"
	rec := tc.HTTP().Post(endpoint).WithForm(form).Execute()
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "future") {
		t.Fatalf("expected past-start rejection: %d %s", rec.Code, rec.Body.String())
	}
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	if err != nil || len(schedules) != 0 {
		t.Fatalf("past schedule persisted: %v %v", schedules, err)
	}
	form.Set("run_at", futureScheduleFormTime().Format("2006-01-02T15:04"))
	rec = tc.HTTP().Post(endpoint).WithForm(form).Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("future schedule rejected: %d %s", rec.Code, rec.Body.String())
	}
	due, err := tc.scheduleRepo.ListDue(context.Background(), time.Now())
	if err != nil || len(due) != 0 {
		t.Fatalf("future schedule is due: %v %v", due, err)
	}
}

func TestTaskPanelScheduleEditPreservesNextRun(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	anchor := time.Now().Add(-7 * 24 * time.Hour).Truncate(time.Minute)
	next := time.Now().Add(time.Hour).Truncate(time.Minute)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: anchor, NextRun: &next, RepeatType: models.RepeatWeekly, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
	if err := tc.scheduleRepo.Create(context.Background(), schedule); err != nil {
		t.Fatal(err)
	}
	endpoint := "/schedules/" + schedule.ID + "?project_id=" + project.ID + "&from=task-panel"
	form := url.Values{"run_at": {anchor.Local().Format("2006-01-02T15:04")}, "repeat_type": {"weekly"}, "repeat_interval": {"1"}, "clear_context_on_start": {"false"}}
	rec := tc.HTTP().Put(endpoint).WithForm(form).Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("edit failed: %d %s", rec.Code, rec.Body.String())
	}
	saved, err := tc.scheduleRepo.GetByID(context.Background(), schedule.ID)
	if err != nil || saved.NextRun == nil || !saved.NextRun.Equal(next) || saved.ClearContextOnStart {
		t.Fatalf("edit reset occurrence: %v %v", saved, err)
	}
	form.Set("run_at", time.Now().Add(-11*time.Hour).Format("2006-01-02T15:04"))
	rec = tc.HTTP().Put(endpoint).WithForm(form).Execute()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("past edit accepted: %d %s", rec.Code, rec.Body.String())
	}
}

func TestTaskPanelPreservesConcurrentScheduleEdits(t *testing.T) {
	ctx := context.Background()
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	next := futureScheduleFormTime().UTC().Add(47 * time.Second)
	anchor := next.Add(-24 * time.Hour)
	// The task picker opened on hourly runs before another editor changed the schedule.
	schedule := &models.Schedule{TaskID: task.ID, Timezone: "America/Los_Angeles", RunAt: anchor, NextRun: &next, RepeatType: models.RepeatMinutes, RepeatInterval: 3, Enabled: true, ClearContextOnStart: true}
	require.NoError(t, tc.scheduleRepo.Create(ctx, schedule))
	endpoint := "/schedules/" + schedule.ID + "?project_id=" + project.ID + "&from=task-panel"
	edit := func(unit, interval string, clear ...string) *models.Schedule {
		t.Helper()
		form := url.Values{
			"original_timezone": {"America/New_York"}, "timezone": {"America/New_York"},
			"original_run_at": {"2020-01-01T12:00"}, "run_at": {"2020-01-01T12:00"},
			"original_repeat_type": {"hours"}, "repeat_type": {unit},
			"original_repeat_interval": {"1"}, "repeat_interval": {interval},
			"original_clear_context_on_start": {"true"}, "clear_context_on_start": clear,
		}
		rec := tc.HTTP().Put(endpoint).WithForm(form).Execute()
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		stored, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
		require.NoError(t, err)
		require.Equal(t, "America/Los_Angeles", stored.Timezone)
		return stored
	}
	contextEdit := edit("hours", "1", "false")
	require.False(t, contextEdit.ClearContextOnStart)
	require.Equal(t, models.RepeatMinutes, contextEdit.RepeatType)
	require.Equal(t, 3, contextEdit.RepeatInterval)
	require.Equal(t, anchor, contextEdit.RunAt)
	require.Equal(t, next, *contextEdit.NextRun)

	intervalEdit := edit("hours", "5", "false", "true")
	require.False(t, intervalEdit.ClearContextOnStart)
	require.Equal(t, models.RepeatHours, intervalEdit.RepeatType)
	require.Equal(t, 5, intervalEdit.RepeatInterval)
	require.Equal(t, next, *intervalEdit.NextRun)

	unitEdit := edit("daily", "1", "false", "true")
	require.Equal(t, models.RepeatDaily, unitEdit.RepeatType)
	require.Equal(t, 1, unitEdit.RepeatInterval)
	require.False(t, unitEdit.ClearContextOnStart)
}

func TestTaskPanelScheduleHiddenSeconds(t *testing.T) {
	ctx := context.Background()
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	next := futureScheduleFormTime().UTC().Add(47 * time.Second)
	anchor := next.Add(-24 * time.Hour)
	schedule := &models.Schedule{TaskID: task.ID, RunAt: anchor, NextRun: &next, RepeatType: models.RepeatSeconds, RepeatInterval: 30, Enabled: true, ClearContextOnStart: true}
	require.NoError(t, tc.scheduleRepo.Create(ctx, schedule))
	endpoint := "/schedules/" + schedule.ID + "?project_id=" + project.ID + "&from=task-panel"
	original := ""
	edit := func(at time.Time, interval string) *models.Schedule {
		t.Helper()
		form := url.Values{"original_run_at": {original}, "run_at": {at.Local().Format("2006-01-02T15:04")}, "repeat_type": {"seconds"}, "repeat_interval": {interval}, "clear_context_on_start": {"false"}}
		rec := tc.HTTP().Put(endpoint).WithForm(form).Execute()
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		stored, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
		require.NoError(t, err)
		return stored
	}
	unchanged := edit(next, "30")
	require.Equal(t, anchor, unchanged.RunAt)
	require.Equal(t, next, *unchanged.NextRun)
	require.False(t, unchanged.ClearContextOnStart)
	changed := edit(next, "15")
	require.Equal(t, next, changed.RunAt)
	require.Equal(t, next, *changed.NextRun)
	// The displayed run passed while the editor was open.
	stale := time.Now().Add(-time.Minute)
	original = stale.Local().Format("2006-01-02T15:04")
	advanced := edit(stale, "10")
	require.Equal(t, next, advanced.RunAt)
	require.Equal(t, 10, advanced.RepeatInterval)
	past := tc.HTTP().Put(endpoint).WithForm(url.Values{
		"original_run_at": {original}, "run_at": {stale.Add(-time.Minute).Local().Format("2006-01-02T15:04")},
		"repeat_type": {"seconds"}, "repeat_interval": {"10"},
	}).Execute()
	require.Equal(t, http.StatusBadRequest, past.Code)
	moved := edit(next.Add(time.Minute), "15")
	require.Equal(t, next.Truncate(time.Minute).Add(time.Minute), *moved.NextRun)
}

func TestConversationScheduleFormsCreateRunnableSchedules(t *testing.T) {
	for _, repeat := range []string{"once", "daily"} {
		t.Run(repeat, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			task := tc.CreateTask(project.ID).WithCategory(models.CategoryChat).Build()
			rec := tc.HTMX().Post("/tasks/" + task.ID + "/schedule?from=task-panel").WithForm(url.Values{
				"run_at": {futureScheduleFormTime().Format("2006-01-02T15:04")}, "repeat_type": {repeat}, "repeat_interval": {"1"},
			}).Execute()
			if rec.Code != http.StatusOK {
				t.Fatalf("expected saved schedule, got %d: %s", rec.Code, rec.Body.String())
			}
			schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
			if err != nil || len(schedules) != 1 {
				t.Fatalf("unexpected schedules: %v, %v", schedules, err)
			}
			stored, err := tc.taskRepo.GetByID(context.Background(), task.ID)
			if err != nil || stored.Category != models.CategoryScheduled {
				t.Fatalf("task not scheduled: %+v %v", stored, err)
			}
		})
	}
}

func TestConversationScheduleEditAndResume(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := tc.CreateSchedule(task.ID).WithRunAt(time.Now().Add(time.Hour)).Build()
	if err := tc.taskRepo.UpdateCategory(context.Background(), task.ID, models.CategoryChat); err != nil {
		t.Fatal(err)
	}
	rec := tc.HTMX().Post("/schedules/" + schedule.ID).WithForm(url.Values{
		"run_at": {futureScheduleFormTime().Format("2006-01-02T15:04")}, "repeat_type": {"daily"}, "repeat_interval": {"1"},
	}).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := tc.scheduleRepo.SetEnabledForTask(context.Background(), schedule.ID, schedule.TaskID, false); err != nil {
		t.Fatal(err)
	}
	if err := tc.taskRepo.UpdateCategory(context.Background(), task.ID, models.CategoryChat); err != nil {
		t.Fatal(err)
	}
	rec = tc.HTTP().Post("/schedules/" + schedule.ID + "/toggle").Execute()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateSchedule_OneTimeRunValidation(t *testing.T) {
	for _, source := range []string{"", "?from=schedule", "?from=task-panel"} {
		for _, status := range []models.TaskStatus{models.StatusPending, models.StatusCompleted} {
			for _, edit := range []string{"past", "future", "unchanged historical"} {
				t.Run(fmt.Sprintf("%s/%s/%s", source, status, edit), func(t *testing.T) {
					tc := NewStoreTestContext(t)
					ctx := context.Background()
					project := tc.CreateProject().Build()
					task := tc.CreateTask(project.ID).WithCategory(models.CategoryScheduled).WithStatus(status).Build()
					// Keep form values outside the repeated hour at DST fall-back.
					// Separate calendar days also keep future edits distinct from the
					// original, so they cannot take the unchanged-time path.
					now := time.Now().In(time.Local)
					noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
					original := noon.AddDate(0, 0, 1).Add(30 * time.Second)
					if edit == "unchanged historical" {
						original = noon.AddDate(0, 0, -1).Add(30 * time.Second)
					}
					schedule := tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatOnce).WithRunAt(original).Build()
					if edit == "unchanged historical" && status == models.StatusCompleted {
						schedule.NextRun = nil
						require.NoError(t, tc.scheduleRepo.Update(ctx, schedule))
					}
					before, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
					require.NoError(t, err)
					selected := noon.AddDate(0, 0, -1)
					if edit == "future" {
						selected = noon.AddDate(0, 0, 2)
					}
					if edit == "unchanged historical" {
						selected = original.Truncate(time.Minute)
					}
					rec := tc.HTTP().Put("/schedules/" + schedule.ID + source).WithForm(url.Values{
						"run_at":      {selected.Local().Format("2006-01-02T15:04")},
						"repeat_type": {"once"}, "repeat_interval": {"1"},
					}).Execute()
					stored, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
					require.NoError(t, err)
					updatedTask, err := tc.taskRepo.GetByID(ctx, task.ID)
					require.NoError(t, err)
					require.True(t, stored.Enabled)
					if edit == "past" {
						require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
						require.Contains(t, rec.Body.String(), "Run at must be in the future")
						require.True(t, stored.RunAt.Equal(before.RunAt))
						require.NotNil(t, stored.NextRun)
						require.True(t, stored.NextRun.Equal(*before.NextRun))
						require.Equal(t, status, updatedTask.Status)
					} else {
						require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
						if edit == "future" {
							require.True(t, stored.RunAt.Equal(selected))
							require.NotNil(t, stored.NextRun)
							require.True(t, stored.NextRun.Equal(selected))
							require.Equal(t, models.StatusPending, updatedTask.Status)
							due, err := tc.scheduleRepo.ListDue(ctx, selected.Add(time.Second))
							require.NoError(t, err)
							require.Len(t, due, 1)
							require.Equal(t, schedule.ID, due[0].ID)
						} else {
							require.True(t, stored.RunAt.Equal(before.RunAt))
							require.Equal(t, before.NextRun, stored.NextRun)
							if before.NextRun == nil {
								require.Equal(t, status, updatedTask.Status)
							}
						}
					}
				})
			}
		}
	}
}

func TestParseScheduleFormTimezone(t *testing.T) {
	for _, tc := range []struct{ zone, date, want string }{
		{"America/New_York", "2026-12-22T09:00", "2026-12-22T14:00:00Z"},
		{"Asia/Kathmandu", "2026-12-22T00:30", "2026-12-21T18:45:00Z"},
		{"America/New_York", "2026-03-08T02:30", "2026-03-08T07:30:00Z"},
		{"Mars/Invalid", "2026-12-22T09:00", ""},
	} {
		form := url.Values{"timezone": {tc.zone}, "run_at": {tc.date}}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		got, err := parseScheduleForm(echo.New().NewContext(req, httptest.NewRecorder()), models.RepeatDaily)
		if tc.want == "" {
			var httpErr *echo.HTTPError
			require.ErrorAs(t, err, &httpErr)
			require.Equal(t, 400, httpErr.Code)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.zone, got.timezone)
		require.Equal(t, tc.want, got.runAt.Format(time.RFC3339))
	}
}

func TestScheduleTimezoneCreateEditAndDrag(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	form := url.Values{"run_at": {"2040-01-02T09:15"}, "repeat_type": {"daily"}, "repeat_interval": {"1"}, "timezone": {"America/New_York"}}
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule").WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	sched := schedules[0]
	require.Equal(t, "America/New_York", sched.Timezone)
	require.Equal(t, "2040-01-02T14:15:00Z", sched.NextRun.UTC().Format(time.RFC3339))
	form.Set("original_run_at", form.Get("run_at"))
	form.Set("original_timezone", form.Get("timezone"))
	form.Set("timezone", "America/Los_Angeles")
	endpoint := "/schedules/" + sched.ID
	rec = tc.HTTP().Put(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	checkRun := func(want string) {
		t.Helper()
		saved, err := tc.scheduleRepo.GetByID(context.Background(), sched.ID)
		require.NoError(t, err)
		require.Equal(t, "America/Los_Angeles", saved.Timezone)
		require.Equal(t, want, saved.NextRun.UTC().Format(time.RFC3339))
	}
	checkRun("2040-01-02T17:15:00Z")
	rec = tc.HTTP().Patch(endpoint + "/reschedule").WithForm(url.Values{"calendar_timezone": {"Asia/Tokyo"}, "new_date": {"2040-01-03"}, "hour": {"8"}}).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	checkRun("2040-01-02T23:15:00Z")
}

func TestRescheduleTask_SpringForwardGap(t *testing.T) {
	for _, mode := range []string{"single", "group"} {
		t.Run(mode, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			zone, err := time.LoadLocation("America/New_York")
			require.NoError(t, err)
			create := func(hour int) string {
				task := tc.CreateTask(project.ID).WithTitle(fmt.Sprintf("DST %d", hour)).Build()
				start := time.Date(2036, 3, 8, hour, 30, 0, 0, zone).UTC()
				return tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatOnce).WithRunAt(start).Build().ID
			}
			id := create(1)
			form := url.Values{"calendar_timezone": {zone.String()}, "new_date": {"2036-03-09"}, "hour": {"2"}}
			ids := []string{id}
			if mode == "group" {
				// Moving 02:30 the previous day by one day and one hour must also
				// land at 03:30, without normalizing the intermediate 02:30.
				second := create(2)
				form.Set("schedule_ids", id+","+second)
				form.Set("source_date", "2036-03-08")
				form.Set("source_hour", "1")
				ids = append(ids, second)
			}
			rec := tc.HTMX().Patch("/schedules/" + id + "/reschedule?project_id=" + project.ID).WithForm(form).Execute()
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			for _, scheduleID := range ids {
				saved, err := tc.scheduleRepo.GetByID(context.Background(), scheduleID)
				require.NoError(t, err)
				require.Equal(t, "2036-03-09T03:30", saved.RunAt.In(zone).Format("2006-01-02T15:04"))
				require.NotNil(t, saved.NextRun)
				require.True(t, saved.NextRun.Equal(saved.RunAt))
			}
		})
	}
}

func TestRescheduleSelectedOccurrences(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	start := time.Date(2036, 1, 7, 12, 15, 0, 0, time.UTC)
	schedule := tc.CreateSchedule(task.ID).WithRunAt(start).WithRepeatType(models.RepeatHours).WithRepeatInterval(6).Build()
	at := func(hour int) time.Time { return start.Add(time.Duration(hour) * time.Hour) }
	drop := func(hours []int, offset int) *httptest.ResponseRecorder {
		t.Helper()
		var stamps []int64
		for _, hour := range hours {
			stamps = append(stamps, at(hour).Unix())
		}
		selection, err := json.Marshal(map[string][]int64{schedule.ID: stamps})
		require.NoError(t, err)
		from, to := at(hours[0]), at(hours[0]+offset)
		rec := tc.HTMX().Patch("/schedules/" + schedule.ID + "/reschedule?project_id=" + project.ID).WithForm(url.Values{
			"calendar_timezone": {"UTC"}, "source_date": {from.Format(time.DateOnly)}, "source_hour": {from.Format("15")}, "new_date": {to.Format(time.DateOnly)}, "hour": {to.Format("15")}, "occurrences": {string(selection)},
		}).Execute()
		return rec
	}
	drag := func(hours []int, offset int) *models.Schedule {
		t.Helper()
		rec := drop(hours, offset)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		saved, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
		require.NoError(t, err)
		require.Equal(t, start, saved.RunAt)
		return saved
	}
	// An occupied destination rejects the whole selection, even if the first move is valid.
	saved := drag([]int{24, 30}, 2)
	conflict := drop([]int{32, 6}, 6)
	require.Equal(t, http.StatusBadRequest, conflict.Code, conflict.Body.String())
	unchanged, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.Equal(t, saved.OccurrenceMoves, unchanged.OccurrenceMoves)
	require.Equal(t, start, *saved.NextRun)
	saved = drag([]int{26}, 1)
	require.Len(t, saved.OccurrenceMoves, 2)
	saved = drag([]int{0}, 2)
	require.Equal(t, at(2), *saved.NextRun)
	cards, err := tc.taskRepo.ListWithSchedulesByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, cards, 1)
	require.Equal(t, saved.OccurrenceMoves, cards[0].Schedule.OccurrenceMoves)
	due, err := tc.scheduleRepo.ListDue(ctx, at(2))
	require.NoError(t, err)
	require.Len(t, due, 1)
	cursor := at(2)
	for _, hour := range []int{6, 12, 18, 27, 32, 36} {
		next := due[0].ComputeNextRun(cursor)
		require.NotNil(t, next)
		require.Equal(t, at(hour), *next)
		cursor = *next
	}
	saved = drag([]int{2}, -2)
	require.Equal(t, start, *saved.NextRun)
	require.Len(t, saved.OccurrenceMoves, 2)
}

func TestRescheduleTask_RejectPastOneTimeDrop(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	create := func(at time.Time) string {
		task := tc.CreateTask(project.ID).WithTitle(at.String()).Build()
		return tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatOnce).WithRunAt(at).Build().ID
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(48 * time.Hour)
	later := start.Add(48 * time.Hour)
	id, other := create(start), create(later)
	past := start.Add(-72 * time.Hour)
	form := url.Values{"calendar_timezone": {"UTC"}, "new_date": {past.Format(time.DateOnly)}, "hour": {past.Format("15")}}
	reject := func(source string) {
		t.Helper()
		rec := tc.HTMX().Patch("/schedules/" + source + "/reschedule?project_id=" + project.ID).WithForm(form).Execute()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Run at must be in the future")
		for key, want := range map[string]time.Time{id: start, other: later} {
			saved, err := tc.scheduleRepo.GetByID(context.Background(), key)
			require.NoError(t, err)
			require.True(t, saved.RunAt.Equal(want))
			require.NotNil(t, saved.NextRun)
			require.True(t, saved.NextRun.Equal(want))
		}
	}
	reject(id) // Older clients omit the occurrence list.
	form.Set("source_date", start.Format(time.DateOnly))
	form.Set("source_hour", start.Format("15"))
	form.Set("occurrences", fmt.Sprintf(`{"%s":[%d]}`, id, start.Unix()))
	reject(id)
	// The dragged card lands tomorrow, but its companion would land yesterday.
	form.Set("schedule_ids", other+","+id)
	form.Set("occurrences", fmt.Sprintf(`{"%s":[%d],"%s":[%d]}`, other, later.Unix(), id, start.Unix()))
	form.Set("source_date", later.Format(time.DateOnly))
	form.Set("new_date", past.Add(48*time.Hour).Format(time.DateOnly))
	reject(other)
}

func TestSchedulePickerFirstRunInDSTGap(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	form := url.Values{"run_at": {"2036-03-09T02:30"}, "repeat_type": {"daily"}, "timezone": {"America/New_York"}}
	rec := tc.HTTP().Post("/tasks/" + task.ID + "/schedule?from=task-panel").WithForm(form).Execute()
	require.Less(t, rec.Code, 400, rec.Body.String())
	schedules, err := tc.scheduleRepo.ListByTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	s := schedules[0]
	require.Equal(t, "02:30", s.LocalTime)
	require.Equal(t, "2036-03-09T07:30:00Z", s.NextRun.UTC().Format(time.RFC3339))
	require.Equal(t, "2036-03-10T06:30:00Z", s.ComputeNextRun(*s.NextRun).UTC().Format(time.RFC3339))
	// A deliberate change to 03:30 shares the same first instant but changes the rule.
	form.Set("original_run_at", form.Get("run_at"))
	form.Set("run_at", "2036-03-09T03:30")
	rec = tc.HTTP().Put("/schedules/" + s.ID).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	edited, err := tc.scheduleRepo.GetByID(context.Background(), s.ID)
	require.NoError(t, err)
	require.Empty(t, edited.LocalTime)
	require.Equal(t, "2036-03-10T07:30:00Z", edited.ComputeNextRun(*edited.NextRun).UTC().Format(time.RFC3339))
}

func TestRescheduleTask_RejectStaleOneTimeDrop(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	noon := time.Date(2040, 1, 2, 12, 0, 0, 0, time.UTC)
	create := func(at time.Time) string {
		task := tc.CreateTask(project.ID).WithTitle(at.String()).Build()
		return tc.CreateSchedule(task.ID).WithRepeatType(models.RepeatOnce).WithRunAt(at).Build().ID
	}
	id, other := create(noon), create(noon.Add(time.Hour))
	form := url.Values{"calendar_timezone": {"UTC"}, "source_date": {noon.Format(time.DateOnly)}, "source_hour": {"12"}, "new_date": {noon.Format(time.DateOnly)}, "hour": {"14"}, "occurrences": {fmt.Sprintf(`{"%s":[%d]}`, id, noon.Unix())}}
	drop := func(source string, status int) {
		t.Helper()
		rec := tc.HTMX().Patch("/schedules/" + source + "/reschedule?project_id=" + project.ID).WithForm(form).Execute()
		require.Equal(t, status, rec.Code, rec.Body.String())
	}
	drop(id, http.StatusNoContent)
	// Another tab still shows noon, and tries to drag that card to 3 PM.
	form.Set("hour", "15")
	drop(id, http.StatusConflict)
	// Move a current card first to verify a stale companion rolls back the batch.
	form.Set("source_hour", "13")
	form.Set("schedule_ids", other+","+id)
	form.Set("occurrences", fmt.Sprintf(`{"%s":[%d],"%s":[%d]}`, other, noon.Add(time.Hour).Unix(), id, noon.Unix()))
	drop(other, http.StatusConflict)
	for key, want := range map[string]time.Time{id: noon.Add(2 * time.Hour), other: noon.Add(time.Hour)} {
		saved, err := tc.scheduleRepo.GetByID(context.Background(), key)
		require.NoError(t, err)
		require.Equal(t, want, saved.RunAt)
		require.Equal(t, want, *saved.NextRun)
	}
}

func TestScheduleExplicitStartExcludesEarlierPendingMoves(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2040, 1, 9, 9, 0, 0, 0, time.UTC)
	early := start.AddDate(0, 0, -7).Add(2 * time.Hour)
	original := start.AddDate(0, 0, 7)
	for _, repeat := range []models.RepeatType{models.RepeatDaily, models.RepeatWeekly} {
		t.Run(string(repeat), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			task := tc.CreateTask(project.ID).Build()
			anchor := start
			if repeat == models.RepeatDaily {
				anchor = start.AddDate(0, 0, -7)
			}
			schedule := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: anchor, RepeatType: repeat, RepeatInterval: 1, Enabled: true}
			repo := tc.scheduleRepo
			require.NoError(t, repo.Create(ctx, schedule))
			require.NoError(t, repo.UpdateBatchForProject(ctx, project.ID, []string{schedule.ID}, func(s *models.Schedule) error {
				return s.MoveOccurrences([]int64{original.Unix()}, func(time.Time) time.Time { return early }, time.Now())
			}))
			before, err := repo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			form := url.Values{"original_run_at": {before.NextRun.UTC().Format("2006-01-02T15:04")}, "run_at": {"2040-01-09T09:00"}, "repeat_type": {"weekly"}, "repeat_interval": {"1"}, "timezone": {"UTC"}, "original_timezone": {"UTC"}, "original_repeat_type": {string(repeat)}, "original_repeat_interval": {"1"}}
			rec := tc.HTTP().Put("/schedules/" + schedule.ID + "?project_id=" + project.ID + "&from=task-panel").WithForm(form).Execute()
			require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
			saved, err := repo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.Equal(t, &start, saved.NextRun)
			require.Equal(t, &start, saved.ComputeNextRun(early.Add(-time.Hour)))
			require.Equal(t, &original, saved.ComputeNextRun(start))
		})
	}
}

func TestScheduleExplicitStartAfterOccurrenceMove(t *testing.T) {
	t.Run("daily to weekly", func(t *testing.T) {
		testExplicitScheduleStart(t, models.RepeatDaily, models.RepeatWeekly, 1)
	})
	t.Run("same six hour interval", func(t *testing.T) {
		testExplicitScheduleStart(t, models.RepeatHours, models.RepeatHours, 6)
	})
}

func testExplicitScheduleStart(t *testing.T, initial, repeat models.RepeatType, interval int) {
	ctx := context.Background()
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: initial, RepeatInterval: interval, Enabled: true}
	require.NoError(t, tc.scheduleRepo.Create(ctx, schedule))
	repo, projectID, id := tc.scheduleRepo, project.ID, schedule.ID
	require.NoError(t, repo.UpdateBatchForProject(ctx, projectID, []string{id}, func(s *models.Schedule) error {
		return s.MoveOccurrences([]int64{nine.Unix(), nine.AddDate(0, 0, 7).Unix()}, func(slot time.Time) time.Time { return slot.Add(2 * time.Hour) }, time.Now())
	}))
	skipEnd := eleven.Add(time.Second)
	if initial.IsSubDaily() {
		skipEnd = eleven.Add(time.Hour)
	}
	_, err := repo.ApplyCalendarAction(ctx, projectID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{{ScheduleID: id, StartAt: eleven.Unix(), EndAt: skipEnd.Unix()}}}, time.Now())
	require.NoError(t, err)
	endpoint := "/schedules/" + id + "?project_id=" + projectID + "&from=task-panel"
	form := url.Values{"original_run_at": {"2040-01-02T11:00"}, "run_at": {"2040-01-02T11:00"}, "repeat_type": {string(repeat)}, "repeat_interval": {fmt.Sprint(interval)}, "timezone": {"UTC"}, "original_timezone": {"UTC"}, "original_repeat_type": {string(initial)}, "original_repeat_interval": {fmt.Sprint(interval)}}
	form.Set("run_at", "2040-01-02T09:00")
	rec := tc.HTTP().Put(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	saved, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, repeat, saved.RepeatType)
	require.Equal(t, nine, saved.RunAt)
	require.Equal(t, &nine, saved.NextRun)
	require.NotContains(t, saved.OccurrenceMoves, nine.Unix())
	following := eleven.AddDate(0, 0, 7)
	if repeat == models.RepeatHours {
		next := nine.Add(6 * time.Hour)
		require.Equal(t, &next, saved.ComputeNextRun(nine))
		require.Equal(t, following.Unix(), saved.OccurrenceMoves[nine.AddDate(0, 0, 7).Unix()])
	} else {
		require.Equal(t, &following, saved.ComputeNextRun(nine))
	}
	state, err := repo.CalendarState(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, []models.ScheduleSkip{{ScheduleID: id, StartAt: nine.Unix(), EndAt: nine.Unix() + 1}}, state.Skips)
}

func TestScheduleCadenceAfterOccurrenceMove(t *testing.T) {
	ctx := context.Background()
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, tc.scheduleRepo.Create(ctx, schedule))
	repo, projectID, id := tc.scheduleRepo, project.ID, schedule.ID
	require.NoError(t, repo.UpdateBatchForProject(ctx, projectID, []string{id}, func(s *models.Schedule) error {
		return s.MoveOccurrences([]int64{nine.Unix()}, func(time.Time) time.Time { return eleven }, time.Now())
	}))
	endpoint := "/schedules/" + id + "?project_id=" + projectID + "&from=task-panel"
	form := url.Values{"original_run_at": {"2040-01-02T11:00"}, "run_at": {"2040-01-02T11:00"}, "repeat_type": {"weekly"}, "repeat_interval": {"1"}, "timezone": {"UTC"}, "original_timezone": {"UTC"}, "original_repeat_type": {"daily"}, "original_repeat_interval": {"1"}}
	rec := tc.HTTP().Put(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	saved, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, models.RepeatWeekly, saved.RepeatType)
	require.Equal(t, nine, saved.RunAt)
	require.Equal(t, &eleven, saved.NextRun)
	require.Equal(t, &eleven, saved.ComputeNextRun(nine.Add(-time.Hour)))
	following := nine.AddDate(0, 0, 7)
	require.Equal(t, &following, saved.ComputeNextRun(eleven))

	// Switching to hourly introduces a run before the moved occurrence.
	form.Set("original_repeat_type", "weekly")
	form.Set("repeat_type", "hours")
	rec = tc.HTTP().Put(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	saved, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	ten := nine.Add(time.Hour)
	require.Equal(t, &ten, saved.NextRun)
	require.Equal(t, saved.ComputeNextRun(nine.Add(-time.Hour)), saved.NextRun)
	require.Equal(t, eleven.Unix(), saved.OccurrenceMoves[nine.Unix()])
	require.Equal(t, &eleven, saved.ComputeNextRun(ten))

	form.Set("run_at", "2040-01-02T12:00")
	form.Set("original_run_at", "2040-01-02T10:00")
	form.Set("original_repeat_type", "hours")
	rec = tc.HTTP().Put(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	saved, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, nine.Add(3*time.Hour), saved.RunAt)
	require.Empty(t, saved.OccurrenceMoves)
}

func TestScheduleTimezoneAfterOccurrenceMove(t *testing.T) {
	t.Run("daily to weekly", func(t *testing.T) {
		testScheduleTimezoneAfterMove(t, models.RepeatDaily, models.RepeatWeekly, 1, 7*24*time.Hour)
	})
	t.Run("daily", func(t *testing.T) {
		testScheduleTimezoneAfterMove(t, models.RepeatDaily, models.RepeatDaily, 1, 24*time.Hour)
	})
	t.Run("six hours", func(t *testing.T) {
		testScheduleTimezoneAfterMove(t, models.RepeatHours, models.RepeatHours, 6, 6*time.Hour)
	})
}

func testScheduleTimezoneAfterMove(t *testing.T, repeat, newRepeat models.RepeatType, interval int, step time.Duration) {
	ctx := context.Background()
	nine := time.Date(2040, 1, 2, 9, 0, 0, 0, time.UTC)
	eleven := nine.Add(2 * time.Hour)
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	schedule := &models.Schedule{TaskID: task.ID, Timezone: "UTC", RunAt: nine, RepeatType: repeat, RepeatInterval: interval, Enabled: true}
	require.NoError(t, tc.scheduleRepo.Create(ctx, schedule))
	repo, projectID, id := tc.scheduleRepo, project.ID, schedule.ID
	require.NoError(t, repo.UpdateBatchForProject(ctx, projectID, []string{id}, func(s *models.Schedule) error {
		return s.MoveOccurrences([]int64{nine.Unix()}, func(time.Time) time.Time { return eleven }, time.Now())
	}))
	endpoint := "/schedules/" + id + "?project_id=" + projectID + "&from=task-panel"
	form := url.Values{"original_run_at": {"2040-01-02T11:00"}, "run_at": {"2040-01-02T11:00"}, "repeat_type": {string(newRepeat)}, "repeat_interval": {fmt.Sprint(interval)}, "timezone": {"America/Los_Angeles"}, "original_timezone": {"UTC"}, "original_repeat_type": {string(repeat)}, "original_repeat_interval": {fmt.Sprint(interval)}}
	rec := tc.HTTP().Put(endpoint).WithForm(form).Execute()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	saved, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "America/Los_Angeles", saved.Timezone)
	require.Equal(t, newRepeat, saved.RepeatType)
	localNine := nine.Add(8 * time.Hour)
	localEleven := eleven.Add(8 * time.Hour)
	require.Equal(t, localNine, saved.RunAt)
	require.Equal(t, localEleven.Unix(), saved.OccurrenceMoves[localNine.Unix()])
	require.Equal(t, &localEleven, saved.NextRun)
	following := localNine.Add(step)
	require.Equal(t, &following, saved.ComputeNextRun(localEleven))
}

func TestScheduleDragAfterSavedTimezoneChange(t *testing.T) {
	ctx := context.Background()
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	today := time.Date(2040, 1, 2, 14, 0, 0, 0, time.UTC)
	tomorrow := today.AddDate(0, 0, 1)
	now := today.Add(time.Hour)
	s := models.Schedule{TaskID: task.ID, Timezone: "America/New_York", RunAt: today, NextRun: &tomorrow, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	repo := tc.scheduleRepo
	require.NoError(t, repo.Create(ctx, &s))
	s = s.WithCalendarTimezone("America/Los_Angeles", now)
	require.NoError(t, repo.UpdateForTask(ctx, &s, task.ID))
	eleven := tomorrow.Add(5 * time.Hour)
	require.NoError(t, repo.UpdateBatchForProject(ctx, project.ID, []string{s.ID}, func(stored *models.Schedule) error {
		return stored.MoveOccurrences([]int64{stored.NextRun.Unix()}, func(time.Time) time.Time { return eleven }, now)
	}))
	saved, err := repo.GetByID(ctx, s.ID)
	require.NoError(t, err)
	require.Equal(t, &eleven, saved.NextRun)
	require.Equal(t, &eleven, saved.ComputeNextRun(now))
}

func TestRescheduleTask_UndoGroupedDragPreservesSkip(t *testing.T) {
	ctx := context.Background()
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	zone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := time.Date(2036, 3, 8, 1, 30, 0, 0, zone).UTC()
	// The 02:30 drop lands at 03:30 during spring forward. Undo must
	// restore 01:30 even though subtracting the drag delta gives 02:30.
	drop := time.Date(2036, 3, 9, 3, 30, 0, 0, zone).UTC()
	create := func(repeat models.RepeatType) string {
		task := tc.CreateTask(project.ID).WithTitle(string(repeat)).Build()
		return tc.CreateSchedule(task.ID).WithRunAt(start).WithRepeatType(repeat).WithRepeatInterval(1).Build().ID
	}
	daily, once := create(models.RepeatDaily), create(models.RepeatOnce)
	_, err = tc.scheduleRepo.ApplyCalendarAction(ctx, project.ID, models.ScheduleCalendarAction{Action: "skip", Skips: []models.ScheduleSkip{{ScheduleID: daily, StartAt: start.Unix(), EndAt: start.Unix() + 1}}}, time.Now())
	require.NoError(t, err)
	selection, err := json.Marshal(map[string][]int64{daily: {start.Unix()}, once: {start.Unix()}})
	require.NoError(t, err)
	form := url.Values{"source_date": {"2036-03-08"}, "source_hour": {"1"}, "new_date": {"2036-03-09"}, "hour": {"2"}, "calendar_timezone": {zone.String()}, "schedule_ids": {daily + "," + once}, "occurrences": {string(selection)}}
	move := func() {
		t.Helper()
		rec := tc.HTMX().Patch("/schedules/" + daily + "/reschedule?project_id=" + project.ID).WithForm(form).Execute()
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	}
	check := func(at time.Time) {
		t.Helper()
		saved, err := tc.scheduleRepo.GetByID(ctx, once)
		require.NoError(t, err)
		require.Equal(t, at, saved.RunAt)
		state, err := tc.scheduleRepo.CalendarState(ctx, project.ID)
		require.NoError(t, err)
		require.Equal(t, []models.ScheduleSkip{{ScheduleID: daily, StartAt: at.Unix(), EndAt: at.Unix() + 1}}, state.Skips)
	}
	move()
	check(drop)
	form.Set("undo", "true")
	move()
	check(start)
	saved, err := tc.scheduleRepo.GetByID(ctx, daily)
	require.NoError(t, err)
	require.Empty(t, saved.OccurrenceMoves)
	require.Equal(t, start, *saved.NextRun)
}
