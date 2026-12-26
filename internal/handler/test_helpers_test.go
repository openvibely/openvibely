package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

// TestContext holds all the test dependencies and helpers for handler tests
type TestContext struct {
	stores         *teststores.Env
	t              *testing.T
	handler        *Handler
	echo           *echo.Echo
	llmConfigRepo  persistence.LLMConfigStore
	projectRepo    persistence.ProjectStore
	taskRepo       persistence.TaskStore
	execRepo       persistence.ExecutionStore
	usageRepo      persistence.UsageStore
	scheduleRepo   persistence.ScheduleStore
	workerRepo     persistence.WorkerStore
	attachmentRepo persistence.AttachmentStore
	alertRepo      persistence.AlertStore
	settingsRepo   persistence.SettingsStore
}

func NewStoreTestContext(t *testing.T) *TestContext {
	t.Helper()
	stores := teststores.New(t)
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true})
	return testContextFromHandler(t, env, stores)
}

func testContextFromHandler(t *testing.T, env *testHandlerEnv, stores *teststores.Env) *TestContext {
	return &TestContext{
		stores:         stores,
		t:              t,
		handler:        env.Handler,
		echo:           env.Echo,
		llmConfigRepo:  env.LLMConfigRepo,
		projectRepo:    env.ProjectRepo,
		taskRepo:       env.TaskRepo,
		execRepo:       env.ExecRepo,
		usageRepo:      stores.Usage,
		scheduleRepo:   env.ScheduleRepo,
		workerRepo:     env.WorkerRepo,
		attachmentRepo: env.AttachmentRepo,
		alertRepo:      env.AlertRepo,
		settingsRepo:   env.SettingsRepo,
	}
}

// HTTPClient provides fluent HTTP request building and execution for tests
type HTTPClient struct {
	tc     *TestContext
	method string
	path   string
	form   url.Values
	htmx   bool
}

func (tc *TestContext) HTMX() *HTTPClient {
	return &HTTPClient{tc: tc, htmx: true}
}

func (tc *TestContext) HTTP() *HTTPClient {
	return &HTTPClient{tc: tc, htmx: false}
}

func (c *HTTPClient) Get(path string) *HTTPClient {
	c.method = http.MethodGet
	c.path = path
	return c
}

func (c *HTTPClient) Post(path string) *HTTPClient {
	c.method = http.MethodPost
	c.path = path
	return c
}

func (c *HTTPClient) Put(path string) *HTTPClient {
	c.method = http.MethodPut
	c.path = path
	return c
}

func (c *HTTPClient) Patch(path string) *HTTPClient {
	c.method = http.MethodPatch
	c.path = path
	return c
}

func (c *HTTPClient) Delete(path string) *HTTPClient {
	c.method = http.MethodDelete
	c.path = path
	return c
}

func (c *HTTPClient) WithForm(form url.Values) *HTTPClient {
	c.form = form
	return c
}

