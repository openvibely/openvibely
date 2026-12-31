package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/templates/components"
)

// webhookTestContext sets up a test context with webhook repo wired in.
type webhookTestContext struct {
	*TestContext
	webhookRepo persistence.WebhookStore
	agentRepo   persistence.AgentStore
}

func newWebhookTestContext(t *testing.T) *webhookTestContext {
	t.Helper()
	tc := NewStoreTestContext(t)
	webhookRepo := tc.stores.Webhooks
	agentRepo := tc.stores.Agents
	tc.handler.SetWebhookRepo(webhookRepo)
	tc.handler.SetAgentRepo(agentRepo)
	return &webhookTestContext{
		TestContext: tc,
		webhookRepo: webhookRepo,
		agentRepo:   agentRepo,
	}
}

func (wtc *webhookTestContext) createEndpoint(t *testing.T, projectID, name string, enabled bool) *models.WebhookEndpoint {
	t.Helper()
	w := &models.WebhookEndpoint{
		ProjectID:       projectID,
		Name:            name,
		Enabled:         enabled,
		DefaultPriority: 2,
	}
	if err := wtc.webhookRepo.Create(targetOwnerContext(t), w); err != nil {
		t.Fatalf("create webhook endpoint: %v", err)
	}
	return w
}

func (wtc *webhookTestContext) createAgent(t *testing.T, name string) *models.Agent {
	t.Helper()
	a := &models.Agent{Name: name, SystemPrompt: "test agent", Enabled: true, SelectableAsPrimary: true}
	if err := wtc.agentRepo.Create(targetOwnerContext(t), a); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return a
}

func (wtc *webhookTestContext) createProjectAgent(t *testing.T, projectID, name string) *models.Agent {
	t.Helper()
	a := &models.Agent{
		Name:                name,
		SystemPrompt:        "test project agent",
		Scope:               models.AgentScopeProject,
		ProjectID:           projectID,
		Enabled:             true,
		SelectableAsPrimary: true,
	}
	if err := wtc.agentRepo.Create(targetOwnerContext(t), a); err != nil {
		t.Fatalf("create project agent: %v", err)
	}
	return a
}

func (wtc *webhookTestContext) expectEndpointAgent(t *testing.T, endpointID, want string) {
	t.Helper()
	w, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpointID)
	if err != nil || w == nil || w.AgentDefinitionID == nil || *w.AgentDefinitionID != want {
		t.Fatalf("expected webhook %s to have agent %q: %v", endpointID, want, err)
	}
}

func (wtc *webhookTestContext) expectSubmittedTasks(t *testing.T, count int) []models.Task {
	t.Helper()
	if wtc.handler.workerSvc == nil {
		t.Fatal("worker service is not configured")
	}

	submitted := make([]models.Task, 0, count)
	deadline := time.After(2 * time.Second)
	for len(submitted) < count {
		select {
		case task := <-wtc.handler.workerSvc.Submitted():
			submitted = append(submitted, task)
		case <-deadline:
			t.Fatalf("timed out waiting for %d worker submissions, got %d", count, len(submitted))
		}
	}
	select {
	case task := <-wtc.handler.workerSvc.Submitted():
		t.Fatalf("unexpected extra worker submission for task %s", task.ID)
	default:
	}
	return submitted
}

// jsonRequest makes a JSON request to the echo server with custom headers.
func (wtc *webhookTestContext) jsonRequest(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)
	return rec
}

func TestWebhookInbound_NotFound(t *testing.T) {
	wtc := newWebhookTestContext(t)
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/nonexistent", `{}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rec.Code)
	}
}

func TestWebhookInbound_Disabled(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Disabled").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "Disabled", false)

	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{}`,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for disabled endpoint, got %d", rec.Code)
	}
}

func TestWebhookInbound_AuthFail(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Auth").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "Auth", true)

	// Wrong secret
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{}`,
		map[string]string{"X-Webhook-Secret": "wrong-secret"})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for wrong secret, got %d", rec.Code)
	}

	// No auth header at all
	rec = wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for no auth, got %d", rec.Code)
	}
}

func TestWebhookInbound_InvalidJSON(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH JSON").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "JSONTest", true)

	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{not json}`,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid JSON, got %d", rec.Code)
	}
}

func TestWebhookInbound_TaskRepoNilReturnsInternalError(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Task Repo Nil").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "TaskRepoNil", true)

	// Simulate misconfigured handler dependency. Regression: should not panic.
	wtc.handler.taskRepo = nil

	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{"event_type":"incident.triggered"}`,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when task repo is nil, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"error":"internal error"`) {
		t.Fatalf("expected generic internal error body, got: %s", rec.Body.String())
	}
}

func TestWebhookInbound_CreatesOneActiveTask(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Task").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "CreateTask", true)

	payload := `{"event_type":"incident.triggered","summary":"Server on fire","source":"pagerduty"}`
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, payload,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d; body=%s", rec.Code, rec.Body.String())
	}

	// Verify response contains task info
	body := rec.Body.String()
	if !strings.Contains(body, `"category":"active"`) {
		t.Error("expected category=active in response")
	}
	if !strings.Contains(body, `"created_via":"webhook"`) {
		t.Error("expected created_via=webhook in response")
	}
	if !strings.Contains(body, `"task_id"`) {
		t.Error("expected task_id in response")
	}

	// Verify exactly one task was created
	tasks, err := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected exactly 1 task, got %d", len(tasks))
	}

	task := tasks[0]
	if task.Category != models.CategoryActive {
		t.Errorf("task category = %q, want %q", task.Category, models.CategoryActive)
	}
	if task.Status != models.StatusPending {
		t.Errorf("task status = %q, want %q", task.Status, models.StatusPending)
	}
	if task.CreatedVia != models.TaskOriginWebhook {
		t.Errorf("task created_via = %q, want %q", task.CreatedVia, models.TaskOriginWebhook)
	}
	if task.Priority != 2 {
		t.Errorf("task priority = %d, want 2", task.Priority)
	}
}

func TestBuildWebhookTaskTitle_NormalizesWhitespace(t *testing.T) {
	tests := []struct {
		name, endpointName, template, eventType, summary, want string
	}{
		{"missing both fields", "Ops", "{{event_type}} {{summary}}", "", "", "Ops"},
		{"event only", "Ops", "{{event_type}} {{summary}}", "alert", "", "alert"},
		{"summary only", "Ops", "{{event_type}} {{summary}}", "", "CPU high", "CPU high"},
		{"whitespace fields", "Ops", "{{event_type}} {{summary}}", " \t", "\n\t ", "Ops"},
		{"whitespace template", "Ops", " \t\n", "", "", "Ops"},
		{"default whitespace fields", "Ops", "", "\t ", " \n", "Ops"},
		{"default event only", "Ops", "", " alert ", "\t", "Ops: alert"},
		{"default summary only", "Ops", "", "\t", " CPU  high ", "Ops: CPU  high"},
		{"unnamed fallback", "", "{{event_type}} {{summary}}", "\t", " ", "Webhook"},
		{"whitespace name fallback", " \t", "{{name}}", "", "", "Webhook"},
		{"interior spacing", "Ops", " \t{{event_type}}  \t {{summary}}\n", "alert", "CPU  high", "alert  \t CPU  high"},
		{"field spacing preserved in template", "Ops", "{{event_type}} {{summary}}", " alert ", " CPU  high ", "alert   CPU  high"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := &models.WebhookEndpoint{Name: tt.endpointName, TitleTemplate: tt.template}
			if got := buildWebhookTaskTitle(endpoint, tt.eventType, tt.summary); got != tt.want {
				t.Fatalf("title = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWebhookInbound_NormalizesTitlesBeforeSuffixing(t *testing.T) {
	tests := []struct {
		name, template, payload, existingTitle string
		wantPromptLine                         string
		wantTitles                             []string
	}{
		{"missing fields", "{{event_type}} {{summary}}", `{"build":42}`, "", "Event: ; Summary: ", []string{"Ops", "Ops (2)"}},
		{"event only collides", "{{event_type}} {{summary}}", `{"event_type":"alert"}`, "alert", "Event: alert; Summary: ", []string{"alert (2)"}},
		{"summary only", "{{event_type}} {{summary}}", `{"summary":"CPU high"}`, "", "Event: ; Summary: CPU high", []string{"CPU high"}},
		{"whitespace fields", "{{event_type}} {{summary}}", `{"event_type":" \t","summary":"\t  "}`, "", "Event:  \t; Summary: \t  ", []string{"Ops", "Ops (2)"}},
		{"default whitespace fields", "", `{"event_type":" \t","summary":"\t  "}`, "", "Event:  \t; Summary: \t  ", []string{"Ops"}},
		{"interior spacing", "{{event_type}}  \t {{summary}}", `{"event_type":"alert","summary":"CPU  high"}`, "", "Event: alert; Summary: CPU  high", []string{"alert  \t CPU  high"}},
		{"empty summary", "", `{"summary":"","message":"Build 42 failed"}`, "", "Event: ; Summary: Build 42 failed", []string{"Ops: Build 42 failed"}},
		{"spaces before message", "", `{"summary":"  ","message":"Build 42 failed"}`, "", "Event: ; Summary: Build 42 failed", []string{"Ops: Build 42 failed"}},
		{"blank aliases before meaningful fields", "", `{"event_type":" ","action":"failed","summary":"\t","description":"\u2003","message":"  Build 42 failed  ","title":"later"}`, "", "Event: failed; Summary:   Build 42 failed  ", []string{"Ops: failed: Build 42 failed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wtc := newWebhookTestContext(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			project := wtc.CreateProject().WithName("WH Titles").Build()
			endpoint := wtc.createEndpoint(t, project.ID, "Ops", true)
			endpoint.TitleTemplate = tt.template
			endpoint.PromptTemplate = "Event: {{event_type}}; Summary: {{summary}}"
			if err := wtc.webhookRepo.Update(ctx, endpoint); err != nil {
				t.Fatalf("update endpoint: %v", err)
			}
			if tt.existingTitle != "" {
				task := &models.Task{ProjectID: project.ID, Title: tt.existingTitle, Category: models.CategoryActive, Status: models.StatusPending, Priority: 2}
				if err := wtc.taskRepo.Create(ctx, task); err != nil {
					t.Fatalf("create existing task: %v", err)
				}
			}
			for _, want := range tt.wantTitles {
				rec := wtc.jsonRequest(http.MethodPost, "/webhooks/inbound/"+endpoint.PathToken, tt.payload,
					map[string]string{"X-Webhook-Secret": endpoint.Secret})
				if rec.Code != http.StatusAccepted {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
				var response struct {
					TaskID string `json:"task_id"`
					Title  string `json:"title"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.Title != want {
					t.Fatalf("response title = %q, want %q", response.Title, want)
				}
				tasks, err := wtc.taskRepo.ListByProject(ctx, project.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, task := range tasks {
					if task.ID != response.TaskID {
						continue
					}
					found = true
					if task.Title != want {
						t.Errorf("saved title = %q, want %q", task.Title, want)
					}
					wantPrompt := tt.wantPromptLine + "\n\n"
					pretty, err := json.MarshalIndent(json.RawMessage(tt.payload), "", "  ")
					if err != nil {
						t.Fatal(err)
					}
					wantPrompt += "--- Webhook Payload (Raw JSON) ---\n```json\n" + string(pretty) + "\n```"
					if task.Prompt != wantPrompt {
						t.Errorf("prompt = %q, want %q", task.Prompt, wantPrompt)
					}
				}
				if !found {
					t.Fatal("response task was not persisted")
				}
			}
		})
	}
}

func TestBuildWebhookTaskTitleTruncatesAtUTF8Boundary(t *testing.T) {
	tests := []struct {
		name    string
		summary string
		want    string
	}{
		{
			name:    "three-byte rune at limit",
			summary: strings.Repeat("界", 27),
			want:    strings.Repeat("界", 26) + "...",
		},
		{
			name:    "four-byte rune crosses limit",
			summary: strings.Repeat("a", 78) + "🙂tail",
			want:    strings.Repeat("a", 78) + "...",
		},
		{
			name:    "long ASCII summary",
			summary: strings.Repeat("a", 81),
			want:    strings.Repeat("a", 80) + "...",
		},
		{
			name:    "short multi-byte summary",
			summary: "你好",
			want:    "你好",
		},
	}

	endpoint := &models.WebhookEndpoint{Name: "Test"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildWebhookTaskTitle(endpoint, "", tt.summary)
			want := "Test: " + tt.want
			if got != want {
				t.Fatalf("buildWebhookTaskTitle() = %q, want %q", got, want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("buildWebhookTaskTitle() returned invalid UTF-8: %q", got)
			}
		})
	}
}

func TestBuildWebhookTaskTitle_SpacedPlaceholdersAreResolved(t *testing.T) {
	endpoint := &models.WebhookEndpoint{Name: "Ops", TitleTemplate: "{{ event_type }}: {{ summary }} ({{name}})"}
	got := buildWebhookTaskTitle(endpoint, "alert", "CPU 100%")
	want := "alert: CPU 100% (Ops)"
	if got != want {
		t.Fatalf("buildWebhookTaskTitle() = %q, want %q", got, want)
	}
	if strings.Contains(got, "{{") {
		t.Fatalf("buildWebhookTaskTitle() left unresolved placeholder: %q", got)
	}
}

func TestBuildWebhookTaskPrompt_SpacedPlaceholdersAreResolved(t *testing.T) {
	endpoint := &models.WebhookEndpoint{Name: "Ops", PromptTemplate: "Handle this {{ event_type }} from {{ name }}: {{ summary }}"}
	got := buildWebhookTaskPrompt(endpoint, "alert", "CPU 100%", "{}")
	want := "Handle this alert from Ops: CPU 100%\n\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("buildWebhookTaskPrompt() = %q, want prefix %q", got, want)
	}
	if strings.Contains(got, "{{") {
		t.Fatalf("buildWebhookTaskPrompt() left unresolved placeholder: %q", got)
	}
}

func TestWebhookInbound_LongUnicodeSummaryPreservesTaskTitleUTF8(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Unicode Summary").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "Unicode", true)

	payload, err := json.Marshal(map[string]string{"summary": strings.Repeat("界", 27)})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, string(payload),
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d; body=%s", rec.Code, rec.Body.String())
	}

	tasks, err := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected exactly one task, got %d", len(tasks))
	}
	want := "Unicode: " + strings.Repeat("界", 26) + "..."
	if tasks[0].Title != want {
		t.Fatalf("task title = %q, want %q", tasks[0].Title, want)
	}
	if !utf8.ValidString(tasks[0].Title) {
		t.Fatalf("task title contains invalid UTF-8: %q", tasks[0].Title)
	}
}

func TestWebhookInbound_DuplicatePayloadCreatesSecondTask(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Duplicate Incident").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "payments-api", true)

	payload := `{
		"event_type":"incident.triggered",
		"summary":"Nil pointer exception in /Users/dubee/go/src/github.com/openvibely/openvibely/tmp/npe_main.go",
		"severity":"critical",
		"source":"pagerduty",
		"service":{"name":"payments-api","environment":"production"},
		"incident":{"id":"P123456","status":"triggered"}
	}`

	rec1 := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, payload,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first webhook: expected 202, got %d; body=%s", rec1.Code, rec1.Body.String())
	}

	rec2 := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, payload,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("second webhook: expected 202, got %d; body=%s", rec2.Code, rec2.Body.String())
	}

	submitted := wtc.expectSubmittedTasks(t, 2)
	if submitted[0].ID == submitted[1].ID {
		t.Fatalf("expected two distinct worker submissions, both used task %s", submitted[0].ID)
	}

	tasks, err := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
	if tasks[0].Title == tasks[1].Title {
		t.Fatalf("expected unique task titles, both were %q", tasks[0].Title)
	}
}

func TestCreateWebhookTaskWithUniqueTitle_BeyondHundredCollisions(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Title Exhaustion").Build()
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	const base = "Database unavailable"
	existing := map[string]bool{base: true}
	for i := 2; i <= 100; i++ {
		existing[fmt.Sprintf("%s (%d)", base, i)] = true
	}
	for title := range existing {
		if err := wtc.taskRepo.Create(ctx, &models.Task{
			ProjectID: project.ID,
			Title:     title,
			Category:  models.CategoryActive,
			Status:    models.StatusPending,
			Priority:  2,
		}); err != nil {
			t.Fatalf("seed task %q: %v", title, err)
		}
	}

	task := &models.Task{
		ProjectID: project.ID,
		Title:     base,
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Priority:  2,
	}
	agent := wtc.createAgent(t, "Title Collision Agent")
	task.Prompt = "test"
	if err := createWebhookTaskWithUniqueTitle(task, func() error {
		return wtc.handler.taskSvc.CreateWithGoalAndCallback(ctx, task, "", func(tx persistence.Tx) error {
			return wtc.webhookRepo.SetTaskAgentAssignmentsInTx(ctx, tx, task.ID, []string{agent.ID})
		})
	}); err != nil {
		t.Fatalf("expected no error creating task beyond 100 title collisions, got: %v", err)
	}
	if existing[task.Title] {
		t.Fatalf("expected a new unique title, got colliding title %q", task.Title)
	}
	if task.ID == "" {
		t.Fatalf("expected created task to have an ID")
	}
	assignments, err := wtc.stores.Fixtures.TaskAgentAssignments(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(assignments) != 1 || assignments[0].AgentDefinitionID != agent.ID {
		t.Fatalf("expected agent %s after title retries, got %+v", agent.ID, assignments)
	}
}

// seedWebhookTitleCollisions creates 100 tasks occupying the base title and suffixes (2)-(100).
func seedWebhookTitleCollisions(t *testing.T, wtc *webhookTestContext, projectID, base string) map[string]bool {
	t.Helper()
	existing := map[string]bool{base: true}
	for i := 2; i <= 100; i++ {
		existing[fmt.Sprintf("%s (%d)", base, i)] = true
	}
	for title := range existing {
		if err := wtc.taskRepo.Create(targetOwnerContext(t), &models.Task{
			ProjectID: projectID,
			Title:     title,
			Category:  models.CategoryActive,
			Status:    models.StatusPending,
			Priority:  2,
		}); err != nil {
			t.Fatalf("seed task %q: %v", title, err)
		}
	}
	return existing
}

func TestWebhookInbound_AcceptsEventBeyondHundredTitleCollisions(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Inbound Exhaustion").Build()
	const base = "Database unavailable"
	existing := seedWebhookTitleCollisions(t, wtc, project.ID, base)

	endpoint := &models.WebhookEndpoint{
		ProjectID:       project.ID,
		Name:            "monitor",
		Enabled:         true,
		DefaultPriority: 2,
		TitleTemplate:   "{{summary}}",
	}
	if err := wtc.webhookRepo.Create(targetOwnerContext(t), endpoint); err != nil {
		t.Fatalf("create webhook endpoint: %v", err)
	}

	payload := fmt.Sprintf(`{"event_type":"alert.fired","summary":%q}`, base)
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, payload,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for event beyond 100 title collisions, got %d; body=%s", rec.Code, rec.Body.String())
	}

	submitted := wtc.expectSubmittedTasks(t, 1)
	if existing[submitted[0].Title] {
		t.Fatalf("expected a distinct title, got colliding title %q", submitted[0].Title)
	}
}

// failingTaskStore returns a fixed non-duplicate error from Create and counts calls.
type failingTaskStore struct {
	persistence.TaskStore
	err   error
	calls int
}

func (f *failingTaskStore) Create(ctx context.Context, task *models.Task) error {
	f.calls++
	return f.err
}