func (c *HTTPClient) Execute() *httptest.ResponseRecorder {
	var body string
	if c.form != nil && (c.method == http.MethodPost || c.method == http.MethodPut || c.method == http.MethodPatch) {
		body = c.form.Encode()
	}

	req := httptest.NewRequest(c.method, c.path, strings.NewReader(body))
	if c.htmx {
		req.Header.Set("HX-Request", "true")
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	rec := httptest.NewRecorder()
	c.tc.echo.ServeHTTP(rec, req)
	return rec
}

// ProjectBuilder provides fluent project creation for tests
type ProjectBuilder struct {
	tc      *TestContext
	project *models.Project
}

func (tc *TestContext) CreateProject() *ProjectBuilder {
	return &ProjectBuilder{
		tc:      tc,
		project: &models.Project{},
	}
}

func (b *ProjectBuilder) WithName(name string) *ProjectBuilder {
	b.project.Name = name
	return b
}

func (b *ProjectBuilder) Build() *models.Project {
	b.tc.t.Helper()
	if b.project.Name == "" {
		b.project.Name = "Test Project"
	}
	if err := b.tc.handler.projectSvc.Create(context.Background(), b.project); err != nil {
		b.tc.t.Fatalf("create project: %v", err)
	}
	return b.project
}

// LLMConfigBuilder provides fluent LLM config creation for tests
type LLMConfigBuilder struct {
	tc     *TestContext
	config *models.LLMConfig
}

func (tc *TestContext) CreateLLMConfig() *LLMConfigBuilder {
	return &LLMConfigBuilder{
		tc: tc,
		config: &models.LLMConfig{
			Provider:  models.ProviderTest,
			Model:     "claude-sonnet-4-5",
			MaxTokens: 4096,
			IsDefault: true,
		},
	}
}

func (b *LLMConfigBuilder) WithName(name string) *LLMConfigBuilder {
	b.config.Name = name
	return b
}

func (b *LLMConfigBuilder) WithProvider(provider models.LLMProvider) *LLMConfigBuilder {
	b.config.Provider = provider
	return b
}

func (b *LLMConfigBuilder) WithModel(model string) *LLMConfigBuilder {
	b.config.Model = model
	return b
}

func (b *LLMConfigBuilder) WithAPIKey(key string) *LLMConfigBuilder {
	b.config.APIKey = key
	return b
}

// AsDefault marks the config as default
func (b *LLMConfigBuilder) AsDefault() *LLMConfigBuilder {
	b.config.IsDefault = true
	return b
}

func (b *LLMConfigBuilder) Build() *models.LLMConfig {
	b.tc.t.Helper()
	if b.config.Name == "" {
		b.config.Name = "Test Agent"
	}
	if err := b.tc.llmConfigRepo.Create(context.Background(), b.config); err != nil {
		b.tc.t.Fatalf("create llm config: %v", err)
	}
	return b.config
}

// TaskBuilder provides fluent task creation for tests
type TaskBuilder struct {
	tc   *TestContext
	task *models.Task
}

func (tc *TestContext) CreateTask(projectID string) *TaskBuilder {
	return &TaskBuilder{
		tc: tc,
		task: &models.Task{
			ProjectID: projectID,
			Category:  models.CategoryActive,
			Status:    models.StatusPending,
			Prompt:    "test prompt",
		},
	}
}

func (b *TaskBuilder) WithTitle(title string) *TaskBuilder {
	b.task.Title = title
	return b
}

func (b *TaskBuilder) WithPrompt(prompt string) *TaskBuilder {
	b.task.Prompt = prompt
	return b
}

func (b *TaskBuilder) WithStatus(status models.TaskStatus) *TaskBuilder {
	b.task.Status = status
	return b
}

func (b *TaskBuilder) WithCategory(category models.TaskCategory) *TaskBuilder {
	b.task.Category = category
	return b
}

func (b *TaskBuilder) WithPriority(priority int) *TaskBuilder {
	b.task.Priority = priority
	return b
}

func (b *TaskBuilder) Build() *models.Task {
	b.tc.t.Helper()
	if b.task.Title == "" {
		b.task.Title = "Test Task"
	}
	if err := b.tc.handler.taskSvc.Create(context.Background(), b.task); err != nil {
		b.tc.t.Fatalf("create task: %v", err)
	}
	return b.task
}

// ScheduleBuilder provides fluent schedule creation for tests
type ScheduleBuilder struct {
	tc       *TestContext
	schedule *models.Schedule
}

func (tc *TestContext) CreateSchedule(taskID string) *ScheduleBuilder {
	return &ScheduleBuilder{
		tc: tc,
		schedule: &models.Schedule{
			TaskID:         taskID,
			RepeatType:     models.RepeatOnce,
			RepeatInterval: 1,
			Enabled:        true,
		},
	}
}

func (b *ScheduleBuilder) WithRunAt(runAt time.Time) *ScheduleBuilder {
	b.schedule.RunAt = runAt
	return b
}

func (b *ScheduleBuilder) WithRepeatType(repeatType models.RepeatType) *ScheduleBuilder {
	b.schedule.RepeatType = repeatType
	return b
}

func (b *ScheduleBuilder) WithRepeatInterval(interval int) *ScheduleBuilder {
	b.schedule.RepeatInterval = interval
	return b
}

func (b *ScheduleBuilder) Disabled() *ScheduleBuilder {
	b.schedule.Enabled = false
	return b
}

func (b *ScheduleBuilder) Build() *models.Schedule {
	b.tc.t.Helper()
	if b.schedule.RunAt.IsZero() {
		b.schedule.RunAt = time.Now().Add(time.Hour)
	}
	if err := b.tc.scheduleRepo.Create(context.Background(), b.schedule); err != nil {
		b.tc.t.Fatalf("create schedule: %v", err)
	}
	return b.schedule
}

// ExecutionBuilder provides fluent execution creation for tests
type ExecutionBuilder struct {
	tc   *TestContext
	exec *models.Execution
}

func (tc *TestContext) CreateExecution(taskID, agentID string) *ExecutionBuilder {
	return &ExecutionBuilder{
		tc: tc,
		exec: &models.Execution{
			TaskID:        taskID,
			AgentConfigID: agentID,
			Status:        models.ExecRunning,
		},
	}
}

func (b *ExecutionBuilder) WithStatus(status models.ExecutionStatus) *ExecutionBuilder {
	b.exec.Status = status
	return b
}

func (b *ExecutionBuilder) WithOutput(output string) *ExecutionBuilder {
	b.exec.Output = output
	return b
}

func (b *ExecutionBuilder) WithError(err string) *ExecutionBuilder {
	b.exec.ErrorMessage = err
	return b
}

func (b *ExecutionBuilder) WithPromptSent(prompt string) *ExecutionBuilder {
	b.exec.PromptSent = prompt
	return b
}

func (b *ExecutionBuilder) Build() *models.Execution {
	b.tc.t.Helper()
	if err := b.tc.execRepo.Create(context.Background(), b.exec); err != nil {
		b.tc.t.Fatalf("create execution: %v", err)
	}
	return b.exec
}

// Assertions provides fluent assertion methods for test responses
type Assertions struct {
	t   *testing.T
	rec *httptest.ResponseRecorder
}

func (tc *TestContext) Assert(rec *httptest.ResponseRecorder) *Assertions {
	return &Assertions{t: tc.t, rec: rec}
}

func (a *Assertions) StatusCode(want int) *Assertions {
	a.t.Helper()
	if a.rec.Code != want {
		a.t.Fatalf("expected status %d, got %d; body=%s", want, a.rec.Code, a.rec.Body.String())
	}
	return a
}

func (a *Assertions) Contains(substr string) *Assertions {
	a.t.Helper()
	if !strings.Contains(a.rec.Body.String(), substr) {
		a.t.Errorf("expected body to contain %q", substr)
	}
	return a
}

func (a *Assertions) NotContains(substr string) *Assertions {
	a.t.Helper()
	if strings.Contains(a.rec.Body.String(), substr) {
		a.t.Errorf("expected body to NOT contain %q", substr)
	}
	return a
}

func (a *Assertions) Header(key, value string) *Assertions {
	a.t.Helper()
	got := a.rec.Header().Get(key)
	if got != value {
		a.t.Errorf("expected header %s=%q, got %q", key, value, got)
	}
	return a
}

func (a *Assertions) Location(path string) *Assertions {
	a.t.Helper()
	return a.Header("Location", path)
}

// contains checks if a string contains a substring
func contains(s, substr string) bool {
	return strings.Contains(s, substr)
}

var externalAssetTag = regexp.MustCompile(`<script src="[^"]*"[^>]*></script>|<link (?:href|rel="stylesheet" href)="[^"]*"[^>]*>`)

// stripExternalAssetTags removes the layout's asset <script> and stylesheet <link> tags
// from one line of rendered HTML, leaving the rest of the line intact.
func stripExternalAssetTags(line string) string {
	return externalAssetTag.ReplaceAllString(line, "")
}

var headStyleBlock = regexp.MustCompile(`(?s)<style>.*?</style>`)

// stripHeadStyles removes the layout's inline <style> blocks from <head>, for fixtures
// that assert window-level scrolling against a page without any layout CSS.
func stripHeadStyles(html string) string {
	end := strings.Index(html, "</head>")
	if end < 0 {
		return html
	}
	return headStyleBlock.ReplaceAllString(html[:end], "") + html[end:]
}