func TestCreateWebhookTaskWithUniqueTitle_NonDuplicateErrorReturnsImmediately(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Non Duplicate Error").Build()
	store := &failingTaskStore{TaskStore: wtc.handler.taskRepo, err: errors.New("disk I/O failure")}
	wtc.handler.taskRepo = store

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Database unavailable",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Priority:  2,
	}
	err := createWebhookTaskWithUniqueTitle(task, func() error { return store.Create(context.Background(), task) })
	if !errors.Is(err, store.err) {
		t.Fatalf("expected repository error to be returned, got %v", err)
	}
	if store.calls != 1 {
		t.Fatalf("expected a single Create attempt for non-duplicate error, got %d", store.calls)
	}
	if task.Title != "Database unavailable" {
		t.Fatalf("expected title to stay unchanged, got %q", task.Title)
	}
}

func TestWebhookInbound_PayloadEmbeddedInPrompt(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Prompt").Build()

	w := &models.WebhookEndpoint{
		ProjectID:          project.ID,
		Name:               "PromptTest",
		Enabled:            true,
		SystemInstructions: "You are an incident responder.",
		PromptTemplate:     "Handle this {{event_type}} event.",
		DefaultPriority:    1,
	}
	if err := wtc.webhookRepo.Create(targetOwnerContext(t), w); err != nil {
		t.Fatalf("Create: %v", err)
	}

	payload := `{"event_type":"alert","summary":"CPU 100%"}`
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+w.PathToken, payload,
		map[string]string{"X-Webhook-Secret": w.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d; body=%s", rec.Code, rec.Body.String())
	}

	tasks, _ := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}

	prompt := tasks[0].Prompt
	if !strings.Contains(prompt, "You are an incident responder.") {
		t.Error("expected system instructions in prompt")
	}
	if !strings.Contains(prompt, "Handle this alert event.") {
		t.Error("expected prompt template with event_type substituted")
	}
	if !strings.Contains(prompt, `"event_type"`) {
		t.Error("expected raw JSON payload in prompt")
	}
	if !strings.Contains(prompt, "Webhook Payload") {
		t.Error("expected payload section header in prompt")
	}
}

func TestChannelsUI_WebhookAgentPickerIsProjectScoped(t *testing.T) {
	wtc := newWebhookTestContext(t)
	projectA := wtc.CreateProject().WithName("Webhook Project A").Build()
	projectB := wtc.CreateProject().WithName("Webhook Project B").Build()

	globalAgent := wtc.createAgent(t, "Global Webhook Agent")
	projectAAgent := wtc.createProjectAgent(t, projectA.ID, "Project A Webhook Agent")
	projectBAgent := wtc.createProjectAgent(t, projectB.ID, "Project B Webhook Agent")

	rec := wtc.HTMX().Get("/tasks/new?agent_options=1&project_id=" + projectA.ID).Execute()
	wtc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, globalAgent.ID) {
		t.Fatalf("global agent %q missing from project A webhook picker", globalAgent.ID)
	}
	if !strings.Contains(body, projectAAgent.ID) {
		t.Fatalf("project A agent %q missing from project A webhook picker", projectAAgent.ID)
	}
	if strings.Contains(body, projectBAgent.ID) {
		t.Fatalf("project B agent %q leaked into project A webhook picker", projectBAgent.ID)
	}
}

func TestWebhookCRUD_RejectsUnavailableAgentsWithoutMutation(t *testing.T) {
	wtc := newWebhookTestContext(t)
	projectA := wtc.CreateProject().WithName("Webhook Assignment A").Build()
	projectB := wtc.CreateProject().WithName("Webhook Assignment B").Build()

	validAgent := wtc.createAgent(t, "Valid Webhook Agent")
	foreignAgent := wtc.createProjectAgent(t, projectB.ID, "Foreign Webhook Agent")
	disabledAgent := wtc.createAgent(t, "Disabled Webhook Agent")
	disabledAgent.Enabled = false
	if err := wtc.agentRepo.Update(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), disabledAgent); err != nil {
		t.Fatalf("disable agent: %v", err)
	}
	nonSelectableAgent := wtc.createAgent(t, "Non-selectable Webhook Agent")
	nonSelectableAgent.SelectableAsPrimary = false
	if err := wtc.agentRepo.Update(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), nonSelectableAgent); err != nil {
		t.Fatalf("make agent non-selectable: %v", err)
	}
	archivedAgent := wtc.createAgent(t, "Archived Webhook Agent")
	archivedAgent.GeneratedStatus = models.AgentStatusArchived
	if err := wtc.agentRepo.Update(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), archivedAgent); err != nil {
		t.Fatalf("archive agent: %v", err)
	}

	createForm := url.Values{
		"project_id": {projectA.ID},
		"name":       {"Rejected Webhook"},
		"agent_ids":  {foreignAgent.ID},
	}
	createReq := httptest.NewRequest("POST", "/channels/webhooks?project_id="+projectA.ID, strings.NewReader(createForm.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusBadRequest {
		t.Fatalf("foreign create: expected 400, got %d; body=%s", createRec.Code, createRec.Body.String())
	}
	createdWebhooks, err := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), projectA.ID)
	if err != nil {
		t.Fatalf("list project A webhooks after rejected create: %v", err)
	}
	if len(createdWebhooks) != 0 {
		t.Fatalf("rejected create persisted %d webhook(s)", len(createdWebhooks))
	}

	endpoint := wtc.createEndpoint(t, projectA.ID, "Original Webhook", true)
	endpoint.AgentDefinitionID = &validAgent.ID
	if err := wtc.webhookRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("set initial endpoint agent: %v", err)
	}
	for _, testCase := range []struct {
		name    string
		agentID string
	}{
		{name: "foreign", agentID: foreignAgent.ID},
		{name: "unknown", agentID: "missing-webhook-agent"},
		{name: "disabled", agentID: disabledAgent.ID},
		{name: "archived", agentID: archivedAgent.ID},
		{name: "non-selectable", agentID: nonSelectableAgent.ID},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			updateForm := url.Values{
				"name":                {"Should Not Save"},
				"enabled":             {"true"},
				"agent_definition_id": {testCase.agentID},
			}
			updateReq := httptest.NewRequest("PUT", "/channels/webhooks/"+endpoint.ID+"?project_id="+projectA.ID, strings.NewReader(updateForm.Encode()))
			updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			updateRec := httptest.NewRecorder()
			wtc.echo.ServeHTTP(updateRec, updateReq)
			if updateRec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d; body=%s", updateRec.Code, updateRec.Body.String())
			}

			updated, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint.ID)
			if err != nil {
				t.Fatalf("get endpoint after rejected update: %v", err)
			}
			if updated == nil || updated.Name != endpoint.Name {
				t.Fatalf("rejected update changed endpoint: %#v", updated)
			}
			wtc.expectEndpointAgent(t, endpoint.ID, validAgent.ID)
		})
	}
}

func TestWebhookInboundAndTest_RejectIncompatibleLegacyAssignment(t *testing.T) {
	wtc := newWebhookTestContext(t)
	projectA := wtc.CreateProject().WithName("Legacy Webhook A").Build()
	projectB := wtc.CreateProject().WithName("Legacy Webhook B").Build()
	foreignAgent := wtc.createProjectAgent(t, projectB.ID, "Legacy Foreign Agent")
	endpoint := wtc.createEndpoint(t, projectA.ID, "Legacy Assignment Webhook", true)
	endpoint.AgentDefinitionID = &foreignAgent.ID
	if err := wtc.webhookRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("seed legacy endpoint assignment: %v", err)
	}

	inboundRec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{"event_type":"legacy"}`,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if inboundRec.Code == http.StatusAccepted {
		t.Fatalf("inbound accepted incompatible legacy assignment: %s", inboundRec.Body.String())
	}

	testReq := httptest.NewRequest("POST", "/channels/webhooks/"+endpoint.ID+"/test?project_id="+endpoint.ProjectID, nil)
	testRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(testRec, testReq)
	if testRec.Code == http.StatusAccepted {
		t.Fatalf("test accepted incompatible legacy assignment: %s", testRec.Body.String())
	}

	tasks, err := wtc.taskRepo.ListByProject(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), projectA.ID, "")
	if err != nil {
		t.Fatalf("list tasks after rejected legacy assignment: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("incompatible legacy assignment created %d task(s)", len(tasks))
	}
	wtc.expectEndpointAgent(t, endpoint.ID, foreignAgent.ID)
}

func TestWebhookInbound_PrimaryAgentMapping(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Agent").Build()
	agent1 := wtc.createAgent(t, "Primary Agent")

	endpoint := wtc.createEndpoint(t, project.ID, "AgentMap", true)

	endpoint.AgentDefinitionID = &agent1.ID
	if err := wtc.webhookRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("Update endpoint agent: %v", err)
	}

	payload := `{"event_type":"test"}`
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, payload,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d; body=%s", rec.Code, rec.Body.String())
	}

	tasks, _ := wtc.taskRepo.ListByProject(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID, "")
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}

	task := tasks[0]
	if task.AgentDefinitionID == nil {
		t.Fatal("expected non-nil AgentDefinitionID")
	}
	if *task.AgentDefinitionID != agent1.ID {
		t.Errorf("primary agent = %q, want %q", *task.AgentDefinitionID, agent1.ID)
	}
}

func TestWebhookInbound_TaskAgentAssignmentsPersisted(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Assignments").Build()
	agent1 := wtc.createAgent(t, "First")

	endpoint := wtc.createEndpoint(t, project.ID, "AssignTest", true)
	endpoint.AgentDefinitionID = &agent1.ID
	if err := wtc.webhookRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("Update endpoint agent: %v", err)
	}

	payload := `{"event_type":"deploy"}`
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, payload,
		map[string]string{"X-Webhook-Secret": endpoint.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec.Code)
	}

	tasks, _ := wtc.taskRepo.ListByProject(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID, "")
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task")
	}

	assignments, err := wtc.stores.Fixtures.TaskAgentAssignments(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), tasks[0].ID)
	if err != nil {
		t.Fatalf("GetTaskAgentAssignments: %v", err)
	}
	if len(assignments) != 1 {
		t.Fatalf("expected 1 task agent assignment, got %d", len(assignments))
	}
	if assignments[0].AgentDefinitionID != agent1.ID {
		t.Errorf("first assignment = %q, want %q", assignments[0].AgentDefinitionID, agent1.ID)
	}

}

func TestWebhookDetail_ReturnsFullEditPayloadAndSelectedAgent(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Detail").Build()
	otherProject := wtc.CreateProject().WithName("WH Detail Other").Build()
	agent2 := wtc.createAgent(t, "Agent Two")

	endpoint := &models.WebhookEndpoint{
		ProjectID:          project.ID,
		Name:               "Detailed Hook",
		Enabled:            true,
		SystemInstructions: "Full system instructions",
		TitleTemplate:      "Incident: {{summary}}",
		PromptTemplate:     "Payload: {{payload}}",
		DefaultPriority:    4,
	}
	if err := wtc.webhookRepo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("create webhook endpoint: %v", err)
	}
	endpoint.AgentDefinitionID = &agent2.ID
	if err := wtc.webhookRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("set endpoint agents: %v", err)
	}

	req := httptest.NewRequest("GET", "/channels/webhooks/"+endpoint.ID+"?project_id="+project.ID, nil)
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: expected 200, got %d; body=%s", rec.Code, rec.Body.String())
	}

	var detail webhookDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail response: %v", err)
	}
	if detail.ID != endpoint.ID || detail.ProjectID != project.ID || detail.Name != endpoint.Name || !detail.Enabled {
		t.Fatalf("detail returned wrong identity fields: %#v", detail)
	}
	if detail.Secret != endpoint.Secret || detail.SystemInstructions != endpoint.SystemInstructions || detail.TitleTemplate != endpoint.TitleTemplate || detail.PromptTemplate != endpoint.PromptTemplate || detail.DefaultPriority != endpoint.DefaultPriority {
		t.Fatalf("detail missing full edit payload: %#v", detail)
	}
	if detail.AgentDefinitionID == nil || *detail.AgentDefinitionID != agent2.ID {
		t.Fatalf("expected selected agent %s", agent2.ID)
	}

	crossProjectReq := httptest.NewRequest("GET", "/channels/webhooks/"+endpoint.ID+"?project_id="+otherProject.ID, nil)
	crossProjectRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(crossProjectRec, crossProjectReq)
	if crossProjectRec.Code != http.StatusNotFound {
		t.Fatalf("cross-project detail: expected 404, got %d; body=%s", crossProjectRec.Code, crossProjectRec.Body.String())
	}
}

func TestWebhookPreviewCredentials(t *testing.T) {
	w := newWebhookTestContext(t)
	project := w.CreateProject().WithName("Preview").Build()
	token, secret := strings.Repeat("ab", 16), strings.Repeat("cd", 32)
	inbound := func() int {
		return w.jsonRequest("POST", "/webhooks/inbound/"+token, `{}`, map[string]string{"X-Webhook-Secret": secret}).Code
	}
	create := func(pathToken, signingSecret string) int {
		form := url.Values{"name": {"Preview"}, "enabled": {"on"}, "path_token": {pathToken}, "secret": {signingSecret}}
		req := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		w.echo.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, pair := range [][2]string{{token, ""}, {"", secret}, {strings.Repeat("/", 32), secret}, {token, "short"}} {
		if code := create(pair[0], pair[1]); code != http.StatusBadRequest {
			t.Fatalf("invalid credential pair returned %d", code)
		}
	}
	if code := inbound(); code != http.StatusNotFound {
		t.Fatalf("unsaved webhook returned %d", code)
	}
	if code := create(token, secret); code != http.StatusCreated {
		t.Fatalf("save returned %d", code)
	}
	if code := inbound(); code != http.StatusAccepted {
		t.Fatalf("delivery with preview credentials returned %d", code)
	}
}

func TestWebhookCRUD_CreateViaForm(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH CRUD").Build()
	agent1 := wtc.createAgent(t, "Agent One")
	agent2 := wtc.createProjectAgent(t, project.ID, "Agent Two")

	form := url.Values{
		"name":                {"My Webhook"},
		"system_instructions": {"You handle alerts"},
		"default_priority":    {"1"},
		"agent_ids":           {agent1.ID, agent2.ID},
	}
	req := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d; body=%s", rec.Code, rec.Body.String())
	}

	webhooks, _ := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
	if len(webhooks) != 1 {
		t.Fatalf("expected 1 webhook, got %d", len(webhooks))
	}
	if webhooks[0].Name != "My Webhook" {
		t.Errorf("name = %q, want My Webhook", webhooks[0].Name)
	}
	wtc.expectEndpointAgent(t, webhooks[0].ID, agent1.ID)
}

func TestWebhookCRUD_CreatePreservesEnabledFormValue(t *testing.T) {
	tests := []struct {
		name         string
		enabledValue string
		wantEnabled  bool
	}{
		{name: "omitted", wantEnabled: false},
		{name: "true", enabledValue: "true", wantEnabled: true},
		{name: "one", enabledValue: "1", wantEnabled: true},
		{name: "on", enabledValue: "on", wantEnabled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wtc := newWebhookTestContext(t)
			project := wtc.CreateProject().WithName("WH Enabled Form").Build()

			form := url.Values{
				"name": {"Form Webhook " + tt.name},
			}
			if tt.enabledValue != "" {
				form.Set("enabled", tt.enabledValue)
			}
			req := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			wtc.echo.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create: expected 201, got %d; body=%s", rec.Code, rec.Body.String())
			}

			webhooks, err := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
			if err != nil {
				t.Fatalf("ListByProject: %v", err)
			}
			if len(webhooks) != 1 {
				t.Fatalf("expected 1 webhook, got %d", len(webhooks))
			}
			created, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), webhooks[0].ID)
			if err != nil || created == nil {
				t.Fatalf("GetByID after create: %v", err)
			}
			if created.Enabled != tt.wantEnabled {
				t.Fatalf("created webhook Enabled = %t, want %t", created.Enabled, tt.wantEnabled)
			}

			if !tt.wantEnabled {
				channelsRec := wtc.HTMX().Get("/channels?project_id=" + project.ID).Execute()
				wtc.Assert(channelsRec).StatusCode(http.StatusOK)
				card := webhookCardSectionByName(channelsRec.Body.String(), created.Name)
				if !strings.Contains(card, `badge badge-sm badge-ghost">Disabled`) {
					t.Fatalf("expected disabled webhook card badge, got %q", card)
				}
			}

			payload := `{"event_type":"form_test","summary":"Form webhook event"}`
			mac := hmac.New(sha256.New, []byte(created.Secret))
			mac.Write([]byte(payload))
			sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
			inboundRec := wtc.jsonRequest("POST", "/webhooks/inbound/"+created.PathToken, payload,
				map[string]string{"X-Hub-Signature-256": sig})

			tasks, err := wtc.taskRepo.ListByProject(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID, "")
			if err != nil {
				t.Fatalf("ListByProject tasks: %v", err)
			}
			if !tt.wantEnabled {
				if inboundRec.Code != http.StatusForbidden {
					t.Fatalf("disabled inbound: expected 403, got %d; body=%s", inboundRec.Code, inboundRec.Body.String())
				}
				if len(tasks) != 0 {
					t.Fatalf("disabled inbound created %d tasks, want 0", len(tasks))
				}
				select {
				case submitted := <-wtc.handler.workerSvc.Submitted():
					t.Fatalf("disabled inbound submitted task %s", submitted.ID)
				default:
				}
				return
			}

			if inboundRec.Code != http.StatusAccepted {
				t.Fatalf("enabled inbound: expected 202, got %d; body=%s", inboundRec.Code, inboundRec.Body.String())
			}
			if len(tasks) != 1 {
				t.Fatalf("enabled inbound created %d tasks, want 1", len(tasks))
			}
			wtc.expectSubmittedTasks(t, 1)
		})
	}
}

func TestWebhookCRUD_CreateAndUpdateNormalizeEditableFieldsAndAgents(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Form Parity").Build()
	agent1 := wtc.createAgent(t, "Agent One")
	agent2 := wtc.createProjectAgent(t, project.ID, "Agent Two")
	agent3 := wtc.createAgent(t, "Agent Three")

	createForm := url.Values{
		"project_id":          {project.ID},
		"name":                {"  Created Hook  "},
		"git_auto_action":     {models.GitCreatePR},
		"merge_target_branch": {" develop "},
		"enabled":             {"true"},
		"system_instructions": {"  Created system  "},
		"default_priority":    {"4"},
		"title_template":      {"  Created {{summary}}  "},
		"prompt_template":     {"  Created prompt  "},
		"agent_ids":           {agent1.ID + "," + agent2.ID, agent2.ID + "," + agent3.ID},
	}
	createReq := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(createForm.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d; body=%s", createRec.Code, createRec.Body.String())
	}

	webhooks, err := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(webhooks) != 1 {
		t.Fatalf("expected 1 webhook, got %d", len(webhooks))
	}
	created := webhooks[0]
	if created.Name != "Created Hook" || !created.Enabled || created.SystemInstructions != "Created system" || created.TitleTemplate != "Created {{summary}}" || created.PromptTemplate != "Created prompt" || created.DefaultPriority != 4 || created.GitAutoAction != models.GitCreatePR || created.MergeTargetBranch != "develop" {
		t.Fatalf("created webhook fields were not normalized/persisted: %#v", created)
	}
	if created.PathToken == "" || created.Secret == "" {
		t.Fatalf("created webhook missing generated token/secret: %#v", created)
	}
	wtc.expectEndpointAgent(t, created.ID, agent1.ID)

	updateForm := url.Values{
		"name":                {"  Updated Hook  "},
		"system_instructions": {"  Updated system  "},
		"default_priority":    {"3"},
		"title_template":      {"  Updated {{event_type}}  "},
		"prompt_template":     {"  Updated prompt  "},
		"agent_definition_id": {agent3.ID},
	}
	updateReq := httptest.NewRequest("PUT", "/channels/webhooks/"+created.ID+"?project_id="+created.ProjectID, strings.NewReader(updateForm.Encode()))
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updateRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update: expected 200, got %d; body=%s", updateRec.Code, updateRec.Body.String())
	}

	updated, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), created.ID)
	if err != nil || updated == nil {
		t.Fatalf("GetByID after update: %v", err)
	}
	if updated.Name != "Updated Hook" || updated.Enabled || updated.SystemInstructions != "Updated system" || updated.TitleTemplate != "Updated {{event_type}}" || updated.PromptTemplate != "Updated prompt" || updated.DefaultPriority != 3 {
		t.Fatalf("updated webhook fields were not normalized/persisted: %#v", updated)
	}
	if updated.PathToken != created.PathToken || updated.Secret != created.Secret {
		t.Fatalf("update changed generated token/secret: before=%#v after=%#v", created, updated)
	}
	wtc.expectEndpointAgent(t, updated.ID, agent3.ID)
}

func TestWebhookCRUD_BlankNameLifecycleBehavior(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Blank Names").Build()

	createForm := url.Values{
		"project_id": {project.ID},
		"name":       {"   "},
	}
	createReq := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(createForm.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create blank name: expected 201, got %d; body=%s", createRec.Code, createRec.Body.String())
	}
	webhooks, err := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(webhooks) != 1 {
		t.Fatalf("expected 1 webhook, got %d", len(webhooks))
	}
	if webhooks[0].Name != "New Webhook" {
		t.Fatalf("blank create name = %q, want New Webhook", webhooks[0].Name)
	}

	existing := wtc.createEndpoint(t, project.ID, "Keep Existing Name", true)
	updateForm := url.Values{
		"name":             {"   "},
		"default_priority": {"2"},
	}
	updateReq := httptest.NewRequest("PUT", "/channels/webhooks/"+existing.ID+"?project_id="+existing.ProjectID, strings.NewReader(updateForm.Encode()))
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updateRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update blank name: expected 200, got %d; body=%s", updateRec.Code, updateRec.Body.String())
	}
	updated, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), existing.ID)
	if err != nil || updated == nil {
		t.Fatalf("GetByID after blank name update: %v", err)
	}
	if updated.Name != "Keep Existing Name" {
		t.Fatalf("blank update name = %q, want existing name preserved", updated.Name)
	}
}

// TestWebhookCRUD_DefaultPriorityMatchesCanonicalScale proves the webhook
// Default Priority dropdown options persist on the canonical task priority
// scale (1=Low, 2=Normal, 3=High, 4=Urgent) for both create and update.
func TestWebhookCRUD_DefaultPriorityMatchesCanonicalScale(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Priority Scale").Build()

	for _, want := range []int{1, 2, 3, 4} {
		form := url.Values{
			"project_id":       {project.ID},
			"name":             {"Priority Hook"},
			"default_priority": {strconv.Itoa(want)},
		}
		req := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		wtc.echo.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create priority=%d: expected 201, got %d; body=%s", want, rec.Code, rec.Body.String())
		}

		webhooks, _ := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
		var created *models.WebhookEndpoint
		for i := range webhooks {
			if webhooks[i].DefaultPriority == want {
				created = &webhooks[i]
			}
		}
		if created == nil {
			t.Fatalf("expected a created webhook with DefaultPriority=%d, got %#v", want, webhooks)
		}

		// Now update it to a different value on the canonical scale and confirm
		// the persisted value matches exactly (no inversion/remapping).
		other := want%4 + 1
		updateForm := url.Values{
			"name":             {"Priority Hook Updated"},
			"default_priority": {strconv.Itoa(other)},
		}
		updateReq := httptest.NewRequest("PUT", "/channels/webhooks/"+created.ID+"?project_id="+created.ProjectID, strings.NewReader(updateForm.Encode()))
		updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		updateRec := httptest.NewRecorder()
		wtc.echo.ServeHTTP(updateRec, updateReq)
		if updateRec.Code != http.StatusOK {
			t.Fatalf("update priority=%d: expected 200, got %d; body=%s", other, updateRec.Code, updateRec.Body.String())
		}

		updated, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), created.ID)
		if err != nil || updated == nil {
			t.Fatalf("GetByID after update: %v", err)
		}
		if updated.DefaultPriority != other {
			t.Errorf("updated DefaultPriority = %d, want %d", updated.DefaultPriority, other)
		}
	}
}

// TestWebhookCRUD_BlankDefaultPriorityDoesNotProduceLegacyZero proves blank/omitted
// default_priority form submissions never resolve to the legacy no-badge value 0.
func TestWebhookCRUD_BlankDefaultPriorityDoesNotProduceLegacyZero(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Priority Blank").Build()

	// Create with default_priority omitted entirely.
	createForm := url.Values{
		"project_id": {project.ID},
		"name":       {"Blank Priority Hook"},
	}
	req := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(createForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d; body=%s", rec.Code, rec.Body.String())
	}

	webhooks, _ := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
	if len(webhooks) != 1 {
		t.Fatalf("expected 1 webhook, got %d", len(webhooks))
	}
	if webhooks[0].DefaultPriority == 0 {
		t.Fatalf("blank default_priority resolved to legacy no-badge 0")
	}
	if webhooks[0].DefaultPriority != 1 {
		t.Errorf("blank default_priority = %d, want the sane default (1, Low)", webhooks[0].DefaultPriority)
	}

	// Update with default_priority sent as an explicit blank string.
	updateForm := url.Values{
		"name":             {"Blank Priority Hook"},
		"default_priority": {""},
	}
	updateReq := httptest.NewRequest("PUT", "/channels/webhooks/"+webhooks[0].ID+"?project_id="+webhooks[0].ProjectID, strings.NewReader(updateForm.Encode()))
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updateRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update: expected 200, got %d; body=%s", updateRec.Code, updateRec.Body.String())
	}

	updated, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), webhooks[0].ID)
	if err != nil || updated == nil {
		t.Fatalf("GetByID after update: %v", err)
	}
	if updated.DefaultPriority == 0 {
		t.Fatalf("blank default_priority on update resolved to legacy no-badge 0")
	}
	if updated.DefaultPriority != 1 {
		t.Errorf("blank default_priority on update = %d, want the sane default (1, Low)", updated.DefaultPriority)
	}
}

// TestWebhookInbound_UrgentDefaultPriorityProducesCanonicalUrgentTask proves a
// webhook configured with the canonical "Urgent" (4) default priority creates
// a task that renders the Urgent badge and sorts above lower-priority tasks.
func TestWebhookInbound_UrgentDefaultPriorityProducesCanonicalUrgentTask(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Urgent Priority").Build()

	w := &models.WebhookEndpoint{
		ProjectID:       project.ID,
		Name:            "UrgentHook",
		Enabled:         true,
		DefaultPriority: 4, // Urgent on the canonical scale.
	}
	if err := wtc.webhookRepo.Create(targetOwnerContext(t), w); err != nil {
		t.Fatalf("Create: %v", err)
	}

	payload := `{"event_type":"incident.triggered","summary":"Everything is down"}`
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+w.PathToken, payload,
		map[string]string{"X-Webhook-Secret": w.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d; body=%s", rec.Code, rec.Body.String())
	}

	tasks, err := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Priority != 4 {
		t.Fatalf("task priority = %d, want 4 (canonical Urgent)", tasks[0].Priority)
	}
	if components.PriorityLabel(tasks[0].Priority) != "Urgent" {
		t.Fatalf("PriorityLabel(%d) = %q, want Urgent", tasks[0].Priority, components.PriorityLabel(tasks[0].Priority))
	}
}

// TestWebhookInbound_LegacyZeroDefaultPriorityDoesNotProduceNoBadgeTask proves
// an existing webhook endpoint with a stored legacy DefaultPriority=0 does not
// silently produce a badge-less, bottom-sorted task.
func TestWebhookInbound_LegacyZeroDefaultPriorityDoesNotProduceNoBadgeTask(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Legacy Zero Priority").Build()

	w := &models.WebhookEndpoint{
		ProjectID:       project.ID,
		Name:            "LegacyZeroHook",
		Enabled:         true,
		DefaultPriority: 0, // legacy stored value from before the scale fix.
	}
	if err := wtc.webhookRepo.Create(targetOwnerContext(t), w); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Force the legacy value past repository-level validation, if any, by
	// writing it directly so this test exercises a genuinely stored 0.
	if err := wtc.stores.Fixtures.SetLegacyWebhookPriority(targetOwnerContext(t), w.ID, 0); err != nil {
		t.Fatalf("force legacy default_priority=0: %v", err)
	}

	payload := `{"event_type":"incident.triggered","summary":"Legacy priority event"}`
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+w.PathToken, payload,
		map[string]string{"X-Webhook-Secret": w.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d; body=%s", rec.Code, rec.Body.String())
	}

	tasks, err := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Priority == 0 {
		t.Fatalf("legacy stored DefaultPriority=0 produced a badge-less, bottom-sorted task")
	}
	if components.PriorityLabel(tasks[0].Priority) == "" {
		t.Fatalf("legacy stored DefaultPriority=0 produced a task with no priority badge")
	}
}

func TestWebhookCRUD_HTMXMutationsTriggerChannelsRefresh(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH HTMX Refresh").Build()

	createForm := url.Values{
		"project_id":          {project.ID},
		"name":                {"Created Hook"},
		"system_instructions": {"Handle created hooks"},
		"default_priority":    {"1"},
	}
	createReq := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(createForm.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createReq.Header.Set("HX-Request", "true")
	createRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create: expected 200, got %d; body=%s", createRec.Code, createRec.Body.String())
	}
	assertChannelsRefreshTrigger(t, createRec)

	webhooks, _ := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID)
	if len(webhooks) != 1 {
		t.Fatalf("expected 1 webhook after create, got %d", len(webhooks))
	}
	endpoint := webhooks[0]
	if endpoint.Name != "Created Hook" {
		t.Fatalf("created webhook name = %q", endpoint.Name)
	}

	updateForm := url.Values{
		"name":                {"Updated Hook"},
		"enabled":             {"on"},
		"system_instructions": {"Handle updated hooks"},
		"default_priority":    {"3"},
	}
	updateReq := httptest.NewRequest("PUT", "/channels/webhooks/"+endpoint.ID+"?project_id="+endpoint.ProjectID, strings.NewReader(updateForm.Encode()))
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updateReq.Header.Set("HX-Request", "true")
	updateRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update: expected 200, got %d; body=%s", updateRec.Code, updateRec.Body.String())
	}
	assertChannelsRefreshTrigger(t, updateRec)

	updated, _ := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint.ID)
	if updated == nil || updated.Name != "Updated Hook" || updated.DefaultPriority != 3 {
		t.Fatalf("webhook was not updated correctly: %#v", updated)
	}

	oldSecret := updated.Secret
	rotateReq := httptest.NewRequest("POST", "/channels/webhooks/"+endpoint.ID+"/rotate-secret?project_id="+endpoint.ProjectID, nil)
	rotateReq.Header.Set("HX-Request", "true")
	rotateRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rotateRec, rotateReq)
	if rotateRec.Code != http.StatusOK {
		t.Fatalf("rotate: expected 200, got %d; body=%s", rotateRec.Code, rotateRec.Body.String())
	}
	assertChannelsRefreshTrigger(t, rotateRec)

	rotated, _ := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint.ID)
	if rotated == nil || rotated.Secret == oldSecret {
		t.Fatalf("expected rotated secret to change")
	}

	deleteReq := httptest.NewRequest("DELETE", "/channels/webhooks/"+endpoint.ID+"?project_id="+project.ID, nil)
	deleteReq.Header.Set("HX-Request", "true")
	deleteRec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete: expected 200, got %d; body=%s", deleteRec.Code, deleteRec.Body.String())
	}
	assertChannelsRefreshTrigger(t, deleteRec)

	deleted, _ := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint.ID)
	if deleted != nil {
		t.Fatalf("expected webhook to be deleted")
	}
}

func TestWebhookCRUD_Delete(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Delete").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "ToDelete", true)

	req := httptest.NewRequest("DELETE", "/channels/webhooks/"+endpoint.ID+"?project_id="+project.ID, nil)
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	got, _ := wtc.webhookRepo.GetByID(testOrgContext(t), endpoint.ID)
	if got != nil {
		t.Error("expected nil after delete")
	}
}

func TestWebhookCRUD_RotateSecret(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Rotate").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "Rotate", true)
	origSecret := endpoint.Secret

	req := httptest.NewRequest("POST", "/channels/webhooks/"+endpoint.ID+"/rotate-secret?project_id="+endpoint.ProjectID, nil)
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body=%s", rec.Code, rec.Body.String())
	}

	var response map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode rotate response: %v", err)
	}
	if response["secret"] == "" {
		t.Fatalf("expected rotate response to include a secret: %s", rec.Body.String())
	}

	got, _ := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint.ID)
	if got.Secret != response["secret"] {
		t.Errorf("persisted secret = %q, want response secret %q", got.Secret, response["secret"])
	}
	if got.Secret == origSecret {
		t.Error("expected different secret after rotation")
	}
}

func TestWebhookCRUD_MissingMutationsReturnNotFound(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Missing Mutations").Build()
	endpoint := wtc.createEndpoint(t, project.ID, "Stale Endpoint", true)
	if err := wtc.webhookRepo.DeleteForProject(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID, endpoint.ID); err != nil {
		t.Fatalf("delete endpoint before stale requests: %v", err)
	}

	tests := []struct {
		name   string
		method string
		id     string
		htmx   bool
		rotate bool
	}{
		{name: "delete fabricated id", method: http.MethodDelete, id: "missing-webhook"},
		{name: "rotate fabricated id", method: http.MethodPost, id: "missing-webhook", rotate: true},
		{name: "delete stale id via htmx", method: http.MethodDelete, id: endpoint.ID, htmx: true},
		{name: "rotate stale id via htmx", method: http.MethodPost, id: endpoint.ID, htmx: true, rotate: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := "/channels/webhooks/" + test.id
			if test.rotate {
				path += "/rotate-secret"
			}
			req := httptest.NewRequest(test.method, path, nil)
			if test.htmx {
				req.Header.Set("HX-Request", "true")
			}
			rec := httptest.NewRecorder()
			wtc.echo.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %d; body=%s", rec.Code, rec.Body.String())
			}
			if trigger := rec.Header().Get("HX-Trigger"); trigger != "" {
				t.Fatalf("expected no channels refresh trigger, got %q", trigger)
			}
			if strings.Contains(rec.Body.String(), `"secret"`) {
				t.Fatalf("missing webhook response exposed a secret: %s", rec.Body.String())
			}
		})
	}

	got, err := wtc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), endpoint.ID)
	if err != nil {
		t.Fatalf("get stale endpoint: %v", err)
	}
	if got != nil {
		t.Fatalf("stale endpoint was recreated or changed: %#v", got)
	}
}

func TestWebhookCRUD_TestRepeatedClicksCreateUniqueTasksWithAgentAndWorkerSubmissions(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Test").Build()
	agent1 := wtc.createAgent(t, "Primary Test Agent")
	endpoint := wtc.createEndpoint(t, project.ID, "TestEndpoint", true)
	endpoint.AgentDefinitionID = &agent1.ID
	if err := wtc.webhookRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint); err != nil {
		t.Fatalf("Update endpoint agent: %v", err)
	}

	for i := 1; i <= 2; i++ {
		req := httptest.NewRequest("POST", "/channels/webhooks/"+endpoint.ID+"/test?project_id="+endpoint.ProjectID, nil)
		rec := httptest.NewRecorder()
		wtc.echo.ServeHTTP(rec, req)

		if rec.Code != http.StatusAccepted {
			t.Fatalf("test click %d: expected 202, got %d; body=%s", i, rec.Code, rec.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("test click %d: decode response: %v", i, err)
		}
		if body["task_id"] == "" {
			t.Fatalf("test click %d: expected task_id response, got %s", i, rec.Body.String())
		}
	}

	submitted := wtc.expectSubmittedTasks(t, 2)
	if submitted[0].ID == submitted[1].ID {
		t.Fatalf("expected two distinct worker submissions, both used task %s", submitted[0].ID)
	}

	tasks, err := wtc.taskRepo.ListByProject(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), project.ID, "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks from repeated tests, got %d", len(tasks))
	}
	if tasks[0].Title == tasks[1].Title {
		t.Fatalf("expected unique task titles, both were %q", tasks[0].Title)
	}
	for _, task := range tasks {
		if task.CreatedVia != models.TaskOriginWebhook {
			t.Errorf("expected created_via=webhook, got %q", task.CreatedVia)
		}
		if task.AgentDefinitionID == nil || *task.AgentDefinitionID != agent1.ID {
			t.Fatalf("task %s primary agent = %v, want %s", task.ID, task.AgentDefinitionID, agent1.ID)
		}
		assignments, err := wtc.stores.Fixtures.TaskAgentAssignments(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), task.ID)
		if err != nil {
			t.Fatalf("GetTaskAgentAssignments(%s): %v", task.ID, err)
		}
		if len(assignments) != 1 || assignments[0].AgentDefinitionID != agent1.ID {
			t.Fatalf("task %s assignments = %#v, want [%s]", task.ID, assignments, agent1.ID)
		}
	}
}

func TestWebhookInbound_MultipleWebhooksPerProject(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("WH Multi").Build()

	ep1 := wtc.createEndpoint(t, project.ID, "EP1", true)
	ep2 := wtc.createEndpoint(t, project.ID, "EP2", true)

	// Send to first endpoint
	rec := wtc.jsonRequest("POST", "/webhooks/inbound/"+ep1.PathToken, `{"src":"ep1"}`,
		map[string]string{"X-Webhook-Secret": ep1.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ep1: expected 202, got %d", rec.Code)
	}

	// Send to second endpoint
	rec = wtc.jsonRequest("POST", "/webhooks/inbound/"+ep2.PathToken, `{"src":"ep2"}`,
		map[string]string{"X-Webhook-Secret": ep2.Secret})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ep2: expected 202, got %d", rec.Code)
	}

	// Both should have created tasks
	tasks, _ := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
}

func TestChannelsUI_WebhookInAddMenu(t *testing.T) {
	wtc := newWebhookTestContext(t)
	_ = wtc.CreateProject().WithName("UI Test").Build()

	rec := wtc.HTMX().Get("/channels").Execute()
	wtc.Assert(rec).StatusCode(http.StatusOK)

	body := rec.Body.String()
	if !strings.Contains(body, "Webhook") {
		t.Error("expected 'Webhook' in Add Channel menu")
	}
}

func TestChannelsUI_WebhookCardsRender(t *testing.T) {
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("UI Cards").Build()

	_ = wtc.createEndpoint(t, project.ID, "My Alert Hook", true)
	_ = wtc.createEndpoint(t, project.ID, "Deploy Hook", false)
	agent1 := wtc.createAgent(t, "Webhook Agent One")
	agent2 := wtc.createAgent(t, "Webhook Agent Two")

	rec := wtc.HTMX().Get("/channels?project_id=" + project.ID).Execute()
	wtc.Assert(rec).StatusCode(http.StatusOK)

	body := rec.Body.String()
	if !strings.Contains(body, `<option value="`+project.ID+`">`+project.Name+`</option>`) {
		t.Fatal("missing current project name in webhook editor")
	}
	if !strings.Contains(body, "My Alert Hook") {
		t.Error("expected 'My Alert Hook' webhook card")
	}
	if !strings.Contains(body, "Deploy Hook") {
		t.Error("expected 'Deploy Hook' webhook card")
	}

	activeCard := webhookCardSectionByName(body, "My Alert Hook")
	if activeCard == "" {
		t.Fatal("expected webhook card section for 'My Alert Hook'")
	}
	disabledCard := webhookCardSectionByName(body, "Deploy Hook")
	if disabledCard == "" {
		t.Fatal("expected webhook card section for 'Deploy Hook'")
	}

	if strings.Contains(activeCard, "Inbound webhook endpoint") || strings.Contains(disabledCard, "Inbound webhook endpoint") {
		t.Error("did not expect legacy inbound webhook endpoint text on webhook cards")
	}
	activeVisibleCard := activeCard
	if end := strings.Index(activeVisibleCard, ">"); end != -1 {
		activeVisibleCard = activeVisibleCard[end+1:]
	}
	disabledVisibleCard := disabledCard
	if end := strings.Index(disabledVisibleCard, ">"); end != -1 {
		disabledVisibleCard = disabledVisibleCard[end+1:]
	}
	if strings.Contains(activeVisibleCard, "/webhooks/inbound/") || strings.Contains(disabledVisibleCard, "/webhooks/inbound/") {
		t.Error("did not expect raw webhook endpoint URL text rendered on webhook cards")
	}
	if strings.Contains(activeCard, ">Copy URL<") || strings.Contains(disabledCard, ">Copy URL<") {
		t.Error("unexpected Copy URL button on webhook cards")
	}
	if !strings.Contains(activeCard, "badge badge-sm badge-success\">Active") {
		t.Error("expected webhook active badge to match shared channel badge style")
	}
	if strings.Contains(activeCard, "Active Inbound webhook endpoint") || strings.Contains(disabledCard, "Active Inbound webhook endpoint") {
		t.Error("did not expect legacy active webhook status row text")
	}

	if !strings.Contains(body, `id="webhook_title_template"`) {
		t.Error("expected webhook title template field in webhook modal")
	}
	if !strings.Contains(body, `id="webhook_prompt_template"`) {
		t.Error("expected webhook prompt template field in webhook modal")
	}
	if strings.Contains(body, "Agents (comma-separated IDs)") {
		t.Error("did not expect legacy webhook comma-separated agents input")
	}
	if strings.Contains(body, `Available: <code`) {
		t.Error("did not expect legacy available agents helper list in webhook modal")
	}
	if !strings.Contains(body, `data-webhook-section-tab="config"`) {
		t.Error("expected webhook config tab")
	}
	for _, want := range []string{`data-webhook-section-tab="task"`, `data-webhook-section-tab="git"`, `data-webhook-section-panel="config"`, `data-webhook-section-panel="task"`, `data-webhook-section-panel="git"`, `id="webhook-picker"`, `id="webhook_agent_definition_id"`, `name="swarm_mode"`, `name="goal"`, `data-copy-field="url"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing webhook control %s", want)
		}
	}
	for _, old := range []string{`data-webhook-section-tab="agents"`, `id="webhook_system_instructions"`, `webhook-agent-checkbox`} {
		if strings.Contains(body, old) {
			t.Errorf("unexpected legacy control %s", old)
		}
	}
	options := wtc.HTMX().Get("/tasks/new?agent_options=1&project_id=" + project.ID).Execute()
	wtc.Assert(options).StatusCode(http.StatusOK)
	for _, id := range []string{agent1.ID, agent2.ID} {
		if !strings.Contains(options.Body.String(), id) {
			t.Errorf("missing agent option %s", id)
		}
	}
}

func webhookCardSectionByName(body, webhookName string) string {
	marker := `data-webhook-name="` + webhookName + `"`
	start := strings.Index(body, marker)
	if start == -1 {
		return ""
	}

	end := len(body)
	if next := strings.Index(body[start+len(marker):], `data-channel-type="`); next >= 0 {
		end = start + len(marker) + next
	}
	for _, boundaryMarker := range []string{`<dialog id="delete_channel_confirm_modal"`, `<!-- Channel Configuration Modal -->`, `<script>`} {
		if boundary := strings.Index(body[start:], boundaryMarker); boundary >= 0 && start+boundary < end {
			end = start + boundary
		}
	}
	if end <= start {
		return ""
	}
	return body[start:end]
}

func TestWebhookCreate_ShowsOnChannelsPage(t *testing.T) {
	// Regression: creating a webhook via form POST and then loading
	// the channels page with the same project_id must show the webhook.
	wtc := newWebhookTestContext(t)
	project := wtc.CreateProject().WithName("ShowTest").Build()

	// Create webhook via HTMX form POST (include project_id in URL like the fixed form does)
	form := url.Values{
		"name": {"ShowMe Webhook"},
	}
	req := httptest.NewRequest("POST", "/channels/webhooks?project_id="+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("create: expected 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	assertChannelsRefreshTrigger(t, rec)

	// Simulate refreshed channels page for that project
	rec2 := wtc.HTMX().Get("/channels?project_id=" + project.ID).Execute()
	wtc.Assert(rec2).StatusCode(http.StatusOK)
	body := rec2.Body.String()
	if !strings.Contains(body, "ShowMe Webhook") {
		t.Error("expected 'ShowMe Webhook' to appear on channels page after creation")
	}
}

// TestWebhookCreate_WithoutProjectID verifies robust project resolution:
// if project_id is omitted from URL, form body project_id is accepted.
func TestWebhookCreate_WithoutProjectID(t *testing.T) {
	wtc := newWebhookTestContext(t)
	proj1 := wtc.CreateProject().WithName("Project Alpha").Build()

	// Create webhook WITHOUT project_id in URL, but WITH form body project_id
	// (matches browser modal hidden-field behavior).
	form := url.Values{
		"name":       {"Visible Webhook"},
		"project_id": {proj1.ID},
	}
	req := httptest.NewRequest("POST", "/channels/webhooks", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	wtc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d; body=%s", rec.Code, rec.Body.String())
	}

	webhooksProj1, _ := wtc.stores.Fixtures.WebhookEndpoints(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), proj1.ID)
	if len(webhooksProj1) != 1 {
		t.Fatalf("expected 1 webhook for proj1, got %d", len(webhooksProj1))
	}
	if webhooksProj1[0].Name != "Visible Webhook" {
		t.Fatalf("unexpected webhook name: %s", webhooksProj1[0].Name)
	}
}

func TestWebhookGitAutomation(t *testing.T) {
	for _, action := range []string{models.GitOff, models.GitMerge, models.GitCreatePR} {
		t.Run(action, func(t *testing.T) {
			wtc := newWebhookTestContext(t)
			project := wtc.CreateProject().WithName("Webhook Git").Build()
			endpoint := wtc.createEndpoint(t, project.ID, "Git", true)
			route := "/channels/webhooks/" + endpoint.ID
			query := "?project_id=" + project.ID
			update := func(value, branch string, want int) {
				t.Helper()
				form := url.Values{"enabled": {"true"}, "git_auto_action": {value}, "merge_target_branch": {branch}}
				req := httptest.NewRequest("PUT", route+query, strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				rec := httptest.NewRecorder()
				wtc.echo.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("update %s %s: got %d want %d: %s", value, branch, rec.Code, want, rec.Body.String())
				}
			}
			wantTarget := "release/v1"
			if action == models.GitOff {
				update(models.GitMerge, wantTarget, http.StatusOK)
				wantTarget = ""
			}
			update(action, " release/v1 ", http.StatusOK)
			update("unknown", "main", http.StatusBadRequest)
			update(models.GitMerge, "../invalid", http.StatusBadRequest)
			rec := httptest.NewRecorder()
			wtc.echo.ServeHTTP(rec, httptest.NewRequest("GET", route+query, nil))
			var detail webhookDetailResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.GitAutoAction != action || detail.MergeTargetBranch != wantTarget {
				t.Fatalf("detail: %q %q, %v", detail.GitAutoAction, detail.MergeTargetBranch, err)
			}
			rec = wtc.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{"event_type":"test","git_auto_action":"merge","merge_target_branch":"main"}`, map[string]string{"X-Webhook-Secret": endpoint.Secret})
			if rec.Code != http.StatusAccepted {
				t.Fatal(rec.Body.String())
			}
			task := wtc.expectSubmittedTasks(t, 1)[0]
			if task.GitAutoAction != action || task.GitAutoTrigger != models.GitCompletion || task.MergeTargetBranch != wantTarget || task.AutoMerge != (action == models.GitMerge) {
				t.Fatalf("submitted Git settings: %q %q %q %v", task.GitAutoAction, task.GitAutoTrigger, task.MergeTargetBranch, task.AutoMerge)
			}
			tasks, err := wtc.taskRepo.ListByProject(targetOwnerContext(t), project.ID, "")
			if err != nil || len(tasks) != 1 || tasks[0].GitAutoAction != action || tasks[0].MergeTargetBranch != wantTarget {
				t.Fatalf("wrong persisted task settings for %s: %v", action, err)
			}
			rec = httptest.NewRecorder()
			wtc.echo.ServeHTTP(rec, httptest.NewRequest("POST", route+"/test"+query, nil))
			if rec.Code != http.StatusAccepted {
				t.Fatal(rec.Body.String())
			}
			if testTask := wtc.expectSubmittedTasks(t, 1)[0]; testTask.HasGitAutomation() || testTask.MergeTargetBranch != wantTarget {
				t.Fatalf("Test button action=%q target=%q", testTask.GitAutoAction, testTask.MergeTargetBranch)
			}
		})
	}
}

func TestWebhookTaskDefaults(t *testing.T) {
	for _, test := range []struct {
		name, category, action string
		swarm                  bool
	}{
		{"backlog", "backlog", models.GitOff, false}, {"active", "active", models.GitMerge, false}, {"planned", "active", models.GitCreatePR, true}, {"deferred", "backlog", models.GitCreatePR, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWebhookTestContext(t)
			ctx := targetOwnerContext(t)
			project := w.CreateProject().WithName("Webhook defaults").Build()
			model := w.CreateLLMConfig().Build()
			agent := w.createProjectAgent(t, project.ID, "Developer")
			endpoint := w.createEndpoint(t, project.ID, "Incident", true)
			values := url.Values{"enabled": {"on"}, "category": {test.category}, "goal": {"Resolve {{event_type}} for {{name}} / {{summary}}"}, "tag": {" Release "}, "agent_id": {model.ID}, "agent_definition_id": {agent.ID}, "git_auto_action": {test.action}, "default_priority": {"3"}}
			if test.action != models.GitOff {
				values.Set("git_auto_trigger", models.GitGoal)
			}
			if test.swarm {
				values.Set("swarm_mode", "on")
				values.Set("swarm_max_workers", "5")
				values.Set("swarm_worker_isolation", "read_only")
				values.Set("swarm_reviewer_enabled", "false")
				values["swarm_merger_enabled"] = []string{"false", "true"}
			}
			req := httptest.NewRequest("PUT", "/channels/webhooks/"+endpoint.ID+"?project_id="+project.ID, strings.NewReader(values.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			w.echo.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("update %d %s", rec.Code, rec.Body.String())
			}
			rec = w.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{"event_type":"bug","summary":"API","category":"active","git_auto_action":"merge","goal":"untrusted"}`, map[string]string{"X-Webhook-Secret": endpoint.Secret})
			var result struct {
				ID string `json:"task_id"`
			}
			if rec.Code != 202 || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
				t.Fatalf("delivery %d %s", rec.Code, rec.Body.String())
			}
			task, err := w.taskRepo.GetByID(ctx, result.ID)
			if err != nil || task == nil {
				t.Fatalf("missing task %v", err)
			}
			if string(task.Category) != test.category || task.Priority != 3 || task.Tag != "Release" || task.AgentID == nil || *task.AgentID != model.ID || task.AgentDefinitionID == nil || *task.AgentDefinitionID != agent.ID || task.CreatedVia != models.TaskOriginWebhook || task.GitAutoAction != test.action || test.action != models.GitOff && task.GitAutoTrigger != models.GitGoal {
				t.Fatalf("incorrect task defaults %+v", task)
			}
			goal, err := w.stores.TaskGoals.GetByTaskID(ctx, result.ID)
			if err != nil || goal == nil || goal.Objective != values.Get("goal") {
				t.Fatalf("goal %+v, %v", goal, err)
			}
			if test.swarm {
				cfg, err := models.ParseSwarmConfig(task.SwarmConfig)
				if err != nil || task.SwarmRole != models.SwarmRoleParent || cfg.MaxWorkers != 5 || cfg.ReviewerEnabled || !cfg.MergerEnabled || cfg.DefaultWorkerIsolation != "read_only" {
					t.Fatalf("swarm config %v %v", cfg, err)
				}
			}
			if test.category == "backlog" {
				w.expectSubmittedTasks(t, 0)
				return
			}
			submitted := w.expectSubmittedTasks(t, 1)[0]
			if test.swarm && (submitted.SwarmRole != models.SwarmRolePlanner || submitted.CreatedVia != models.TaskOriginWebhook || submitted.ParentTaskID == nil || *submitted.ParentTaskID != result.ID) {
				t.Fatalf("unexpected planner %+v", submitted)
			}
		})
	}
}

func TestWebhookRejectsInvalidDefaultsBeforeSaving(t *testing.T) {
	w := newWebhookTestContext(t)
	project := w.CreateProject().WithName("Validation").Build()
	endpoint := w.createEndpoint(t, project.ID, "Original", true)
	for name, values := range map[string]url.Values{
		"category":        {"category": {"scheduled"}},
		"goal trigger":    {"git_auto_action": {"merge"}, "git_auto_trigger": {"goal_achieved"}, "goal": {" "}},
		"invalid trigger": {"git_auto_action": {"create_pr"}, "git_auto_trigger": {"unknown"}},
		"model":           {"agent_id": {"unknown"}},
		"tag":             {"tag": {strings.Repeat("a", 65)}},
		"workers":         {"swarm_mode": {"on"}, "swarm_max_workers": {"9"}, "swarm_worker_isolation": {"worktree"}},
		"shared":          {"swarm_mode": {"on"}, "swarm_max_workers": {"2"}, "swarm_worker_isolation": {"shared"}},
		"isolation":       {"swarm_mode": {"on"}, "swarm_max_workers": {"2"}, "swarm_worker_isolation": {"invalid"}},
		"missing merger":  {"swarm_mode": {"on"}, "swarm_max_workers": {"2"}, "swarm_worker_isolation": {"worktree"}, "swarm_merger_enabled": {"false"}, "git_auto_action": {"create_pr"}},
	} {
		t.Run(name, func(t *testing.T) {
			values.Set("name", "Invalid")
			req := httptest.NewRequest("PUT", "/channels/webhooks/"+endpoint.ID+"?project_id="+project.ID, strings.NewReader(values.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			w.echo.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%d: %s", rec.Code, rec.Body.String())
			}
			saved, err := w.webhookRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), endpoint.ID)
			if err != nil || saved == nil || saved.Name != endpoint.Name || !saved.Enabled {
				t.Fatalf("invalid update modified original endpoint: %v", err)
			}
		})
	}
}

type failingWebhookBinding struct{ persistence.RunIdentityStore }

func (failingWebhookBinding) BindTask(context.Context, string) error {
	return errors.New("worker binding unavailable")
}

func TestWebhookSubmissionFailureAfterCommit(t *testing.T) {
	for _, swarm := range []bool{false, true} {
		t.Run(fmt.Sprintf("swarm=%t", swarm), func(t *testing.T) {
			w := newWebhookTestContext(t)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			project := w.CreateProject().WithName("Failed submission").Build()
			endpoint := w.createEndpoint(t, project.ID, "Incident", true)
			if swarm {
				endpoint.TaskDefaults.Swarm = &models.SwarmCreateOptions{MaxWorkers: 2, WorkerIsolation: "worktree"}
				if err := w.webhookRepo.Update(ctx, endpoint); err != nil {
					t.Fatal(err)
				}
			}
			w.handler.workerSvc.SetRunAuthorization(failingWebhookBinding{w.stores.RunIdentities}, w.stores.Organizations, w.stores.ProjectAccess, true)
			rec := w.jsonRequest("POST", "/webhooks/inbound/"+endpoint.PathToken, `{}`, map[string]string{"X-Webhook-Secret": endpoint.Secret})
			var result struct {
				ID     string            `json:"task_id"`
				Status models.TaskStatus `json:"status"`
			}
			if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.ID == "" || result.Status != models.StatusFailed {
				t.Fatalf("delivery %d %s", rec.Code, rec.Body.String())
			}
			ids := []string{result.ID}
			if swarm {
				planner, err := w.taskRepo.FindSwarmChildByRole(ctx, result.ID, models.SwarmRolePlanner)
				if err != nil || planner == nil {
					t.Fatalf("missing planner: %v", err)
				}
				ids = append(ids, planner.ID)
			}
			for _, id := range ids {
				task, err := w.taskRepo.GetByID(ctx, id)
				if err != nil || task == nil || task.Status != models.StatusFailed {
					t.Fatalf("task %+v: %v", task, err)
				}
				runs, err := w.execRepo.ListByTask(ctx, id)
				if err != nil || len(runs) != 1 || runs[0].Status != models.ExecFailed || !strings.Contains(runs[0].ErrorMessage, "worker binding unavailable") {
					t.Fatalf("failed run %+v: %v", runs, err)
				}
			}
			w.expectSubmittedTasks(t, 0)
			w.handler.workerSvc.SetRunAuthorization(w.stores.RunIdentities, w.stores.Organizations, w.stores.ProjectAccess, true)
			if err := w.handler.taskSvc.UpdateCategory(ctx, result.ID, models.CategoryActive); err != nil {
				t.Fatal(err)
			}
			if submitted := w.expectSubmittedTasks(t, 1)[0]; submitted.ID != ids[len(ids)-1] {
				t.Fatalf("retry submitted a new task %s", submitted.ID)
			}
			if changed, err := w.taskRepo.FailWebhookStartup(ctx, result.ID, "late failure"); err != nil || changed {
				t.Fatalf("late failure overwrote retry: %v, %v", changed, err)
			}
		})
	}
}

func TestWebhookSaveReplacementSecret(t *testing.T) {
	tc := newWebhookTestContext(t)
	project := tc.CreateProject().WithName("Save rotation").Build()
	w := tc.createEndpoint(t, project.ID, "Original", true)
	replacement := strings.Repeat("ab", 32)
	for _, test := range []struct {
		name, secret         string
		code                 int
		wantName, wantSecret string
	}{
		{"Rejected", "bad", 400, "Original", w.Secret},
		{"Saved", replacement, 200, "Saved", replacement},
		{"Edited", "", 200, "Edited", replacement},
	} {
		form := url.Values{"name": {test.name}, "default_priority": {"2"}}
		if test.secret != "" {
			form.Set("replacement_secret", test.secret)
		}
		req := httptest.NewRequest("PUT", "/channels/webhooks/"+w.ID+"?project_id="+project.ID, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		tc.echo.ServeHTTP(rec, req)
		if rec.Code != test.code {
			t.Fatalf("%s: status %d", test.name, rec.Code)
		}
		got, err := tc.webhookRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), w.ID)
		if err != nil || got == nil || got.Name != test.wantName || got.Secret != test.wantSecret || got.PathToken != w.PathToken {
			t.Fatalf("%s: unexpected saved webhook: %v", test.name, err)
		}
	}
}
