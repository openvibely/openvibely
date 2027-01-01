package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/pkg/toolschema"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestRunChannelViewTaskThreadUsesBoundedExecutionPage(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	ctx := testOrgContext(t)
	projectRepo := db.Projects
	taskRepo := db.Tasks
	execRepo := db.Executions
	project := &models.Project{Name: "Bounded Channel Thread Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Bounded Channel Thread Task",
		Category:  models.CategoryBacklog,
		Status:    models.StatusCompleted,
		Prompt:    "original prompt",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	for i := 0; i < 40; i++ {
		output := fmt.Sprintf("output-%02d %s", i, strings.Repeat("x", 20*1024))
		exec := &models.Execution{
			ID:         fmt.Sprintf("channel-thread-exec-%02d", i),
			TaskID:     task.ID,
			Status:     models.ExecRunning,
			PromptSent: fmt.Sprintf("prompt-%02d", i),
			IsFollowup: i > 0,
		}
		require.NoError(t, execRepo.Create(ctx, exec))
		require.NoError(t, execRepo.Complete(ctx, exec.ID, models.ExecCompleted, output, "", 0, 0))
	}

	counter.Reset()
	counter.SetEnabled(true)
	transcript, err := runChannelViewTaskThread(ctx, taskRepo, execRepo, project.ID, ViewThreadRequest{
		TaskID: task.ID,
		Offset: 5,
		Limit:  3,
	})
	counter.SetEnabled(false)
	require.NoError(t, err)
	require.Contains(t, transcript, "Total executions: 40")
	require.Contains(t, transcript, "prompt-05")
	require.Contains(t, transcript, "prompt-07")
	require.NotContains(t, transcript, "prompt-04")
	require.NotContains(t, transcript, "prompt-08")
	require.Contains(t, transcript, "Showing executions 6–8 of 40")

	require.Equal(t, 1, counter.Snapshot().ExecutionCountReads)
	require.Equal(t, 1, counter.Snapshot().ExecutionPageReads)

	counter.Reset()
	counter.SetEnabled(true)
	transcript, err = runChannelViewTaskThread(ctx, taskRepo, execRepo, project.ID, ViewThreadRequest{
		TaskID: task.ID,
	})
	counter.SetEnabled(false)
	require.NoError(t, err)
	require.Contains(t, transcript, "Total executions: 40")
	require.Contains(t, transcript, "Transcript size limit reached")
	require.Contains(t, transcript, "output-00")
	require.NotContains(t, transcript, "prompt-20")

	require.Equal(t, 1, counter.Snapshot().ExecutionCountReads)
	require.Equal(t, 1, counter.Snapshot().ExecutionPageReads)
}

func TestRunChannelViewTaskThreadPreservesChannelFormattingContract(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	project := &models.Project{Name: "Channel Thread Formatting Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Channel Thread Formatting Task",
		Category:  models.CategoryBacklog,
		Status:    models.StatusCompleted,
		Prompt:    "original prompt",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	exec := &models.Execution{
		ID:         "channel-thread-formatting-exec",
		TaskID:     task.ID,
		Status:     models.ExecRunning,
		PromptSent: "format prompt",
	}
	require.NoError(t, execRepo.Create(ctx, exec))
	require.NoError(t, execRepo.Complete(ctx, exec.ID, models.ExecCompleted, "[Thinking]\ninternal channel thought\n[/Thinking]\nVisible channel answer.", "", 0, 0))

	transcript, err := runChannelViewTaskThread(ctx, taskRepo, execRepo, project.ID, ViewThreadRequest{TaskID: task.ID})
	require.NoError(t, err)
	require.Contains(t, transcript, "Visible channel answer.")
	require.Contains(t, transcript, "internal channel thought")
	require.Contains(t, transcript, "[Thinking]")
}

func TestChannelRuntimeHandlerMapsCoverAdvertisedTools(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	project := &models.Project{Name: "Channel Handler Coverage"}
	require.NoError(t, projectRepo.Create(ctx, project))

	tests := []struct {
		name     string
		surface  chatcontrol.Surface
		handlers func() map[string]chatcontrol.RuntimeActionHandler
		runtimes func() []*llmcontracts.RuntimeTools
	}{
		{
			name:    "Slack",
			surface: chatcontrol.SurfaceSlack,
			handlers: func() map[string]chatcontrol.RuntimeActionHandler {
				return (&SlackService{projectRepo: projectRepo}).slackActionHandlers(project.ID, slackActionContext{}, nil)
			},
			runtimes: func() []*llmcontracts.RuntimeTools {
				service := &SlackService{projectRepo: projectRepo}
				return []*llmcontracts.RuntimeTools{
					service.buildSlackActionToolRuntime(project.ID, slackActionContext{}, nil),
					service.buildSlackActionToolRuntime(project.ID, slackActionContext{TeamID: "T1", ChannelID: "C1", ThreadTS: "123.456", UserID: "U1"}, nil),
				}
			},
		},
		{
			name:    "Telegram",
			surface: chatcontrol.SurfaceTelegram,
			handlers: func() map[string]chatcontrol.RuntimeActionHandler {
				return (&TelegramService{projectRepo: projectRepo}).telegramActionHandlers(project.ID, 1, 1, nil)
			},
			runtimes: func() []*llmcontracts.RuntimeTools {
				service := &TelegramService{projectRepo: projectRepo}
				return []*llmcontracts.RuntimeTools{
					service.buildTelegramActionToolRuntime(project.ID, 0, 0, nil),
					service.buildTelegramActionToolRuntime(project.ID, 1, 2, nil),
				}
			},
		},
		{
			name:    "Discord",
			surface: chatcontrol.SurfaceDiscord,
			handlers: func() map[string]chatcontrol.RuntimeActionHandler {
				return (&DiscordService{projectRepo: projectRepo}).discordActionHandlers(project.ID, discordActionContext{}, nil)
			},
			runtimes: func() []*llmcontracts.RuntimeTools {
				service := &DiscordService{projectRepo: projectRepo}
				return []*llmcontracts.RuntimeTools{
					service.buildDiscordActionToolRuntime(project.ID, discordActionContext{}, nil),
					service.buildDiscordActionToolRuntime(project.ID, discordActionContext{ChannelID: "C1", ThreadID: "T1", MessageID: "M1", UserID: "U1"}, nil),
				}
			},
		},
		{
			name:    "Email",
			surface: chatcontrol.SurfaceEmail,
			handlers: func() map[string]chatcontrol.RuntimeActionHandler {
				return (&EmailService{projectRepo: projectRepo}).emailActionHandlers(channel.Origin{Project: project.ID, Sender: "user@example.com"})
			},
			runtimes: func() []*llmcontracts.RuntimeTools {
				return []*llmcontracts.RuntimeTools{(&EmailService{projectRepo: projectRepo}).buildEmailActionToolRuntime(channel.Origin{Project: project.ID, Sender: "user@example.com"})}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handlers := tt.handlers()
			if tt.surface == chatcontrol.SurfaceEmail {
				expectedDefs := make([]llmcontracts.RuntimeToolDefinition, 0, len(handlers))
				for _, def := range actionToolDefinitions(tt.surface, true) {
					if _, ok := handlers[def.Name]; ok {
						expectedDefs = append(expectedDefs, def)
					}
				}
				for _, runtime := range tt.runtimes() {
					require.NotNil(t, runtime)
					require.Equal(t, expectedDefs, runtime.Definitions)
					definitionNames := make(map[string]struct{}, len(runtime.Definitions))
					for _, def := range runtime.Definitions {
						definitionNames[def.Name] = struct{}{}
						require.Contains(t, handlers, def.Name, "advertised email runtime tool must have a handler")
					}
					require.NotContains(t, definitionNames, "create_task")

					_, handled, blocked, err := runtime.Executor(ctx, "save_automation", nil)
					require.NoError(t, err)
					require.False(t, handled)
					require.False(t, blocked)
				}
			} else {
				expectedDefs := actionToolDefinitions(tt.surface, true)
				for _, runtime := range tt.runtimes() {
					require.NotNil(t, runtime)
					require.Equal(t, expectedDefs, runtime.Definitions)
					definitionNames := make(map[string]struct{}, len(runtime.Definitions))
					for _, def := range runtime.Definitions {
						definitionNames[def.Name] = struct{}{}
					}
					require.Contains(t, definitionNames, "view_task_thread")
					require.Contains(t, definitionNames, "send_to_task")
					require.Contains(t, definitionNames, "preview_automation_description")
					require.Contains(t, definitionNames, "save_automation")

					currentProject, handled, blocked, err := runtime.Executor(ctx, "get_current_project", nil)
					require.NoError(t, err)
					require.True(t, handled)
					require.False(t, blocked)
					require.Equal(t, "Current project: Channel Handler Coverage (id: "+project.ID+")", currentProject)

					_, handled, blocked, err = runtime.Executor(ctx, "save_automation", nil)
					require.NoError(t, err)
					require.False(t, handled)
					require.False(t, blocked)
				}
			}

			currentProject, err := handlers["get_current_project"](ctx, nil)
			require.NoError(t, err)
			require.Equal(t, "Current project: Channel Handler Coverage (id: "+project.ID+")", currentProject)

			chatMode, err := handlers["get_chat_mode"](ctx, nil)
			require.NoError(t, err)
			require.Equal(t, "Current chat mode: orchestrate", chatMode)

			setMode, err := handlers["set_chat_mode"](ctx, json.RawMessage(`{"mode":"plan"}`))
			require.NoError(t, err)
			require.Equal(t, "Chat mode changes are not supported on "+tt.name+". "+tt.name+" always uses orchestrate mode.", setMode)
		})
	}
}

func channelRuntimeGenericFallbackTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "memory_view", "preview_automation_description", "save_automation", "run_automation_now", "pause_automation", "resume_automation", "delete_automation":
		return true
	default:
		return false
	}
}

func TestAutomationNotificationCreationAllowsMissingIdempotencyKey(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := &models.Project{Name: "Native existing-work dedupe"}
	require.NoError(t, env.Projects.Create(ctx, project))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, AlertSvc: alertSvc})
	automationCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project.ID, OriginTask: true})

	createdJSON, err := handlers["create_notification"](automationCtx, json.RawMessage(`{
		"type":"bug_suggestion",
		"title":"Existing-work checked notification"
	}`))
	require.NoError(t, err)
	require.Contains(t, createdJSON, "Existing-work checked notification")
}

func TestAlertRuntimeCreateNotificationIgnoresHiddenIdempotencyKey(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	project := &models.Project{Name: "Runtime hidden idempotency"}
	require.NoError(t, env.Projects.Create(ctx, project))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, AlertSvc: alertSvc})
	input := json.RawMessage(`{"type":"bug_suggestion","title":"Hidden key notification","idempotency_key":"hidden-runtime-key"}`)

	firstJSON, err := handlers["create_notification"](ctx, input)
	require.NoError(t, err)
	secondJSON, err := handlers["create_notification"](ctx, input)
	require.NoError(t, err)
	var first, second struct {
		Notification models.Alert `json:"notification"`
	}
	require.NoError(t, json.Unmarshal([]byte(firstJSON), &first))
	require.NoError(t, json.Unmarshal([]byte(secondJSON), &second))
	require.NotEmpty(t, first.Notification.ID)
	require.NotEmpty(t, second.Notification.ID)
	require.NotEqual(t, first.Notification.ID, second.Notification.ID)
	require.Empty(t, first.Notification.IdempotencyKey)
	require.Empty(t, second.Notification.IdempotencyKey)
	storedWithHiddenKey, err := env.Fixtures.CountAlertsWithIdempotencyKey(ctx, project.ID, "hidden-runtime-key")
	require.NoError(t, err)
	require.Zero(t, storedWithHiddenKey)
}

func TestAlertRuntimeCreateNotificationUsesUnicodeCharacterLimits(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	project := &models.Project{Name: "Unicode notification limits"}
	require.NoError(t, env.Projects.Create(ctx, project))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, AlertSvc: alertSvc})

	create := func(t *testing.T, input map[string]any) (models.Alert, error) {
		t.Helper()
		data, err := json.Marshal(input)
		require.NoError(t, err)
		out, err := handlers["create_notification"](ctx, data)
		if err != nil {
			return models.Alert{}, err
		}
		var payload struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		return payload.Notification, nil
	}

	emojiTitle := strings.Repeat("🚀", 51)
	created, err := create(t, map[string]any{"type": "bug_suggestion", "title": emojiTitle})
	require.NoError(t, err)
	require.NotEmpty(t, created.ID)
	stored, err := alertSvc.GetByID(ctx, project.ID, created.ID)
	require.NoError(t, err)
	require.Equal(t, emojiTitle, stored.Title)

	emojiMessage := strings.Repeat("🚀", 600)
	emojiBody := strings.Repeat("🚀", 6000)
	created, err = create(t, map[string]any{"type": "bug_suggestion", "title": "Unicode content", "message": emojiMessage, "body": emojiBody})
	require.NoError(t, err)
	require.Equal(t, emojiMessage, created.Message)
	require.Equal(t, emojiBody, created.Body)

	emojiSource := strings.Repeat("🚀", 30)
	created, err = create(t, map[string]any{"type": "bug_suggestion", "title": "Unicode source", "source": emojiSource})
	require.NoError(t, err)
	require.Equal(t, emojiSource, created.Source)

	asciiTitle := strings.Repeat("a", 200)
	created, err = create(t, map[string]any{"type": strings.Repeat("t", 100), "title": asciiTitle, "source": strings.Repeat("s", 100), "message": strings.Repeat("m", 2000), "body": strings.Repeat("b", 20000)})
	require.NoError(t, err)
	require.Equal(t, asciiTitle, created.Title)

	rejected := map[string]struct {
		input   map[string]any
		message string
	}{
		"unicode title over limit":   {input: map[string]any{"type": "bug_suggestion", "title": strings.Repeat("界", 201)}, message: "title is required and must be at most 200 characters"},
		"unicode message over limit": {input: map[string]any{"type": "bug_suggestion", "title": "Unicode message over", "message": strings.Repeat("界", 2001)}, message: "message must be at most 2000 characters"},
		"unicode body over limit":    {input: map[string]any{"type": "bug_suggestion", "title": "Unicode body over", "body": strings.Repeat("界", 20001)}, message: "body must be at most 20000 characters"},
		"unicode source over limit":  {input: map[string]any{"type": "bug_suggestion", "title": "Unicode source over", "source": strings.Repeat("界", 101)}, message: "source must be at most 100 characters"},
		"unicode type over limit":    {input: map[string]any{"type": strings.Repeat("界", 101), "title": "Unicode type over"}, message: "type is required and must be at most 100 characters"},
		"ascii title over limit":     {input: map[string]any{"type": "bug_suggestion", "title": strings.Repeat("a", 201)}, message: "title is required and must be at most 200 characters"},
		"ascii message over limit":   {input: map[string]any{"type": "bug_suggestion", "title": "ASCII message over", "message": strings.Repeat("m", 2001)}, message: "message must be at most 2000 characters"},
		"ascii body over limit":      {input: map[string]any{"type": "bug_suggestion", "title": "ASCII body over", "body": strings.Repeat("b", 20001)}, message: "body must be at most 20000 characters"},
		"ascii source over limit":    {input: map[string]any{"type": "bug_suggestion", "title": "ASCII source over", "source": strings.Repeat("s", 101)}, message: "source must be at most 100 characters"},
		"ascii type over limit":      {input: map[string]any{"type": strings.Repeat("t", 101), "title": "ASCII type over"}, message: "type is required and must be at most 100 characters"},
	}
	for name, tt := range rejected {
		t.Run(name, func(t *testing.T) {
			_, err := create(t, tt.input)
			require.ErrorContains(t, err, tt.message)
		})
	}
}

func TestAlertRuntimeTerminalProcessingMessagesUseUnicodeCharacterLimits(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Unicode terminal notification limits"}
	require.NoError(t, projectRepo.Create(ctx, project))
	caller := &models.Task{ProjectID: project.ID, Title: "Notification inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})

	createClaimed := func(t *testing.T, title string) models.Alert {
		t.Helper()
		input, err := json.Marshal(map[string]any{"type": "bug_suggestion", "title": title})
		require.NoError(t, err)
		out, err := handlers["create_notification"](ctx, input)
		require.NoError(t, err)
		var payload struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		require.NoError(t, alertSvc.SetDecision(ctx, project.ID, payload.Notification.ID, models.AlertDecisionApproved))
		_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+payload.Notification.ID+`"}`))
		require.NoError(t, err)
		stored, err := alertSvc.GetByID(ctx, project.ID, payload.Notification.ID)
		require.NoError(t, err)
		return *stored
	}
	linkImplementation := func(t *testing.T, alertID string) string {
		t.Helper()
		input, err := json.Marshal(map[string]any{"alert_id": alertID, "title": "Implement " + alertID, "prompt": "Do the approved work."})
		require.NoError(t, err)
		out, err := handlers["create_alert_implementation_task"](ctx, input)
		require.NoError(t, err)
		var payload struct {
			ImplementationTaskID string `json:"implementation_task_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		require.NotEmpty(t, payload.ImplementationTaskID)
		return payload.ImplementationTaskID
	}
	callTerminal := func(t *testing.T, handlerName, alertID, message string) (string, error) {
		t.Helper()
		input, err := json.Marshal(map[string]any{"alert_id": alertID, "message": message})
		require.NoError(t, err)
		return handlers[handlerName](ctx, input)
	}
	assertProcessingUnchanged := func(t *testing.T, before models.Alert) {
		t.Helper()
		after, err := alertSvc.GetByID(ctx, project.ID, before.ID)
		require.NoError(t, err)
		require.Equal(t, before.ProcessingState, after.ProcessingState)
		require.Equal(t, before.ProcessingError, after.ProcessingError)
		require.Equal(t, before.Claimant, after.Claimant)
		require.Equal(t, before.ImplementationTaskID, after.ImplementationTaskID)
	}

	emojiMessage := strings.Repeat("🚀", 600)
	failedAlert := createClaimed(t, "Emoji failure note")
	_, err := callTerminal(t, "fail_alert_processing", failedAlert.ID, emojiMessage)
	require.NoError(t, err)
	storedFailed, err := alertSvc.GetByID(ctx, project.ID, failedAlert.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingFailed, storedFailed.ProcessingState)
	require.Equal(t, emojiMessage, storedFailed.ProcessingError)

	completedAlert := createClaimed(t, "Emoji completion note")
	implementationTaskID := linkImplementation(t, completedAlert.ID)
	_, err = callTerminal(t, "complete_alert_processing", completedAlert.ID, emojiMessage)
	require.NoError(t, err)
	storedCompleted, err := alertSvc.GetByID(ctx, project.ID, completedAlert.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingCompleted, storedCompleted.ProcessingState)
	require.Equal(t, emojiMessage, storedCompleted.ProcessingError)
	require.Equal(t, implementationTaskID, *storedCompleted.ImplementationTaskID)

	for _, tt := range []struct {
		name       string
		handler    string
		message    string
		linkBefore bool
		wantState  models.AlertProcessingState
		wantErr    bool
	}{
		{name: "fail accepts 2000 ASCII characters", handler: "fail_alert_processing", message: strings.Repeat("a", 2000), wantState: models.AlertProcessingFailed},
		{name: "complete accepts 2000 ASCII characters", handler: "complete_alert_processing", message: strings.Repeat("a", 2000), linkBefore: true, wantState: models.AlertProcessingCompleted},
		{name: "fail rejects 2001 Unicode characters", handler: "fail_alert_processing", message: strings.Repeat("界", 2001), wantErr: true},
		{name: "complete rejects 2001 Unicode characters", handler: "complete_alert_processing", message: strings.Repeat("界", 2001), linkBefore: true, wantErr: true},
		{name: "fail rejects 2001 ASCII characters", handler: "fail_alert_processing", message: strings.Repeat("a", 2001), wantErr: true},
		{name: "complete rejects 2001 ASCII characters", handler: "complete_alert_processing", message: strings.Repeat("a", 2001), linkBefore: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			alert := createClaimed(t, tt.name)
			if tt.linkBefore {
				linkImplementation(t, alert.ID)
				stored, err := alertSvc.GetByID(ctx, project.ID, alert.ID)
				require.NoError(t, err)
				alert = *stored
			}
			_, err := callTerminal(t, tt.handler, alert.ID, tt.message)
			if tt.wantErr {
				require.ErrorContains(t, err, "message must be at most 2000 characters")
				assertProcessingUnchanged(t, alert)
				return
			}
			require.NoError(t, err)
			stored, err := alertSvc.GetByID(ctx, project.ID, alert.ID)
			require.NoError(t, err)
			require.Equal(t, tt.wantState, stored.ProcessingState)
			require.Equal(t, tt.message, stored.ProcessingError)
		})
	}
}

func TestAlertRuntimeSuggestionApprovalClaimAndTaskLinkage(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Native SDLC"}
	foreign := &models.Project{Name: "Foreign SDLC"}
	require.NoError(t, projectRepo.Create(ctx, project))
	require.NoError(t, projectRepo.Create(ctx, foreign))
	caller := &models.Task{ProjectID: project.ID, Title: "Scheduled notification inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})

	createInput := json.RawMessage(`{"project_id":"` + project.ID + `","type":"product_suggestion","title":"Add approval inbox","message":"Review this","body":"Detailed implementation context","metadata":{"component":"alerts"}}`)
	createdJSON, err := handlers["create_notification"](ctx, createInput)
	require.NoError(t, err)
	var created struct {
		Notification models.Alert `json:"notification"`
	}
	require.NoError(t, json.Unmarshal([]byte(createdJSON), &created))
	require.NotEmpty(t, created.Notification.ID)
	require.Equal(t, project.ID, created.Notification.ProjectID)
	require.Equal(t, models.AlertDecisionPending, created.Notification.DecisionState)
	require.Equal(t, caller.ID, *created.Notification.SourceTaskID)

	_, err = handlers["list_alerts"](ctx, json.RawMessage(`{"project_id":"`+foreign.ID+`"}`))
	require.ErrorContains(t, err, "outside the caller's authorized project")
	listJSON, err := handlers["list_alerts"](ctx, json.RawMessage(`{"decision_state":"pending","limit":1,"offset":0}`))
	require.NoError(t, err)
	require.Contains(t, listJSON, created.Notification.ID)
	require.Contains(t, listJSON, `"next_offset":1`)
	require.NotContains(t, listJSON, `"body"`)
	require.NotContains(t, listJSON, `"metadata"`)
	var listed struct {
		Notifications []map[string]any `json:"notifications"`
	}
	require.NoError(t, json.Unmarshal([]byte(listJSON), &listed))
	require.Len(t, listed.Notifications, 1)
	for _, key := range []string{"id", "project_id", "type", "severity", "title", "message", "is_read", "decision_state", "processing_state", "source", "created_at", "updated_at"} {
		require.Contains(t, listed.Notifications[0], key)
	}
	detailJSON, err := handlers["get_alert"](ctx, json.RawMessage(`{"alert_id":"`+created.Notification.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, detailJSON, "Detailed implementation context")
	require.Contains(t, detailJSON, `"body"`)
	require.Contains(t, detailJSON, `"metadata"`)

	require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.Notification.ID, models.AlertDecisionApproved))
	approvedJSON, err := handlers["list_alerts"](ctx, json.RawMessage(`{"decision_state":"approved","processing_state":"unclaimed"}`))
	require.NoError(t, err)
	require.Contains(t, approvedJSON, created.Notification.ID)
	claimJSON, err := handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+created.Notification.ID+`","lease_seconds":300}`))
	require.NoError(t, err)
	require.Contains(t, claimJSON, `"processing_state":"claimed"`)

	createTaskInput := json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","title":"Implement approval inbox","prompt":"Implement the approved suggestion and leave merge/release to human review.","goal":"Complete the approved change with focused regression coverage.","priority":3,"tag":"feature"}`)
	taskJSON, err := handlers["create_alert_implementation_task"](ctx, createTaskInput)
	require.NoError(t, err)
	var linked struct {
		ImplementationTaskID string `json:"implementation_task_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(taskJSON), &linked))
	require.NotEmpty(t, linked.ImplementationTaskID)
	implementationGoal, err := env.TaskGoals.GetByTaskID(ctx, linked.ImplementationTaskID)
	require.NoError(t, err)
	require.NotNil(t, implementationGoal)
	require.Equal(t, "Complete the approved change with focused regression coverage.", implementationGoal.Objective)
	secondTaskJSON, err := handlers["create_alert_implementation_task"](ctx, createTaskInput)
	require.NoError(t, err)
	var linkedAgain struct {
		ImplementationTaskID string `json:"implementation_task_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(secondTaskJSON), &linkedAgain))
	require.Equal(t, linked.ImplementationTaskID, linkedAgain.ImplementationTaskID)

	completeJSON, err := handlers["complete_alert_processing"](ctx, json.RawMessage(`{"alert_id":"`+created.Notification.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, completeJSON, `"processing_state":"completed"`)
	final, err := alertSvc.GetByID(ctx, project.ID, created.Notification.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingCompleted, final.ProcessingState)
	require.Equal(t, linked.ImplementationTaskID, *final.ImplementationTaskID)
}

func TestAlertRuntimeDecideAlertApprovesRejectsAndValidates(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Runtime Alert Decisions"}
	foreign := &models.Project{Name: "Foreign Runtime Alert Decisions"}
	require.NoError(t, projectRepo.Create(ctx, project))
	require.NoError(t, projectRepo.Create(ctx, foreign))
	caller := &models.Task{ProjectID: project.ID, Title: "Decision caller", Prompt: "review", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	foreignCaller := &models.Task{ProjectID: foreign.ID, Title: "Foreign decision caller", Prompt: "review", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	require.NoError(t, taskRepo.Create(ctx, foreignCaller))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "chat", AlertSvc: alertSvc})
	foreignHandlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: foreign.ID, CallerTaskID: foreignCaller.ID, Source: "chat", AlertSvc: alertSvc})

	create := func(t *testing.T, runtime map[string]chatcontrol.RuntimeActionHandler, title string) models.Alert {
		t.Helper()
		out, err := runtime["create_notification"](ctx, json.RawMessage(`{"type":"product_suggestion","title":"`+title+`"}`))
		require.NoError(t, err)
		var payload struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		require.Equal(t, models.AlertDecisionPending, payload.Notification.DecisionState)
		return payload.Notification
	}

	approved := create(t, handlers, "Approve from Chat")
	approveJSON, err := handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"`+approved.ID+`","decision":"approved"}`))
	require.NoError(t, err)
	require.Contains(t, approveJSON, `"decision_state":"approved"`)
	storedApproved, err := alertSvc.GetByID(ctx, project.ID, approved.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertDecisionApproved, storedApproved.DecisionState)
	require.NotNil(t, storedApproved.DecidedAt)
	_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+approved.ID+`"}`))
	require.NoError(t, err, "approved notifications must remain claimable by the inbox flow")

	rejected := create(t, handlers, "Reject from Chat")
	rejectJSON, err := handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"`+rejected.ID+`","decision":"rejected"}`))
	require.NoError(t, err)
	require.Contains(t, rejectJSON, `"decision_state":"rejected"`)
	storedRejected, err := alertSvc.GetByID(ctx, project.ID, rejected.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertDecisionRejected, storedRejected.DecisionState)
	_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+rejected.ID+`"}`))
	require.ErrorContains(t, err, "alert is not claimable")

	dismissed := create(t, handlers, "Dismiss from Chat")
	_, err = handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"`+dismissed.ID+`","decision":"dismissed"}`))
	require.NoError(t, err)
	_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+dismissed.ID+`"}`))
	require.ErrorContains(t, err, "alert is not claimable")

	_, err = handlers["decide_alert"](ctx, json.RawMessage(`{"decision":"approved"}`))
	require.ErrorContains(t, err, "alert_id is required")
	_, err = handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"`+rejected.ID+`","decision":"pending"}`))
	require.ErrorContains(t, err, "decision must be one of approved, rejected, or dismissed")
	_, err = handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"missing-alert","decision":"approved"}`))
	require.ErrorContains(t, err, "alert not found or not pending")
	_, err = handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"`+rejected.ID+`","decision":"approved"}`))
	require.ErrorContains(t, err, "alert decision is rejected, not pending")

	foreignNotification := create(t, foreignHandlers, "Foreign alert")
	_, err = handlers["decide_alert"](ctx, json.RawMessage(`{"alert_id":"`+foreignNotification.ID+`","decision":"approved"}`))
	require.ErrorContains(t, err, "alert not found or not pending")
	require.NotContains(t, err.Error(), foreign.ID)
	unchangedForeign, err := alertSvc.GetByID(ctx, foreign.ID, foreignNotification.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertDecisionPending, unchangedForeign.DecisionState)
}

func TestAlertRuntimeClaimAlertValidatesLeaseSeconds(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Runtime Claim Lease Validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	caller := &models.Task{ProjectID: project.ID, Title: "Scheduled notification inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertRepo := env.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})

	createApproved := func(t *testing.T, title string) models.Alert {
		t.Helper()
		createdJSON, err := handlers["create_notification"](ctx, json.RawMessage(`{"type":"bug_suggestion","title":"`+title+`"}`))
		require.NoError(t, err)
		var created struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(createdJSON), &created))
		require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.Notification.ID, models.AlertDecisionApproved))
		return created.Notification
	}

	for _, leaseSeconds := range []int{-1, 0, 90000} {
		t.Run(fmt.Sprintf("rejects explicit %d", leaseSeconds), func(t *testing.T) {
			alert := createApproved(t, fmt.Sprintf("Invalid lease %d", leaseSeconds))
			_, err := handlers["claim_alert"](ctx, json.RawMessage(fmt.Sprintf(`{"alert_id":"%s","lease_seconds":%d}`, alert.ID, leaseSeconds)))
			require.ErrorContains(t, err, "lease_seconds must be between 1 and 86400")

			unclaimed, err := alertSvc.GetByID(ctx, project.ID, alert.ID)
			require.NoError(t, err)
			require.Equal(t, models.AlertProcessingUnclaimed, unclaimed.ProcessingState)
			require.Empty(t, unclaimed.Claimant)
			require.Nil(t, unclaimed.ClaimedAt)
			require.Nil(t, unclaimed.ClaimExpiresAt)
		})
	}

	claimAndAssertDuration := func(t *testing.T, alertID string, input json.RawMessage, expected time.Duration) {
		t.Helper()
		_, err := handlers["claim_alert"](ctx, input)
		require.NoError(t, err)
		claimed, err := alertSvc.GetByID(ctx, project.ID, alertID)
		require.NoError(t, err)
		require.Equal(t, models.AlertProcessingClaimed, claimed.ProcessingState)
		require.NotNil(t, claimed.ClaimedAt)
		require.NotNil(t, claimed.ClaimExpiresAt)
		require.WithinDuration(t, claimed.ClaimedAt.Add(expected), *claimed.ClaimExpiresAt, time.Second)
	}

	omitted := createApproved(t, "Omitted lease uses default")
	claimAndAssertDuration(t, omitted.ID, json.RawMessage(`{"alert_id":"`+omitted.ID+`"}`), 30*time.Minute)

	oneSecond := createApproved(t, "One second lease")
	claimAndAssertDuration(t, oneSecond.ID, json.RawMessage(`{"alert_id":"`+oneSecond.ID+`","lease_seconds":1}`), time.Second)

	oneDay := createApproved(t, "One day lease")
	claimAndAssertDuration(t, oneDay.ID, json.RawMessage(`{"alert_id":"`+oneDay.ID+`","lease_seconds":86400}`), 24*time.Hour)
}

func TestAlertRuntimeOwnedNotificationMutationsRequireCallerAndService(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Owned notification preflight"}
	require.NoError(t, projectRepo.Create(ctx, project))
	caller := &models.Task{ProjectID: project.ID, Title: "Approved inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertSvc := NewAlertService(env.Alerts, nil)
	createHandlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})
	createdJSON, err := createHandlers["create_notification"](ctx, json.RawMessage(`{"type":"product","title":"Preflight target"}`))
	require.NoError(t, err)
	var created struct {
		Notification models.Alert `json:"notification"`
	}
	require.NoError(t, json.Unmarshal([]byte(createdJSON), &created))
	require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.Notification.ID, models.AlertDecisionApproved))

	inputs := map[string]json.RawMessage{
		"claim_alert":                      json.RawMessage(`{"alert_id":"` + created.Notification.ID + `"}`),
		"create_alert_implementation_task": json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","title":"x","prompt":"y"}`),
		"link_alert_implementation_task":   json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","task_id":"` + caller.ID + `"}`),
		"complete_alert_processing":        json.RawMessage(`{"alert_id":"` + created.Notification.ID + `"}`),
		"fail_alert_processing":            json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","message":"failed"}`),
		"release_alert_claim":              json.RawMessage(`{"alert_id":"` + created.Notification.ID + `"}`),
	}

	noCallerHandlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, Source: "scheduled_task", AlertSvc: alertSvc})
	for name, input := range inputs {
		t.Run(name+"/no_caller", func(t *testing.T) {
			_, err := noCallerHandlers[name](ctx, input)
			require.ErrorContains(t, err, "requires a persisted caller task")
		})
	}

	noServiceHandlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task"})
	for name, input := range inputs {
		t.Run(name+"/no_service", func(t *testing.T) {
			_, err := noServiceHandlers[name](ctx, input)
			require.ErrorContains(t, err, "alert service not available")
		})
	}
}

func TestAlertRuntimeOwnedNotificationMutationsRejectUnownedAutomationInboxNotification(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Unowned inbox notification"}
	require.NoError(t, projectRepo.Create(ctx, project))
	caller := &models.Task{ProjectID: project.ID, Title: "Approved inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})
	createdJSON, err := handlers["create_notification"](ctx, json.RawMessage(`{"type":"product","title":"Unowned preflight target"}`))
	require.NoError(t, err)
	var created struct {
		Notification models.Alert `json:"notification"`
	}
	require.NoError(t, json.Unmarshal([]byte(createdJSON), &created))
	require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.Notification.ID, models.AlertDecisionApproved))

	automationCtx := WithAutomationContext(ctx, models.AutomationContext{
		ProjectID: project.ID,
		Bindings:  []models.AutomationBinding{{AutomationID: "automation-a", VersionID: "version-a", NodeID: "inbox-a"}},
	})
	inputs := map[string]json.RawMessage{
		"claim_alert":                      json.RawMessage(`{"alert_id":"` + created.Notification.ID + `"}`),
		"create_alert_implementation_task": json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","title":"x","prompt":"y"}`),
		"link_alert_implementation_task":   json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","task_id":"` + caller.ID + `"}`),
		"complete_alert_processing":        json.RawMessage(`{"alert_id":"` + created.Notification.ID + `"}`),
		"fail_alert_processing":            json.RawMessage(`{"alert_id":"` + created.Notification.ID + `","message":"failed"}`),
		"release_alert_claim":              json.RawMessage(`{"alert_id":"` + created.Notification.ID + `"}`),
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			_, err := handlers[name](automationCtx, input)
			require.ErrorContains(t, err, "notification is not owned by this Automation inbox")
		})
	}
}

func TestNativeInboxCollectsAllPagesBeforeShrinkingEligibleSet(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Native inbox pagination"}
	require.NoError(t, projectRepo.Create(ctx, project))
	caller := &models.Task{ProjectID: project.ID, Title: "Approved inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})

	createdIDs := make(map[string]struct{}, 3)
	for i := 0; i < 3; i++ {
		createdJSON, err := handlers["create_notification"](ctx, json.RawMessage(`{"type":"bug_suggestion","title":"Finding `+string(rune('A'+i))+`"}`))
		require.NoError(t, err)
		var created struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(createdJSON), &created))
		require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.Notification.ID, models.AlertDecisionApproved))
		createdIDs[created.Notification.ID] = struct{}{}
	}

	listPage := func(offset int) []models.Alert {
		listedJSON, err := handlers["list_alerts"](ctx, json.RawMessage(`{"decision_state":"approved","implementation_task_linked":false,"limit":2,"offset":`+fmt.Sprintf("%d", offset)+`}`))
		require.NoError(t, err)
		var listed struct {
			Notifications []models.Alert `json:"notifications"`
		}
		require.NoError(t, json.Unmarshal([]byte(listedJSON), &listed))
		return listed.Notifications
	}

	firstPage := listPage(0)
	require.Len(t, firstPage, 2)
	snapshotRemainder := listPage(2)
	require.Len(t, snapshotRemainder, 1, "the inbox must collect later pages before linking changes the filtered set")
	for _, alert := range firstPage {
		_, err := handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+alert.ID+`"}`))
		require.NoError(t, err)
		_, err = handlers["create_alert_implementation_task"](ctx, json.RawMessage(`{"alert_id":"`+alert.ID+`","title":"Implement finding `+alert.ID+`","prompt":"Implement the approved finding."}`))
		require.NoError(t, err)
		delete(createdIDs, alert.ID)
	}

	require.Empty(t, listPage(2), "advancing the offset after mutation skips the remaining row")
	remaining := listPage(0)
	require.Len(t, remaining, 1)
	require.Equal(t, snapshotRemainder[0].ID, remaining[0].ID, "the pre-mutation snapshot must retain the otherwise skipped notification ID")
	_, ok := createdIDs[snapshotRemainder[0].ID]
	require.True(t, ok)
}

func TestAlertRuntimeListToolsRejectExplicitZeroPageSize(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	ctx := testOrgContext(t)
	projectRepo := db.Projects
	taskRepo := db.Tasks
	project := &models.Project{Name: "Alert list page size"}
	require.NoError(t, projectRepo.Create(ctx, project))
	caller := &models.Task{ProjectID: project.ID, Title: "Inbox", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	alertSvc := NewAlertService(db.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})

	for i := 0; i < 2; i++ {
		createdJSON, err := handlers["create_notification"](ctx, json.RawMessage(`{"type":"bug_suggestion","title":"Finding `+string(rune('A'+i))+`"}`))
		require.NoError(t, err)
		var created struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(createdJSON), &created))
		require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.Notification.ID, models.AlertDecisionApproved))
	}

	listedJSON, err := handlers["list_alerts"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	var listed struct {
		Notifications []models.Alert `json:"notifications"`
		Offset        int            `json:"offset"`
	}
	require.NoError(t, json.Unmarshal([]byte(listedJSON), &listed))
	require.Len(t, listed.Notifications, 2, "omitted limit still defaults to 50")

	pageErr := "limit must be 1-100 and offset must be non-negative"
	for _, tc := range []struct {
		name  string
		tool  string
		input string
	}{
		{name: "list_alerts explicit zero", tool: "list_alerts", input: `{"limit":0}`},
		{name: "list_alerts Limit zero", tool: "list_alerts", input: `{"Limit":0}`},
		{name: "list_alerts over max", tool: "list_alerts", input: `{"limit":101}`},
		{name: "list_alerts negative offset", tool: "list_alerts", input: `{"offset":-1}`},
		{name: "list_existing_automation_notifications explicit zero", tool: "list_existing_automation_notifications", input: `{"limit":0}`},
		{name: "list_existing_automation_notifications Limit zero", tool: "list_existing_automation_notifications", input: `{"Limit":0}`},
		{name: "list_existing_automation_notifications over max", tool: "list_existing_automation_notifications", input: `{"limit":101}`},
		{name: "list_existing_automation_notifications negative offset", tool: "list_existing_automation_notifications", input: `{"offset":-1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter.Reset()
			counter.SetEnabled(true)
			_, err := handlers[tc.tool](ctx, json.RawMessage(tc.input))
			counter.SetEnabled(false)
			require.EqualError(t, err, pageErr)
			require.Zero(t, counter.Snapshot().AlertReads, "rejected pagination must not read alerts")
		})
	}

	okJSON, err := handlers["list_alerts"](ctx, json.RawMessage(`{"limit":1,"offset":0}`))
	require.NoError(t, err)
	var onePage struct {
		Notifications []models.Alert `json:"notifications"`
		NextOffset    int            `json:"next_offset"`
	}
	require.NoError(t, json.Unmarshal([]byte(okJSON), &onePage))
	require.Len(t, onePage.Notifications, 1)
	require.Equal(t, 1, onePage.NextOffset)
}

func TestAlertRuntimeCreateAlertPreservesOperationalContract(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Operational Alerts"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Source task", Prompt: "run", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: task.ID, AlertSvc: alertSvc, TaskRepo: taskRepo})

	result, err := handlers["create_alert"](ctx, json.RawMessage(`{"title":"Legacy operational alert","task_id":"`+task.ID+`"}`))
	require.NoError(t, err)
	var payload struct {
		Alert models.Alert `json:"alert"`
	}
	require.NoError(t, json.Unmarshal([]byte(result), &payload))
	require.NotEmpty(t, payload.Alert.ID)
	require.Equal(t, models.AlertCustom, payload.Alert.Type)
	require.Equal(t, models.AlertDecisionNotRequired, payload.Alert.DecisionState)
	require.Equal(t, models.AlertProcessingNotApplicable, payload.Alert.ProcessingState)
	require.NotNil(t, payload.Alert.TaskID)
	require.Equal(t, task.ID, *payload.Alert.TaskID)

	foreignProject := &models.Project{Name: "Foreign Operational Alerts"}
	require.NoError(t, projectRepo.Create(ctx, foreignProject))
	foreignTask := &models.Task{ProjectID: foreignProject.ID, Title: "Foreign source", Prompt: "run", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, foreignTask))
	_, err = handlers["create_alert"](ctx, json.RawMessage(`{"title":"Cross-project reference","task_id":"`+foreignTask.ID+`"}`))
	require.ErrorContains(t, err, "outside the caller's authorized project context")
}

func TestAlertRuntimeFiltersPaginationAuthorizationAndRecovery(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Runtime Project"}
	foreign := &models.Project{Name: "Foreign Runtime Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	require.NoError(t, projectRepo.Create(ctx, foreign))
	caller := &models.Task{ProjectID: project.ID, Title: "Scanner", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	foreignCaller := &models.Task{ProjectID: foreign.ID, Title: "Foreign scanner", Prompt: "scan", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, caller))
	require.NoError(t, taskRepo.Create(ctx, foreignCaller))
	alertSvc := NewAlertService(env.Alerts, nil)
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project.ID, CallerTaskID: caller.ID, Source: "scheduled_task", AlertSvc: alertSvc})
	foreignHandlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: foreign.ID, CallerTaskID: foreignCaller.ID, Source: "scheduled_task", AlertSvc: alertSvc})

	create := func(title, notificationType, source string) models.Alert {
		out, err := handlers["create_notification"](ctx, json.RawMessage(`{"type":"`+notificationType+`","title":"`+title+`","source":"`+source+`"}`))
		require.NoError(t, err)
		var payload struct {
			Notification models.Alert `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		return payload.Notification
	}
	first := create("First", "product", "agent-a")
	second := create("Second", "security", "agent-b")
	third := create("Third", "product", "agent-a")
	require.NoError(t, alertSvc.MarkRead(ctx, project.ID, first.ID))
	require.NoError(t, alertSvc.SetDecision(ctx, project.ID, first.ID, models.AlertDecisionApproved))
	require.NoError(t, alertSvc.SetDecision(ctx, project.ID, second.ID, models.AlertDecisionRejected))

	approvedAcrossReadStates, err := handlers["list_alerts"](ctx, json.RawMessage(`{"decision_state":"approved","implementation_task_linked":false}`))
	require.NoError(t, err)
	require.Contains(t, approvedAcrossReadStates, first.ID, "omitting read must keep a read approved notification eligible")

	pageOne, err := handlers["list_alerts"](ctx, json.RawMessage(`{"limit":2,"offset":0}`))
	require.NoError(t, err)
	pageTwo, err := handlers["list_alerts"](ctx, json.RawMessage(`{"limit":2,"offset":2}`))
	require.NoError(t, err)
	require.NotEqual(t, pageOne, pageTwo)
	for _, id := range []string{first.ID, second.ID, third.ID} {
		require.Equal(t, 1, strings.Count(pageOne+pageTwo, id), "notification %s should appear in exactly one stable page", id)
	}
	repeated, err := handlers["list_alerts"](ctx, json.RawMessage(`{"limit":2,"offset":0}`))
	require.NoError(t, err)
	require.Equal(t, pageOne, repeated)

	filtered, err := handlers["list_alerts"](ctx, json.RawMessage(`{"decision_state":"pending","processing_state":"unclaimed","type":"product","source":"agent-a","read":false,"implementation_task_linked":false}`))
	require.NoError(t, err)
	require.Contains(t, filtered, third.ID)
	require.NotContains(t, filtered, first.ID)
	require.NotContains(t, filtered, second.ID)

	for name, input := range map[string]json.RawMessage{
		"get_alert":                        json.RawMessage(`{"alert_id":"` + third.ID + `"}`),
		"claim_alert":                      json.RawMessage(`{"alert_id":"` + third.ID + `"}`),
		"create_alert_implementation_task": json.RawMessage(`{"alert_id":"` + third.ID + `","title":"x","prompt":"y"}`),
		"link_alert_implementation_task":   json.RawMessage(`{"alert_id":"` + third.ID + `","task_id":"` + foreignCaller.ID + `"}`),
		"complete_alert_processing":        json.RawMessage(`{"alert_id":"` + third.ID + `"}`),
		"fail_alert_processing":            json.RawMessage(`{"alert_id":"` + third.ID + `","message":"failed"}`),
		"release_alert_claim":              json.RawMessage(`{"alert_id":"` + third.ID + `"}`),
	} {
		_, err := foreignHandlers[name](ctx, input)
		require.Error(t, err, "%s must reject a foreign-project notification", name)
	}

	require.NoError(t, alertSvc.SetDecision(ctx, project.ID, third.ID, models.AlertDecisionApproved))
	_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`"}`))
	require.NoError(t, err)
	_, err = handlers["fail_alert_processing"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`","message":"temporary"}`))
	require.NoError(t, err)
	_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`"}`))
	require.NoError(t, err)
	_, err = handlers["release_alert_claim"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`"}`))
	require.NoError(t, err)

	_, err = handlers["claim_alert"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`"}`))
	require.NoError(t, err)
	implementation := &models.Task{ProjectID: project.ID, Title: "Existing implementation", Prompt: "implement", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, implementation))
	_, err = handlers["link_alert_implementation_task"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`","task_id":"`+implementation.ID+`"}`))
	require.NoError(t, err)
	_, err = handlers["complete_alert_processing"](ctx, json.RawMessage(`{"alert_id":"`+third.ID+`"}`))
	require.NoError(t, err)
	final, err := alertSvc.GetByID(ctx, project.ID, third.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingCompleted, final.ProcessingState)
	require.Equal(t, implementation.ID, *final.ImplementationTaskID)
}

func TestRunChannelChatFirstTurnBuildsRuntimeAfterPersistingCallerTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs
	project := &models.Project{Name: "Channel Runtime Identity"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Channel Agent", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	task := &models.Task{Title: "Channel chat"}
	var factoryTaskID string
	var runReq ChannelChatRunRequest

	handled, _ := runChannelChatFirstTurn(ctx, channelChatIngressFirstTurnOptions{
		Platform:  "test",
		ProjectID: project.ID,
		Message:   "review alerts",
		Source:    models.TaskOriginTelegram,
		Task:      task,
		Agent:     agent,
		TaskRepo:  taskRepo,
		ExecRepo:  execRepo,
		RuntimeToolsForTask: func(taskID string) *llmcontracts.RuntimeTools {
			factoryTaskID = taskID
			return &llmcontracts.RuntimeTools{}
		},
		ChannelChatRunner: func(_ context.Context, req ChannelChatRunRequest) { runReq = req },
	})
	require.True(t, handled)
	require.NotEmpty(t, task.ID)
	require.Equal(t, task.ID, factoryTaskID)
	require.Equal(t, task.ID, runReq.TaskID)
	require.NotNil(t, runReq.RuntimeTools)
}

func TestTaskControlRuntimeOmitsImplementationTaskToolsForLoopAuditor(t *testing.T) {
	loopAuditor := models.Task{
		ProjectID:  "project",
		Category:   models.CategoryScheduled,
		CreatedVia: "automation:github-sdlc:auditor",
	}

	runtime := (&LLMService{}).taskControlRuntimeTools(loopAuditor)
	require.NotNil(t, runtime)
	for _, tool := range []string{
		"create_task",
		"cancel_task",
		"execute_tasks",
		"create_alert_implementation_task",
		"link_alert_implementation_task",
	} {
		require.Falsef(t, runtime.HasDefinition(tool), "Loop Auditor must not expose %s", tool)
	}
	for _, tool := range []string{
		"list_tasks",
		"set_task_goal",
		"clear_task_goal",
		"get_task_goal",
		"pause_task_goal",
		"resume_task_goal",
		"list_schedules",
		"schedule_task",
		"delete_schedule",
		"modify_schedule",
		"create_alert",
		"create_notification",
		"list_alerts",
		"get_alert",
		"claim_alert",
		"complete_alert_processing",
		"fail_alert_processing",
		"release_alert_claim",
		"list_capabilities",
	} {
		require.Truef(t, runtime.HasDefinition(tool), "Loop Auditor must retain %s", tool)
	}
}

func TestTaskControlRuntimeScheduledAutomationTaskRemainsGenericAndExposesExistingNotificationDiscovery(t *testing.T) {
	finder := models.Task{
		ProjectID:  "project",
		Category:   models.CategoryScheduled,
		CreatedVia: "automation:native:optimization_finder",
	}

	runtime := (&LLMService{}).taskControlRuntimeTools(finder)
	require.NotNil(t, runtime)
	for _, tool := range []string{
		"create_notification",
		"list_existing_automation_notifications",
		"get_alert",
		"list_alerts",
		"list_tasks",
		"list_capabilities",
		"create_alert",
		"claim_alert",
		"create_alert_implementation_task",
		"execute_tasks",
	} {
		require.Truef(t, runtime.HasDefinition(tool), "scheduled Automation task must retain generic tool %s", tool)
	}
}

func TestTaskControlRuntimeNativeInboxKeepsApprovalProcessingTools(t *testing.T) {
	inbox := models.Task{
		ProjectID:  "project",
		Category:   models.CategoryScheduled,
		CreatedVia: "automation:native:inbox",
	}

	runtime := (&LLMService{}).taskControlRuntimeTools(inbox)
	require.NotNil(t, runtime)
	for _, tool := range []string{"list_alerts", "claim_alert", "create_alert_implementation_task", "execute_tasks"} {
		require.Truef(t, runtime.HasDefinition(tool), "Native inbox must retain %s", tool)
	}
}

func TestTaskControlRuntimeExposesExecuteTasksAndStartsExactBacklogTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Scheduled Inbox Runtime"}
	require.NoError(t, projectRepo.Create(ctx, project))
	inboxTask := &models.Task{ProjectID: project.ID, Title: "Approved inbox", Prompt: "process approvals", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, inboxTask))
	implementationTask := &models.Task{ProjectID: project.ID, Title: "Approved implementation", Prompt: "implement", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, implementationTask))
	workerSvc := NewWorkerService(nil, 1, projectRepo)
	atomic.StoreInt32(&workerSvc.totalRunning, 1) // Keep the submitted task queued; this test verifies admission, not LLM execution.
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	svc := &LLMService{taskRepo: taskRepo, taskSvc: taskSvc}

	runtime := svc.taskControlRuntimeTools(*inboxTask)
	require.NotNil(t, runtime)
	require.True(t, runtime.HasDefinition("execute_tasks"))
	payload, err := json.Marshal(TaskExecutionRequest{TaskID: implementationTask.ID})
	require.NoError(t, err)
	output, handled, isErr, err := runtime.Executor(ctx, "execute_tasks", payload)
	require.True(t, handled)
	require.False(t, isErr)
	require.NoError(t, err)
	require.Contains(t, output, implementationTask.ID)
	select {
	case submitted := <-workerSvc.Submitted():
		require.Equal(t, implementationTask.ID, submitted.ID)
	default:
		t.Fatal("expected exact implementation task to be submitted")
	}
	updated, err := taskRepo.GetByID(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryActive, updated.Category)
	require.Equal(t, models.StatusPending, updated.Status)
}

func TestScheduledExecuteTasksAuthorizesCallerAndTargetSeparately(t *testing.T) {
	for _, role := range []string{"owner", "editor"} {
		t.Run(role, func(t *testing.T) {
			env := teststores.New(t)
			owner := models.WithPrincipal(testOrgContext(t), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			actor := owner
			if role == "editor" {
				org := NewOrganizationService(env.Organizations, "secret")
				token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
				require.NoError(t, err)
				user, err := org.Accept(t.Context(), token, "schedule-editor", "long-password-value", "")
				require.NoError(t, err)
				require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, "default", user.UserID, "editor"))
				actor = models.WithPrincipal(t.Context(), user.Principal)
			}
			caller := models.Task{ProjectID: "default", Title: "Processor", Prompt: "dispatch", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
			require.NoError(t, env.Tasks.Create(actor, &caller))
			now := time.Now().UTC().Truncate(time.Second)
			schedule := models.Schedule{TaskID: caller.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
			require.NoError(t, env.Schedules.Create(actor, &schedule))
			claimed, err := env.Tasks.AdmitScheduledCalendarOccurrence(actor, schedule, now, nil)
			require.NoError(t, err)
			require.True(t, claimed)
			admissions, err := env.Schedules.ListCalendarAdmissions(persistence.WithServerMaintenance(testOrgContext(t)))
			require.NoError(t, err)
			require.Len(t, admissions, 1)
			id := admissions[0].ExecutionID
			worker := NewWorkerService(nil, 1, env.Projects)
			atomic.StoreInt32(&worker.totalRunning, 1) // Hold submitted work in the queue.
			worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
			run, err := worker.executionPrincipalContext(testOrgContext(t), caller, id)
			require.NoError(t, err)
			require.Equal(t, id, run.Value(runExecutionKey{}))
			_, started, err := env.Tasks.ClaimReservedTaskForDispatch(run, caller.ID, id)
			require.NoError(t, err)
			require.True(t, started)
			svc := &LLMService{taskRepo: env.Tasks, taskSvc: NewTaskService(env.Tasks, nil, worker)}
			runtime := svc.taskControlRuntimeTools(caller)
			principal, _ := models.PrincipalFromContext(actor)
			other := &models.Project{Name: "Other"}
			require.NoError(t, env.Projects.Create(owner, other))
			for _, tc := range []struct {
				title, project, action string
				allowed                bool
			}{
				{"ordinary", caller.ProjectID, "off", true},
				{"PR", caller.ProjectID, "create_pr", true},
				{"foreign", other.ID, "off", false},
			} {
				target := models.Task{ProjectID: tc.project, Title: tc.title, Prompt: "work", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, GitAutoAction: tc.action}
				require.NoError(t, env.Tasks.Create(owner, &target))
				payload, err := json.Marshal(TaskExecutionRequest{TaskID: target.ID})
				require.NoError(t, err)
				if tc.title == "ordinary" {
					// A different task cannot borrow this scheduled execution to dispatch work.
					_, handled, failed, err := svc.taskControlRuntimeTools(target).Executor(run, "execute_tasks", payload)
					require.ErrorIs(t, err, persistence.ErrProjectDenied)
					require.True(t, handled)
					require.True(t, failed)
					require.False(t, worker.pending[target.ID])
				}
				result, handled, _, err := runtime.Executor(run, "execute_tasks", payload)
				require.NoError(t, err)
				require.True(t, handled)
				require.Equal(t, tc.allowed, worker.pending[target.ID], result)
				updated, err := env.Tasks.GetByID(owner, target.ID)
				require.NoError(t, err)
				if tc.allowed {
					require.Equal(t, models.CategoryActive, updated.Category)
					userID, err := env.RunIdentities.TaskUser(owner, target.ID)
					require.NoError(t, err)
					require.Equal(t, principal.UserID, userID)
				} else {
					require.Equal(t, models.CategoryBacklog, updated.Category)
				}
			}
		})
	}
}

func TestTaskControlRuntimeListAlertsUsesPersistedProjectAcrossReadStates(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Scheduled Alert Inbox"}
	foreign := &models.Project{Name: "Foreign Alert Inbox"}
	require.NoError(t, projectRepo.Create(ctx, project))
	require.NoError(t, projectRepo.Create(ctx, foreign))
	inboxTask := &models.Task{ProjectID: project.ID, Title: "Approved inbox", Prompt: "process approvals", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, inboxTask))
	alertSvc := NewAlertService(env.Alerts, nil)
	createNotification := func(title string, read bool) models.Alert {
		created, err := alertSvc.CreateActionable(ctx, &models.Alert{ProjectID: project.ID, Scope: models.AlertScopeProject, Type: "product_suggestion", Title: title, Source: "producer"})
		require.NoError(t, err)
		require.NoError(t, alertSvc.SetDecision(ctx, project.ID, created.ID, models.AlertDecisionApproved))
		if read {
			require.NoError(t, alertSvc.MarkRead(ctx, project.ID, created.ID))
		}
		return *created
	}
	readNotification := createNotification("Read approval", true)
	unreadNotification := createNotification("Unread approval", false)
	svc := &LLMService{taskRepo: taskRepo, alertSvc: alertSvc}

	runtime := svc.taskControlRuntimeTools(*inboxTask)
	require.NotNil(t, runtime)
	var listSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	for _, definition := range runtime.Definitions {
		if definition.Name == "list_alerts" {
			require.NoError(t, json.Unmarshal(definition.ParameterSchema(), &listSchema))
			break
		}
	}
	require.NotEmpty(t, listSchema.Properties)
	require.NotContains(t, listSchema.Properties, "project_id")
	require.NotContains(t, listSchema.Properties, "read")

	output, handled, isErr, err := runtime.Executor(ctx, "list_alerts", json.RawMessage(`{"project_id":"`+foreign.ID+`","read":false,"decision_state":"approved","implementation_task_linked":false,"limit":50,"offset":0}`))
	require.True(t, handled)
	require.False(t, isErr)
	require.NoError(t, err)
	require.Contains(t, output, readNotification.ID)
	require.Contains(t, output, unreadNotification.ID)
	require.Contains(t, output, `"project_id":"`+project.ID+`"`)

	ordinaryRuntime := svc.taskControlRuntimeTools(models.Task{ProjectID: project.ID, Category: models.CategoryActive})
	require.NotNil(t, ordinaryRuntime)
	for _, definition := range ordinaryRuntime.Definitions {
		if definition.Name != "list_alerts" {
			continue
		}
		var ordinarySchema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(definition.ParameterSchema(), &ordinarySchema))
		require.Contains(t, ordinarySchema.Properties, "project_id")
		require.Contains(t, ordinarySchema.Properties, "read")
		return
	}
	t.Fatal("ordinary task runtime is missing list_alerts")
}

func TestTaskControlRuntimeExposesCreateNotificationForScheduledTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Scheduled Notification Runtime"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Suggestion producer", Prompt: "inspect", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	alertSvc := NewAlertService(env.Alerts, nil)
	svc := &LLMService{taskRepo: taskRepo, alertSvc: alertSvc}

	runtime := svc.taskControlRuntimeTools(*task)
	require.NotNil(t, runtime)
	require.True(t, runtime.HasDefinition("create_notification"))
	output, handled, isErr, err := runtime.Executor(ctx, "create_notification", json.RawMessage(`{"type":"maintenance_suggestion","title":"Review maintenance"}`))
	require.True(t, handled)
	require.False(t, isErr)
	require.NoError(t, err)
	require.Contains(t, output, task.ID)
	alerts, err := alertSvc.ListFiltered(ctx, project.ID, models.AlertListFilter{DecisionState: models.AlertDecisionPending})
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	require.Equal(t, task.ID, *alerts[0].SourceTaskID)
}

func TestRunChannelTaskThreadSendStartsDirectFollowupWithReplyContext(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs
	project := &models.Project{Name: "Task Thread Channel"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Task Agent", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "Follow target", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, AgentID: &agent.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	var runReq ChannelTaskRunRequest
	result := runChannelTaskThreadSend(ctx, task, channelTaskThreadSendOptions{
		Platform:          "test",
		ProjectID:         project.ID,
		Message:           "continue",
		Source:            models.TaskOriginTelegram,
		Surface:           "test-surface",
		ReplyContext:      ChannelReplyContext{Source: models.TaskOriginTelegram, TelegramChatID: 123},
		TaskRepo:          taskRepo,
		ExecRepo:          execRepo,
		LLMConfigRepo:     llmConfigRepo,
		ChannelTaskRunner: func(_ context.Context, req ChannelTaskRunRequest) { runReq = req },
		CompleteExecution: func(context.Context, string, string, string, string, int, int64) {},
	})
	require.Contains(t, result, "Sent message to task")
	require.Equal(t, task.ID, runReq.TaskID)
	require.Equal(t, "continue", runReq.Message)
	require.Equal(t, int64(123), runReq.ReplyContext.TelegramChatID)
	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusQueued, updated.Status)
	require.Equal(t, models.CategoryActive, updated.Category)
}

func TestBuildChannelGoalActionHandlersUseSharedGoalRuntime(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Goal Actions"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Goal target", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	handlers := buildChannelGoalActionHandlers(channelGoalActionHandlerOptions{ProjectID: project.ID, TaskRepo: taskRepo, TaskGoalSvc: NewTaskGoalService(env.TaskGoals, taskRepo, nil)})
	payload, err := json.Marshal(TaskGoalRuntimeToolInput{Title: "Goal target", Goal: "Finish the shared refactor"})
	require.NoError(t, err)

	setResult, err := handlers["set_task_goal"](ctx, payload)
	require.NoError(t, err)
	require.Contains(t, setResult, "Finish the shared refactor")
	require.Contains(t, setResult, task.ID)

	getResult, err := handlers["get_task_goal"](ctx, []byte(`{"task_id":"`+task.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, getResult, "Finish the shared refactor")
	require.Contains(t, getResult, task.ID)

	pauseResult, err := handlers["pause_task_goal"](ctx, []byte(`{"task_id":"`+task.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, pauseResult, string(models.TaskGoalStatusPaused))

	resumeResult, err := handlers["resume_task_goal"](ctx, []byte(`{"task_id":"`+task.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, resumeResult, string(models.TaskGoalStatusActive))
}

func TestBuildChannelUtilityActionHandlersScheduleTaskAndModifyUseSharedLogic(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Utility Actions"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Scheduled target", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, TaskRepo: taskRepo, ScheduleRepo: scheduleRepo})
	for _, tt := range []struct {
		payload string
		want    string
	}{
		{payload: `{"title":"Scheduled target","time":"09:30junk","repeat":"daily"}`, want: "Invalid time"},
		{payload: `{"title":"Scheduled target","time":"09:30:45","repeat":"daily"}`, want: "Invalid time"},
		{payload: `{"title":"Scheduled target","time":"09:30","repeat":"yearly"}`, want: "Unknown repeat type"},
		{payload: `{"title":"Scheduled target","time":"09:30","repeat":"weekly","days":["monday"]}`, want: "Invalid weekly days"},
	} {
		out, err := handlers["schedule_task"](ctx, json.RawMessage(tt.payload))
		require.NoError(t, err)
		require.Contains(t, out, tt.want)
	}
	beforeInvalidCreate, err := scheduleRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, beforeInvalidCreate)

	oversizedCreateOut, err := handlers["schedule_task"](ctx, json.RawMessage(`{"title":"Scheduled target","time":"09:30","repeat":"seconds","interval":366}`))
	require.NoError(t, err)
	require.Contains(t, oversizedCreateOut, "between 1 and 365")
	beforeCreate, err := scheduleRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, beforeCreate)

	scheduleOut, err := handlers["schedule_task"](ctx, json.RawMessage(`{"title":"Scheduled target","time":"09:30","repeat":"weekly","days":["mon"],"interval":2}`))
	require.NoError(t, err)
	require.Contains(t, scheduleOut, "Scheduled task")
	require.Contains(t, scheduleOut, "every 2 weeks on mon")
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, updatedTask.Category)
	require.Equal(t, models.StatusPending, updatedTask.Status)
	schedules, err := scheduleRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	require.Equal(t, 2, schedules[0].RepeatInterval)
	require.Equal(t, time.Monday, schedules[0].RunAt.Local().Weekday())
	require.True(t, schedules[0].ClearContextOnStart)
	require.NotNil(t, schedules[0].NextRun)
	require.WithinDuration(t, schedules[0].RunAt, *schedules[0].NextRun, time.Second)

	originalRunAt := schedules[0].RunAt
	for _, tt := range []struct {
		payload string
		want    string
	}{
		{payload: `{"schedule_id":"` + schedules[0].ID + `","time":"09:30junk"}`, want: "Invalid time"},
		{payload: `{"schedule_id":"` + schedules[0].ID + `","time":"09:30:45"}`, want: "Invalid time"},
		{payload: `{"schedule_id":"` + schedules[0].ID + `","repeat":"yearly"}`, want: "Unknown repeat type"},
		{payload: `{"schedule_id":"` + schedules[0].ID + `","days":["monday"]}`, want: "Invalid weekly days"},
	} {
		out, err := handlers["modify_schedule"](ctx, json.RawMessage(tt.payload))
		require.NoError(t, err)
		require.Contains(t, out, tt.want)
		unchanged, getErr := scheduleRepo.GetByID(ctx, schedules[0].ID)
		require.NoError(t, getErr)
		require.Equal(t, originalRunAt, unchanged.RunAt)
		require.Equal(t, models.RepeatWeekly, unchanged.RepeatType)
		require.Equal(t, 2, unchanged.RepeatInterval)
	}

	oversizedModifyOut, err := handlers["modify_schedule"](ctx, json.RawMessage(`{"schedule_id":"`+schedules[0].ID+`","interval":366}`))
	require.NoError(t, err)
	require.Contains(t, oversizedModifyOut, "between 1 and 365")
	unchanged, err := scheduleRepo.GetByID(ctx, schedules[0].ID)
	require.NoError(t, err)
	require.Equal(t, 2, unchanged.RepeatInterval)

	modifyOut, err := handlers["modify_schedule"](ctx, json.RawMessage(`{"schedule_id":"`+schedules[0].ID+`","time":"10:45","enabled":false,"clear_context_on_start":false}`))
	require.NoError(t, err)
	require.Contains(t, modifyOut, "Updated schedule")
	require.Contains(t, modifyOut, "time→10:45")
	require.Contains(t, modifyOut, "enabled→false")
	modified, err := scheduleRepo.GetByID(ctx, schedules[0].ID)
	require.NoError(t, err)
	require.False(t, modified.ClearContextOnStart)
	require.False(t, modified.Enabled)

	lowerBoundOut, err := handlers["modify_schedule"](ctx, json.RawMessage(`{"schedule_id":"`+schedules[0].ID+`","interval":0}`))
	require.NoError(t, err)
	require.Contains(t, lowerBoundOut, "between 1 and 365")
	modifyDaysOut, err := handlers["modify_schedule"](ctx, json.RawMessage(`{"schedule_id":"`+schedules[0].ID+`","interval":365,"days":["fri"],"enabled":true,"clear_context_on_start":true}`))
	require.NoError(t, err)
	require.Contains(t, modifyDaysOut, "Updated schedule")
	modified, err = scheduleRepo.GetByID(ctx, schedules[0].ID)
	require.NoError(t, err)
	require.Equal(t, 365, modified.RepeatInterval)
	require.Equal(t, time.Friday, modified.RunAt.Local().Weekday())
	require.True(t, modified.Enabled)
	require.True(t, modified.ClearContextOnStart)
	require.NotNil(t, modified.NextRun)
	require.WithinDuration(t, modified.RunAt, *modified.NextRun, time.Second)

	foreign := &models.Project{Name: "Foreign Utility Actions"}
	require.NoError(t, projectRepo.Create(ctx, foreign))
	foreignTask := &models.Task{ProjectID: foreign.ID, Title: "Foreign scheduled target", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, foreignTask))
	foreignSchedule := &models.Schedule{TaskID: foreignTask.ID, RunAt: time.Now().UTC().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, foreignSchedule))
	for tool, payload := range map[string]string{
		"schedule_task":   `{"task_id":"` + foreignTask.ID + `","time":"09:30"}`,
		"modify_schedule": `{"schedule_id":"` + foreignSchedule.ID + `","enabled":false}`,
		"delete_schedule": `{"schedule_id":"` + foreignSchedule.ID + `"}`,
	} {
		out, err := handlers[tool](ctx, json.RawMessage(payload))
		require.NoError(t, err)
		require.Contains(t, out, "different project")
	}

	deleteOut, err := handlers["delete_schedule"](ctx, json.RawMessage(`{"schedule_id":"`+schedules[0].ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, deleteOut, "Deleted schedule")
	remaining, err := scheduleRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, remaining)
	updatedTask, err = taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryBacklog, updatedTask.Category)
}

func TestBuildChannelUtilityActionHandlersAutomationReadsRejectForeignProject(t *testing.T) {
	ctx := context.Background()
	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: "project-current"})

	_, err := handlers["list_automations"](ctx, json.RawMessage(`{"project_id":"project-foreign"}`))
	require.ErrorContains(t, err, `project_id "project-foreign" is outside the caller's authorized project context`)

	_, err = handlers["get_automation"](ctx, json.RawMessage(`{"automation_id":"automation-1","project_id":"project-foreign"}`))
	require.ErrorContains(t, err, `project_id "project-foreign" is outside the caller's authorized project context`)
}

func TestBuildChannelUtilityActionHandlersUpdateAutomationTemplate(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	automationRepo := env.Automations
	project := &models.Project{Name: "Channel Automation Update"}
	require.NoError(t, projectRepo.Create(ctx, project))
	foreign := &models.Project{Name: "Foreign Channel Automation Update"}
	require.NoError(t, projectRepo.Create(ctx, foreign))

	registry := NewAutomationAdapterRegistry()
	drafts := NewAutomationDraftService(automationRepo, registry)
	validator := NewAutomationSaveValidator(registry, drafts)
	compiler := NewAutomationCompiler(automationRepo, NewTaskService(taskRepo, nil, nil), taskRepo, scheduleRepo, validator)
	graphSvc := NewAutomationGraphService(automationRepo)

	candidate, err := drafts.TemplateCandidate(AutomationAdapterNativeSDLC)
	require.NoError(t, err)
	ApplyAutomationTemplateDefaultModel(&candidate)
	candidate.Name = "Channel Native SDLC"
	saved, err := compiler.Save(ctx, AutomationSaveRequest{ProjectID: project.ID, Source: "template", CreatedVia: "chat", Candidate: candidate})
	require.NoError(t, err)
	automationID := saved.Definition.Automation.ID
	currentRevision := CurrentAutomationTemplateRevision(AutomationAdapterNativeSDLC)
	require.Positive(t, currentRevision)
	runningNode := saved.Definition.Nodes[0]
	_, _, err = automationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context:        models.AutomationContext{ProjectID: project.ID},
		Binding:        models.AutomationBinding{AutomationID: automationID, VersionID: saved.Definition.Version.ID, NodeID: runningNode.ID},
		WorkItemKey:    "channel-summary:running",
		ActivityKey:    "channel-summary:running",
		ActivityType:   "test",
		ActivityStatus: models.AutomationActivityRunning,
	})
	require.NoError(t, err)
	err = env.Fixtures.SetAutomationTemplateRevision(ctx, project.ID, automationID, 0)
	require.NoError(t, err)

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{
		ProjectID:          project.ID,
		AutomationGraphSvc: graphSvc,
		AutomationDraftSvc: drafts,
		AutomationCompiler: compiler,
	})
	assertAutomationSummary := func(output, field string) {
		t.Helper()
		var response map[string]any
		require.NoError(t, json.Unmarshal([]byte(output), &response))
		var actual map[string]any
		if field == "automations" {
			automations, _ := response[field].([]any)
			require.Len(t, automations, 1)
			actual, _ = automations[0].(map[string]any)
		} else {
			actual, _ = response[field].(map[string]any)
		}
		automationID, _ := actual["id"].(string)
		card, err := graphSvc.RuntimeCardByID(ctx, project.ID, automationID)
		require.NoError(t, err)
		require.NotNil(t, card)
		expectedJSON, err := json.Marshal(AutomationCardSummary(*card))
		require.NoError(t, err)
		var expected map[string]any
		require.NoError(t, json.Unmarshal(expectedJSON, &expected))

		definition, err := env.Automations.GetDefinitionVersion(ctx, project.ID, card.Automation.ID, card.Version.ID)
		require.NoError(t, err)
		require.NotNil(t, definition)
		graphNodeCount := len(definition.Nodes)
		require.Equal(t, float64(graphNodeCount), expected["graph_node_count"])
		require.NotContains(t, expected, "node_count")
		for _, optionalTiming := range []string{"next_run", "last_run"} {
			if _, emitted := actual[optionalTiming]; !emitted {
				delete(expected, optionalTiming)
			}
		}

		require.Equal(t, expected, actual)
	}

	emptyOut, err := channelListAutomationsResult(ctx, graphSvc, foreign.ID, nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"automations":[],"pagination":{"limit":20,"offset":0,"returned":0,"has_more":false}}`, emptyOut)
	unknownOut, err := handlers["get_automation"](ctx, json.RawMessage(`{"automation_id":"unknown"}`))
	require.NoError(t, err)
	var unknown map[string]any
	require.NoError(t, json.Unmarshal([]byte(unknownOut), &unknown))
	require.False(t, unknown["found"].(bool))
	require.Contains(t, unknown["error"], `automation "unknown" not found in project `+project.ID)

	listOut, err := handlers["list_automations"](ctx, nil)
	require.NoError(t, err)
	require.Contains(t, listOut, `"template_update_available":true`)
	require.Contains(t, listOut, fmt.Sprintf(`"current_template_revision":%d`, currentRevision))
	var listed map[string]any
	require.NoError(t, json.Unmarshal([]byte(listOut), &listed))
	listedAutomations, _ := listed["automations"].([]any)
	require.Len(t, listedAutomations, 1)
	listedSummary, _ := listedAutomations[0].(map[string]any)
	listedCounts, _ := listedSummary["counts"].(map[string]any)
	require.Equal(t, float64(1), listedCounts["running"])
	require.NotEqual(t, listedSummary["graph_node_count"], listedCounts["running"])
	assertAutomationSummary(listOut, "automations")
	getOut, err := handlers["get_automation"](ctx, json.RawMessage(fmt.Sprintf(`{"automation_id":%q}`, automationID)))
	require.NoError(t, err)
	assertAutomationSummary(getOut, "automation")

	beforeGraphID := channelAutomationPublishedGraphID(t, env, automationID)
	updateOut, err := handlers["update_automation_template"](ctx, json.RawMessage(`{"name":" channel native sdlc "}`))
	require.NoError(t, err)
	require.Contains(t, updateOut, `"applied":true`)
	require.Contains(t, updateOut, fmt.Sprintf(`"template_revision":%d`, currentRevision))
	assertAutomationSummary(updateOut, "automation")
	afterGraphID := channelAutomationPublishedGraphID(t, env, automationID)
	require.NotEqual(t, beforeGraphID, afterGraphID)

	currentOut, err := handlers["update_automation_template"](ctx, json.RawMessage(fmt.Sprintf(`{"automation_id":%q}`, automationID)))
	require.NoError(t, err)
	require.Contains(t, currentOut, `"applied":false`)
	require.Contains(t, currentOut, `"reason":"already_current"`)
	assertAutomationSummary(currentOut, "automation")
	require.Equal(t, afterGraphID, channelAutomationPublishedGraphID(t, env, automationID))

	duplicateCandidate, err := drafts.TemplateCandidate(AutomationAdapterNativeSDLC)
	require.NoError(t, err)
	ApplyAutomationTemplateDefaultModel(&duplicateCandidate)
	duplicateCandidate.Name = "Duplicate Channel Review"
	firstDuplicate, err := compiler.Save(ctx, AutomationSaveRequest{ProjectID: project.ID, Source: "template", CreatedVia: "chat", Candidate: duplicateCandidate})
	require.NoError(t, err)
	secondDuplicate, err := compiler.Save(ctx, AutomationSaveRequest{ProjectID: project.ID, Source: "template", CreatedVia: "chat", Candidate: duplicateCandidate})
	require.NoError(t, err)
	firstDuplicateID := firstDuplicate.Definition.Automation.ID
	secondDuplicateID := secondDuplicate.Definition.Automation.ID
	firstDuplicateGraphID := channelAutomationPublishedGraphID(t, env, firstDuplicateID)
	secondDuplicateGraphID := channelAutomationPublishedGraphID(t, env, secondDuplicateID)
	duplicateIDs := []string{firstDuplicateID, secondDuplicateID}
	sort.Strings(duplicateIDs)
	_, err = handlers["update_automation_template"](ctx, json.RawMessage(`{"name":" duplicate channel review "}`))
	require.EqualError(t, err, fmt.Sprintf("update_automation_template: automation name %q is ambiguous in current project; use automation_id (%s)", "duplicate channel review", strings.Join(duplicateIDs, ", ")))
	require.Equal(t, firstDuplicateGraphID, channelAutomationPublishedGraphID(t, env, firstDuplicateID), "ambiguous name must not mutate the first Automation")
	require.Equal(t, secondDuplicateGraphID, channelAutomationPublishedGraphID(t, env, secondDuplicateID), "ambiguous name must not mutate the second Automation")

	foreignCandidate := candidate
	foreignCandidate.Name = "Foreign Channel Native SDLC"
	foreignSaved, err := compiler.Save(ctx, AutomationSaveRequest{ProjectID: foreign.ID, Source: "template", CreatedVia: "chat", Candidate: foreignCandidate})
	require.NoError(t, err)
	_, err = handlers["update_automation_template"](ctx, json.RawMessage(fmt.Sprintf(`{"automation_id":%q}`, foreignSaved.Definition.Automation.ID)))
	require.ErrorContains(t, err, "not found in current project")
}

func channelAutomationPublishedGraphID(t *testing.T, env *teststores.Env, automationID string) string {
	t.Helper()
	graphID, err := env.Fixtures.PublishedAutomationVersionID(t.Context(), automationID)
	require.NoError(t, err)
	return graphID
}

func TestBuildChannelUtilityActionHandlersListSchedulesDiscovery(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule Discovery"}
	require.NoError(t, projectRepo.Create(ctx, project))
	other := &models.Project{Name: "Other Discovery"}
	require.NoError(t, projectRepo.Create(ctx, other))

	now := time.Now().UTC().Truncate(time.Second)
	mkTask := func(projectID, title string) *models.Task {
		task := &models.Task{ProjectID: projectID, Title: title, Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
		require.NoError(t, taskRepo.Create(ctx, task))
		return task
	}
	mkSched := func(taskID string, repeat models.RepeatType, enabled bool, runAt time.Time) *models.Schedule {
		s := &models.Schedule{TaskID: taskID, RunAt: runAt, RepeatType: repeat, RepeatInterval: 1, Enabled: enabled, ClearContextOnStart: true}
		require.NoError(t, scheduleRepo.Create(ctx, s))
		return s
	}

	alphaTask := mkTask(project.ID, "Alpha nightly")
	betaTask := mkTask(project.ID, "Beta weekly")
	foreignTask := mkTask(other.ID, "Foreign task")
	alphaEnabled := mkSched(alphaTask.ID, models.RepeatDaily, true, now.Add(2*time.Hour))
	alphaDisabled := mkSched(alphaTask.ID, models.RepeatHours, false, now.Add(time.Hour))
	betaEnabled := mkSched(betaTask.ID, models.RepeatWeekly, true, now.Add(3*time.Hour))
	foreignSched := mkSched(foreignTask.ID, models.RepeatDaily, true, now.Add(time.Hour))

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, TaskRepo: taskRepo, ScheduleRepo: scheduleRepo})

	// Project isolation: only default-project schedule IDs appear.
	allOut, err := handlers["list_schedules"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Contains(t, allOut, `"ok":true`)
	require.Contains(t, allOut, `"total":3`)
	require.Contains(t, allOut, alphaEnabled.ID)
	require.Contains(t, allOut, betaEnabled.ID)
	require.Contains(t, allOut, "Alpha nightly")
	require.NotContains(t, allOut, foreignSched.ID)

	// Enabled filter.
	enabledOut, err := handlers["list_schedules"](ctx, json.RawMessage(`{"enabled":true}`))
	require.NoError(t, err)
	require.Contains(t, enabledOut, `"total":2`)
	require.NotContains(t, enabledOut, alphaDisabled.ID)

	// Task identity filter.
	betaOut, err := handlers["list_schedules"](ctx, json.RawMessage(`{"task_id":"`+betaTask.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, betaOut, `"total":1`)
	require.Contains(t, betaOut, betaEnabled.ID)
	require.NotContains(t, betaOut, alphaEnabled.ID)

	// Pagination bounds the page and reports has_more.
	pageOut, err := handlers["list_schedules"](ctx, json.RawMessage(`{"limit":2,"offset":0}`))
	require.NoError(t, err)
	require.Contains(t, pageOut, `"count":2`)
	require.Contains(t, pageOut, `"has_more":true`)
}

func TestBuildChannelUtilityActionHandlersViewPulseUsesUpcomingService(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	upcomingSvc := NewUpcomingService(env.Upcoming)
	project := &models.Project{Name: "Channel Pulse"}
	require.NoError(t, projectRepo.Create(ctx, project))
	other := &models.Project{Name: "Other Channel Pulse"}
	require.NoError(t, projectRepo.Create(ctx, other))

	pending := &models.Task{ProjectID: project.ID, Title: "Channel queued", Prompt: "queued prompt", Category: models.CategoryActive, Status: models.StatusPending, Priority: 3}
	require.NoError(t, taskRepo.Create(ctx, pending))
	scheduledTask := &models.Task{ProjectID: project.ID, Title: "Channel scheduled", Prompt: strings.Repeat("p", 250), Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, scheduledTask))
	foreignTask := &models.Task{ProjectID: other.ID, Title: "Foreign channel scheduled", Prompt: "foreign", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 4}
	require.NoError(t, taskRepo.Create(ctx, foreignTask))
	now := time.Now().UTC()
	scheduled := &models.Schedule{TaskID: scheduledTask.ID, RunAt: now.Add(-time.Hour), RepeatType: models.RepeatHours, RepeatInterval: 2, Enabled: true, ClearContextOnStart: true}
	require.NoError(t, scheduleRepo.Create(ctx, scheduled))
	foreignSchedule := &models.Schedule{TaskID: foreignTask.ID, RunAt: now.Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
	require.NoError(t, scheduleRepo.Create(ctx, foreignSchedule))

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, TaskRepo: taskRepo, ScheduleRepo: scheduleRepo, UpcomingSvc: upcomingSvc})
	out, err := handlers["view_pulse"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.NotContains(t, out, foreignTask.ID)
	require.NotContains(t, out, strings.Repeat("p", 225))

	var got struct {
		OK           bool   `json:"ok"`
		ProjectID    string `json:"project_id"`
		PendingTasks []struct {
			TaskID string `json:"task_id"`
		} `json:"pending_tasks"`
		ScheduledTasks []struct {
			TaskID      string `json:"task_id"`
			ScheduleID  string `json:"schedule_id"`
			RepeatLabel string `json:"repeat_label"`
		} `json:"scheduled_tasks"`
		TaskSummary struct {
			Scheduled struct {
				Overdue     int `json:"overdue"`
				DueToday    int `json:"due_today"`
				DueThisWeek int `json:"due_this_week"`
			} `json:"scheduled"`
		} `json:"task_summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.True(t, got.OK)
	require.Equal(t, project.ID, got.ProjectID)
	require.Len(t, got.PendingTasks, 1)
	require.Equal(t, pending.ID, got.PendingTasks[0].TaskID)
	require.Len(t, got.ScheduledTasks, 1)
	require.Equal(t, scheduledTask.ID, got.ScheduledTasks[0].TaskID)
	require.Equal(t, scheduled.ID, got.ScheduledTasks[0].ScheduleID)
	require.Equal(t, "every 2 hours", got.ScheduledTasks[0].RepeatLabel)
	require.Equal(t, 1, got.TaskSummary.Scheduled.Overdue)
	require.Equal(t, 1, got.TaskSummary.Scheduled.DueToday)
	require.Equal(t, 1, got.TaskSummary.Scheduled.DueThisWeek)
}

func TestBuildChannelUtilityActionHandlersListSchedulesIncludesEmptyDaysAndNullNextRun(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	scheduleRepo := env.Schedules
	project := &models.Project{Name: "Schedule Discovery Contract"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "One time", Prompt: "prompt", Category: models.CategoryScheduled, Status: models.StatusPending, Priority: 2}
	require.NoError(t, taskRepo.Create(ctx, task))
	schedule := &models.Schedule{TaskID: task.ID, RunAt: time.Now().UTC().Add(time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, scheduleRepo.Create(ctx, schedule))
	err := env.Fixtures.SetScheduleNextRun(ctx, schedule.ID, nil)
	require.NoError(t, err)

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, TaskRepo: taskRepo, ScheduleRepo: scheduleRepo})
	out, err := handlers["list_schedules"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)

	var result struct {
		Schedules []map[string]any `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Len(t, result.Schedules, 1)
	days, ok := result.Schedules[0]["days"]
	require.True(t, ok, "days must always be present")
	require.Equal(t, "", days)
	nextRun, ok := result.Schedules[0]["next_run"]
	require.True(t, ok, "next_run must always be present")
	require.Nil(t, nextRun)
}

func TestBuildChannelUtilityActionHandlersListChannelsReportsGitHubAppConnectionSafely(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	settingsRepo := env.Settings
	projectRepo := env.Projects
	project := &models.Project{Name: "Channel GitHub App Status"}
	require.NoError(t, projectRepo.Create(ctx, project))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModeApp))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingAppID, "12345"))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingAppSlug, "openvibely-app"))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingAppPrivateKey, "PRIVATE-KEY-MUST-NOT-LEAK"))
	require.NoError(t, settingsRepo.Set(ctx, githubSettingInstallationID, "67890"))
	require.NoError(t, settingsRepo.Set(ctx, githubSettingAccountLogin, "openvibely"))
	require.NoError(t, settingsRepo.Set(ctx, githubSettingAccountType, "Organization"))

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, SettingsRepo: settingsRepo})
	out, err := handlers["list_channels"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.NotContains(t, out, "PRIVATE-KEY-MUST-NOT-LEAK")

	var result struct {
		GitHub struct {
			Configured    bool   `json:"configured"`
			Connected     bool   `json:"connected"`
			Status        string `json:"status"`
			AuthMode      string `json:"auth_mode"`
			AccountLogin  string `json:"account_login"`
			AccountType   string `json:"account_type"`
			AppConfigured bool   `json:"app_configured"`
			PATConfigured bool   `json:"pat_configured"`
		} `json:"github"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.True(t, result.GitHub.Configured)
	require.True(t, result.GitHub.Connected)
	require.Equal(t, "connected", result.GitHub.Status)
	require.Equal(t, GitHubAuthModeApp, result.GitHub.AuthMode)
	require.Equal(t, "openvibely", result.GitHub.AccountLogin)
	require.Equal(t, "Organization", result.GitHub.AccountType)
	require.True(t, result.GitHub.AppConfigured)
	require.False(t, result.GitHub.PATConfigured)

	require.NoError(t, settingsRepo.Set(ctx, githubSettingInstallationID, ""))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingPAT, "PAT-MUST-NOT-LEAK"))
	out, err = handlers["list_channels"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.NotContains(t, out, "PAT-MUST-NOT-LEAK")
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.True(t, result.GitHub.Configured)
	require.False(t, result.GitHub.Connected)
	require.Equal(t, "configured_not_connected", result.GitHub.Status)
	require.Equal(t, GitHubAuthModeApp, result.GitHub.AuthMode)
	require.True(t, result.GitHub.PATConfigured)
}

func TestChannelServiceListChannelsIncludesProviderStatusAndCountsSafely(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	settingsRepo := env.Settings
	projectRepo := env.Projects
	emailAuthRepo := env.EmailAuth
	webhookRepo := env.Webhooks
	channelTargetRepo := env.ChannelTargets
	project := &models.Project{Name: "Channel Surface Complete Status"}
	require.NoError(t, projectRepo.Create(ctx, project))
	settings := map[string]string{
		SlackSettingClientID:          "SLACK-CLIENT-ID-MUST-NOT-LEAK",
		SlackSettingClientSecret:      "SLACK-CLIENT-SECRET-MUST-NOT-LEAK",
		SlackSettingBotToken:          "SLACK-BOT-TOKEN-MUST-NOT-LEAK",
		SlackSettingBotTokenSource:    SlackBotTokenSourceOAuth,
		SlackSettingTeamID:            "T-CHANNEL-STATUS",
		SlackSettingTeamName:          "Channel Status Team",
		SlackSettingBotUserID:         "B-CHANNEL-STATUS",
		SlackSettingSendResponses:     "false",
		TelegramSettingBotToken:       "TELEGRAM-BOT-TOKEN-MUST-NOT-LEAK",
		TelegramSettingSendResponses:  "false",
		TelegramSettingRichMessagesV2: "false",
		DiscordSettingBotToken:        "DISCORD-BOT-TOKEN-MUST-NOT-LEAK",
		DiscordSettingSendResponses:   "false",
		"x_consumer_key":              "X-CONSUMER-KEY-MUST-NOT-LEAK",
		"x_consumer_secret":           "X-CONSUMER-SECRET-MUST-NOT-LEAK",
		"x_access_token":              "X-ACCESS-TOKEN-MUST-NOT-LEAK",
		"x_access_token_secret":       "X-ACCESS-TOKEN-SECRET-MUST-NOT-LEAK",
		EmailSettingProvider:          EmailProviderCustom,
		EmailSettingAddress:           "bot@example.com",
		EmailSettingPassword:          "EMAIL-PASSWORD-MUST-NOT-LEAK",
		EmailSettingIMAPHost:          "imap.example.com",
		EmailSettingSMTPHost:          "smtp.example.com",
	}
	for key, value := range settings {
		require.NoError(t, settingsRepo.Set(ctx, key, value))
	}
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"))
	require.NoError(t, emailAuthRepo.Create(ctx, &models.EmailAuthorizedSender{ProjectID: project.ID, EmailAddress: "sender@example.com", DisplayName: "Sender", AddedBy: "test"}))
	require.NoError(t, webhookRepo.Create(ctx, &models.WebhookEndpoint{ProjectID: project.ID, Name: "Deploy", Enabled: true, PathToken: "WEBHOOK-PATH-TOKEN-MUST-NOT-LEAK", Secret: "WEBHOOK-SECRET-MUST-NOT-LEAK", DefaultPriority: 2}))
	teststores.PermitOutbound(t, env, project.ID, "slack", "channel", "C12345678")
	require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "target-1", ProjectID: project.ID, Platform: "slack", TargetKind: "channel", Name: "ops", TargetID: "RAW-TARGET-ID-MUST-NOT-LEAK", Home: true}))
	router := NewChannelMessageRouter(channelTargetRepo, settingsRepo)
	emailStatus := func(context.Context, string) EmailConnectionStatus {
		return EmailConnectionStatus{Configured: true, Running: true, Accounts: []EmailAccountStatus{{ConnectionID: "mail", Address: "bot@example.com", Provider: EmailProviderCustom, Status: "connected", InboundSenders: "access_list", SendResponses: true}}}
	}

	slackSvc := NewSlackService(settingsRepo, projectRepo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	slackSvc.SetEmailStatusProvider(emailStatus)
	slackSvc.SetWebhookRepo(webhookRepo)
	slackSvc.SetChannelMessageRouter(router)
	discordSvc := NewDiscordService(settingsRepo, projectRepo, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	discordSvc.SetEmailStatusProvider(emailStatus)
	discordSvc.SetWebhookRepo(webhookRepo)
	discordSvc.SetChannelMessageRouter(router)
	discordSvc.mu.Lock()
	discordSvc.lastStartError = "gateway unavailable\nsecond line\twith formatting"
	discordSvc.mu.Unlock()
	telegramSvc := &TelegramService{settingsRepo: settingsRepo, projectRepo: projectRepo}
	telegramSvc.SetEmailStatusProvider(emailStatus)
	telegramSvc.SetWebhookRepo(webhookRepo)
	telegramSvc.SetChannelMessageRouter(router)

	for _, tc := range []struct {
		name               string
		handlers           map[string]chatcontrol.RuntimeActionHandler
		wantSlackConnected bool
		wantDiscordError   bool
	}{
		{name: "slack", handlers: slackSvc.slackActionHandlers(project.ID, slackActionContext{TeamID: "T1", ChannelID: "C1", UserID: "U1"}, nil), wantSlackConnected: true},
		{name: "discord", handlers: discordSvc.discordActionHandlers(project.ID, discordActionContext{ChannelID: "C1", UserID: "U1"}, nil), wantDiscordError: true},
		{name: "telegram", handlers: telegramSvc.telegramActionHandlers(project.ID, 1001, 2002, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.handlers["list_channels"](ctx, json.RawMessage(`{}`))
			require.NoError(t, err)
			var result struct {
				ConfiguredChannelCount int      `json:"configured_channel_count"`
				ConfiguredChannels     []string `json:"configured_channels"`
				NoneConfigured         bool     `json:"none_configured"`
				Slack                  struct {
					Configured    bool   `json:"configured"`
					Connected     bool   `json:"connected"`
					Status        string `json:"status"`
					TeamName      string `json:"team_name"`
					TeamID        string `json:"team_id"`
					BotUserID     string `json:"bot_user_id"`
					SendResponses bool   `json:"send_responses"`
				} `json:"slack"`
				Telegram struct {
					Configured     bool   `json:"configured"`
					Running        bool   `json:"running"`
					Status         string `json:"status"`
					SendResponses  bool   `json:"send_responses"`
					RichMessagesV2 bool   `json:"rich_messages_v2"`
				} `json:"telegram"`
				Discord struct {
					Configured    bool   `json:"configured"`
					Connected     bool   `json:"connected"`
					Running       bool   `json:"running"`
					Status        string `json:"status"`
					SendResponses bool   `json:"send_responses"`
					LastError     string `json:"last_error"`
				} `json:"discord"`
				X struct {
					Configured bool   `json:"configured"`
					Status     string `json:"status"`
				} `json:"x"`
				Email struct {
					Configured bool                 `json:"configured"`
					Running    bool                 `json:"running"`
					Status     string               `json:"status"`
					Accounts   []EmailAccountStatus `json:"accounts"`
				} `json:"email"`
				Webhooks struct {
					Total      int  `json:"total"`
					Active     int  `json:"active"`
					Configured bool `json:"configured"`
				} `json:"webhooks"`
				OutboundTargets struct {
					Total              int  `json:"total"`
					Configured         bool `json:"configured"`
					ExplicitAllowed    bool `json:"explicit_unsaved_targets_allowed"`
					MessagingAvailable bool `json:"messaging_available"`
					ByPlatform         map[string]struct {
						Total int `json:"total"`
					} `json:"by_platform"`
				} `json:"outbound_message_targets"`
			}
			for _, secret := range []string{
				"SLACK-CLIENT-ID-MUST-NOT-LEAK",
				"SLACK-CLIENT-SECRET-MUST-NOT-LEAK",
				"SLACK-BOT-TOKEN-MUST-NOT-LEAK",
				"TELEGRAM-BOT-TOKEN-MUST-NOT-LEAK",
				"DISCORD-BOT-TOKEN-MUST-NOT-LEAK",
				"X-CONSUMER-KEY-MUST-NOT-LEAK",
				"X-CONSUMER-SECRET-MUST-NOT-LEAK",
				"X-ACCESS-TOKEN-MUST-NOT-LEAK",
				"X-ACCESS-TOKEN-SECRET-MUST-NOT-LEAK",
				"EMAIL-PASSWORD-MUST-NOT-LEAK",
				"WEBHOOK-PATH-TOKEN-MUST-NOT-LEAK",
				"WEBHOOK-SECRET-MUST-NOT-LEAK",
				"RAW-TARGET-ID-MUST-NOT-LEAK",
			} {
				require.NotContains(t, out, secret)
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			require.Equal(t, 5, result.ConfiguredChannelCount)
			require.Equal(t, []string{"slack", "telegram", "discord", "email", "webhooks"}, result.ConfiguredChannels)
			require.False(t, result.NoneConfigured)
			require.True(t, result.Slack.Configured)
			require.Equal(t, tc.wantSlackConnected, result.Slack.Connected)
			if tc.wantSlackConnected {
				require.Equal(t, "connected", result.Slack.Status)
			} else {
				require.Equal(t, "configured_not_connected", result.Slack.Status)
			}
			if tc.wantSlackConnected {
				require.Equal(t, "Channel Status Team", result.Slack.TeamName)
				require.Equal(t, "T-CHANNEL-STATUS", result.Slack.TeamID)
				require.Equal(t, "B-CHANNEL-STATUS", result.Slack.BotUserID)
			}
			require.False(t, result.Slack.SendResponses)
			require.True(t, result.Telegram.Configured)
			require.False(t, result.Telegram.Running)
			require.Equal(t, "configured_not_running", result.Telegram.Status)
			require.False(t, result.Telegram.SendResponses)
			require.False(t, result.Telegram.RichMessagesV2)
			require.True(t, result.Discord.Configured)
			require.False(t, result.Discord.Connected)
			require.False(t, result.Discord.Running)
			require.Equal(t, "gateway_offline", result.Discord.Status)
			if tc.wantDiscordError {
				require.Equal(t, "gateway unavailable second line with formatting", result.Discord.LastError)
			} else {
				require.Empty(t, result.Discord.LastError)
			}
			require.False(t, result.Discord.SendResponses)
			require.False(t, result.X.Configured, "legacy credentials cannot enable X")
			require.Equal(t, "not_configured", result.X.Status)
			require.True(t, result.Email.Configured)
			require.True(t, result.Email.Running)
			require.Equal(t, "running", result.Email.Status)
			require.Equal(t, emailStatus(ctx, project.ID).Accounts, result.Email.Accounts)
			require.NotContains(t, out, "authorized_sender_count")
			require.NotContains(t, out, "sender@example.com")
			require.True(t, result.Webhooks.Configured)
			require.Equal(t, 1, result.Webhooks.Total)
			require.Equal(t, 1, result.Webhooks.Active)
			require.True(t, result.OutboundTargets.Configured)
			require.False(t, result.OutboundTargets.ExplicitAllowed, "only the listed Slack destination is permitted")
			require.True(t, result.OutboundTargets.MessagingAvailable)
			require.Equal(t, 1, result.OutboundTargets.Total)
			require.Equal(t, 1, result.OutboundTargets.ByPlatform["slack"].Total)
			require.NotContains(t, out, `"home":`)
			require.NotContains(t, out, `"named":`)
		})
	}
}

func TestListChannelsManagedBotHealthAcrossChannelChats(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	const project = "default"
	store := env.ChannelConnections
	manager := channel.NewManager(6, store)
	defer manager.Shutdown(ctx)
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(store, manager, store.Authorize)
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	router.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	router.OpenBots(nil, nil, nil)
	providers := []string{"slack", "telegram", "discord"}
	for _, provider := range providers {
		router.native.bots[provider] = func(_ context.Context, settings persistence.SettingsStore) (botInstallation, error) {
			return &simulatedBot{provider: provider, settings: settings}, nil
		}
		require.NoError(t, router.ManageNative(ctx, project, NativeChange{
			Provider: provider, Operation: "save", Installation: "Support", Assignment: channel.Assignment{Active: true},
			BotValues: map[string]string{
				provider + "_bot_token":       "fixture-private-token",
				provider + "_send_responses":  "false",
				TelegramSettingRichMessagesV2: "false",
			},
		}))
	}
	bots := router.NativeAccounts(ctx, project)
	require.Len(t, bots, 3)
	for _, bot := range bots {
		require.Eventually(t, func() bool { return manager.Status(bot.Connection.ID, 0).State == "ready" }, 3*time.Second, 5*time.Millisecond)
	}
	slack := &SlackService{channelMessageRouter: router}
	telegram := &TelegramService{channelMessageRouter: router}
	discord := &DiscordService{channelMessageRouter: router}
	handlers := []chatcontrol.RuntimeActionHandler{
		slack.slackActionHandlers(project, slackActionContext{}, nil)["list_channels"],
		telegram.telegramActionHandlers(project, 1001, 2002, nil)["list_channels"],
		discord.discordActionHandlers(project, discordActionContext{}, nil)["list_channels"],
	}
	check := func(online, mixed bool) {
		t.Helper()
		for _, list := range handlers {
			out, err := list(ctx, json.RawMessage(`{}`))
			require.NoError(t, err)
			var got channelStatusActionResponse
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			require.Equal(t, providers, got.ConfiguredChannels)
			require.Equal(t, online, got.Slack.Connected)
			require.Equal(t, online, got.Slack.Running)
			require.Equal(t, online, got.Telegram.Running)
			require.Equal(t, online, got.Discord.Connected)
			require.Equal(t, online, got.Discord.Running)
			require.NotContains(t, out, "fixture-private-token")
			require.Equal(t, mixed, got.Slack.SendResponses)
			require.Equal(t, mixed, got.Telegram.SendResponses)
			require.Equal(t, mixed, got.Telegram.RichMessagesV2)
			require.Equal(t, mixed, got.Discord.SendResponses)
			for provider, accounts := range map[string][]ReplyAccountStatus{
				"slack": got.Slack.Accounts, "telegram": got.Telegram.Accounts, "discord": got.Discord.Accounts,
			} {
				var expected []ReplyAccountStatus
				for _, bot := range bots {
					if bot.Connection.Provider != provider {
						continue
					}
					on := bot.Connection.DisplayName == "Engineering"
					want := ReplyAccountStatus{ConnectionID: bot.Connection.ID, Name: bot.Connection.DisplayName, Enabled: true, SendResponses: &on}
					if provider == "telegram" {
						want.RichMessagesV2 = &on
					}
					expected = append(expected, want)
				}
				require.ElementsMatch(t, expected, accounts, provider)
			}
		}
	}
	check(true, false)
	for _, provider := range providers {
		require.NoError(t, router.ManageNative(ctx, project, NativeChange{Provider: provider, Operation: "save", Installation: "Engineering", Assignment: channel.Assignment{Active: true}, BotValues: map[string]string{provider + "_bot_token": "222"}}))
	}
	bots = router.NativeAccounts(ctx, project)
	require.Len(t, bots, 6)
	check(true, true)
	for _, bot := range bots {
		manager.Stop(bot.Connection.ID)
	}
	check(false, true)
}

func TestListChannelsAllowAllWithoutListedDestinations(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections
	c := channel.Connection{ID: "bot", Provider: "slack", Scope: "fixture", Account: "bot", OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "fixture", Enabled: true}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	list := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{
		ProjectID: "default", ChannelRouter: router, SettingsRepo: env.Settings,
	})["list_channels"]
	check := func(want bool, edits ...channel.Edit) {
		t.Helper()
		if len(edits) > 0 {
			nativePolicy(t, ctx, db, "default", "slack", edits...)
		}
		out, err := list(ctx, json.RawMessage(`{}`))
		require.NoError(t, err)
		var result channelStatusActionResponse
		require.NoError(t, json.Unmarshal([]byte(out), &result))
		require.Zero(t, result.OutboundTargets.Total)
		require.Equal(t, want, result.OutboundTargets.MessagingAvailable)
		require.Equal(t, want, result.OutboundTargets.ExplicitUnsavedTargetsAllowed)
		page, err := router.ListTargets(ctx, "default", 10, 0)
		require.NoError(t, err)
		require.Equal(t, want, len(page.Accounts) > 0)
		if want {
			require.Len(t, page.Accounts, 1)
			require.Equal(t, result.OutboundTargets.ByPlatform["slack"].AllowAllKinds, page.Accounts[0].AllowAllKinds)
		}
	}
	check(false, nativeMode("actions.send", "allow"), nativeMode("outbound.channel", "list"))
	check(true, nativeMode("outbound.channel", "all"))
	check(true, nativeMode("actions.send", "ask"))
	check(false, channel.Edit{IDs: []string{c.ID}, Field: "outbound.channel", Op: "mode", Mode: "list"})
	check(false, nativeMode("outbound.user", "all"))
	check(true, nativeMode("actions.dm", "ask"))
	check(true, channel.Edit{IDs: []string{c.ID}, Field: "outbound.channel", Op: "mode", Mode: "all"})
	require.NoError(t, env.Settings.Set(ctx, SendMessageAllowExplicitTargetsSetting+":default", "true"))
	check(false, channel.Edit{IDs: []string{c.ID}, Field: "actions.send", Op: "mode", Mode: "off"})
	check(true, channel.Edit{IDs: []string{c.ID}, Field: "actions.send", Op: "mode", Mode: "allow"})
	c.Enabled = false
	require.NoError(t, db.Save(ctx, c, 1))
	check(false)
}

func TestChannelServiceListChannelsUsesTargetSummaryStore(t *testing.T) {
	ctx := context.Background()
	store := &summaryOnlyChannelTargetStore{summary: persistence.ChannelTargetProjectSummary{
		Total:      4,
		Configured: true,
		ByPlatform: map[string]persistence.ChannelTargetPlatformSummary{
			"slack": {Total: 2, Home: 1, Named: 1, ByKind: map[string]int{"channel": 1, "user": 1}},
			"email": {Total: 2, Home: 0, Named: 1, ByKind: map[string]int{"email": 1, "address": 1}},
		},
	}}
	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{
		ProjectID:     "summary-project",
		ChannelRouter: NewChannelMessageRouter(store, nil),
	})
	out, err := handlers["list_channels"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.False(t, store.listCalled, "list_channels should use SummarizeByProject instead of materializing targets")

	var result struct {
		OutboundTargets struct {
			Total      int  `json:"total"`
			Configured bool `json:"configured"`
			ByPlatform map[string]struct {
				Total  int            `json:"total"`
				ByKind map[string]int `json:"by_kind"`
			} `json:"by_platform"`
		} `json:"outbound_message_targets"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, 4, result.OutboundTargets.Total)
	require.True(t, result.OutboundTargets.Configured)
	require.Equal(t, 2, result.OutboundTargets.ByPlatform["slack"].Total)
	require.Equal(t, map[string]int{"channel": 1, "user": 1}, result.OutboundTargets.ByPlatform["slack"].ByKind)
	require.Equal(t, 2, result.OutboundTargets.ByPlatform["email"].Total)
	require.Equal(t, map[string]int{"email": 1, "address": 1}, result.OutboundTargets.ByPlatform["email"].ByKind)

	store.summary = persistence.ChannelTargetProjectSummary{}
	out, err = handlers["list_channels"](ctx, json.RawMessage(`{}`))
	require.NoError(t, err)

	var emptyResult struct {
		OutboundTargets struct {
			Configured bool                       `json:"configured"`
			ByPlatform map[string]json.RawMessage `json:"by_platform"`
		} `json:"outbound_message_targets"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &emptyResult))
	require.False(t, emptyResult.OutboundTargets.Configured)
	require.NotNil(t, emptyResult.OutboundTargets.ByPlatform)
	require.Empty(t, emptyResult.OutboundTargets.ByPlatform)
}

type summaryOnlyChannelTargetStore struct {
	summary    persistence.ChannelTargetProjectSummary
	listCalled bool
}

func (s *summaryOnlyChannelTargetStore) SummarizeByProject(ctx context.Context, projectID string) (persistence.ChannelTargetProjectSummary, error) {
	return s.summary, nil
}

func (s *summaryOnlyChannelTargetStore) ListByProject(ctx context.Context, projectID string) ([]models.ChannelTarget, error) {
	s.listCalled = true
	return nil, fmt.Errorf("ListByProject should not be called")
}

func (s *summaryOnlyChannelTargetStore) ListAllowAllAccounts(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelSendingAccount, error) {
	s.listCalled = true
	return nil, fmt.Errorf("ListAllowAllAccounts should not be called")
}

func (s *summaryOnlyChannelTargetStore) ListByProjectPage(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelTarget, error) {
	s.listCalled = true
	return nil, fmt.Errorf("ListByProjectPage should not be called")
}

func (s *summaryOnlyChannelTargetStore) FindHome(ctx context.Context, projectID, platform string) (*models.ChannelTarget, error) {
	return nil, nil
}

func (s *summaryOnlyChannelTargetStore) FindByName(ctx context.Context, projectID, platform, name string) (*models.ChannelTarget, error) {
	return nil, nil
}

func (s *summaryOnlyChannelTargetStore) FindByTarget(ctx context.Context, projectID, platform, targetID, threadID string) (*models.ChannelTarget, error) {
	return nil, nil
}

func (s *summaryOnlyChannelTargetStore) FindByTargetAndKind(ctx context.Context, projectID, platform, targetID, threadID, targetKind string) (*models.ChannelTarget, error) {
	return nil, nil
}

func (s *summaryOnlyChannelTargetStore) RecordSend(ctx context.Context, send models.ChannelMessageSend) error {
	return nil
}

func TestBuildChannelUtilityActionHandlersModelAndProjectInfo(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	settingsRepo := env.Settings
	llmConfigRepo := env.LLMConfigs
	project := &models.Project{Name: "Info Project", Description: "Details"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Default Model", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	require.NoError(t, taskRepo.Create(ctx, &models.Task{ProjectID: project.ID, Title: "Info task", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}))

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, TaskRepo: taskRepo, ProjectRepo: projectRepo, SettingsRepo: settingsRepo, LLMConfigRepo: llmConfigRepo})
	modelsOut, err := handlers["list_models"](ctx, nil)
	require.NoError(t, err)
	require.Contains(t, modelsOut, "Default Model")
	projectOut, err := handlers["project_info"](ctx, nil)
	require.NoError(t, err)
	require.Contains(t, projectOut, "Info Project")
	require.Contains(t, projectOut, "Total tasks: 1")
}

func TestBuildChannelUtilityActionHandlersModelStatusToolsUseCompactRuntimeSummaries(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	ctx := testOrgContext(t)
	projectRepo := db.Projects
	settingsRepo := db.Settings
	llmConfigRepo := db.LLMConfigs
	project := &models.Project{Name: "Channel Compact Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	teststores.ClearLLMConfigs(t, db.LLMConfigs)

	largeBody := strings.Repeat("large-provider-json", 4096)
	defaultModel := &models.LLMConfig{
		Name: "Channel Default Model", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey,
		Model: "channel-default-model", IsDefault: true, APIKey: "secret-key",
		ExtraBodyJSON: largeBody, CustomAuthConfigJSON: `{"signing_secret":"secret"}`,
		CustomAuthStateJSON: `{"token":"secret"}`, MixtureConfigJSON: `{"large":"` + largeBody + `"}`,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, defaultModel))
	customModel := &models.LLMConfig{
		Name: "Channel Compact Model", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth,
		Model: "channel-compact-model", APIKey: "secret-key", OAuthAccessToken: "secret-token",
		OAuthRefreshToken: "secret-refresh", OAuthClientSecret: "secret-client", BaseURL: "https://example.com/v1/",
		ModelsURL: "https://example.com/models", OAuthAuthorizeURL: "https://example.com/auth", OAuthTokenURL: "https://example.com/token",
		ExtraHeadersJSON: `{"secret":"header"}`, ExtraBodyJSON: largeBody,
		CustomAuthConfigJSON: `{"signing_secret":"secret"}`, CustomAuthStateJSON: `{"token":"secret"}`,
		MixtureConfigJSON: `{"large":"` + largeBody + `"}`, MaxWorkers: 4, WorkerTimeout: 30,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, customModel))

	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{
		ProjectID: project.ID, ProjectRepo: projectRepo, SettingsRepo: settingsRepo, LLMConfigRepo: llmConfigRepo,
	})

	counter.Reset()
	counter.SetEnabled(true)
	modelsOut, err := handlers["list_models"](ctx, nil)
	require.NoError(t, err)
	getOut, err := handlers["get_model"](ctx, json.RawMessage(`{"name":" channel compact model "}`))
	require.NoError(t, err)
	settingsOut, err := handlers["view_settings"](ctx, nil)
	require.NoError(t, err)
	counter.SetEnabled(false)

	require.Contains(t, modelsOut, "Channel Default Model (default)")
	require.Contains(t, modelsOut, "Channel Compact Model")
	require.Contains(t, modelsOut, "max_workers: 4")
	require.Contains(t, getOut, "Model: Channel Compact Model")
	require.Contains(t, getOut, "Provider: openai_compatible")
	require.Contains(t, getOut, "max_workers: 4")
	require.Contains(t, settingsOut, "- Configured models: 2")
	for _, out := range []string{modelsOut, getOut, settingsOut} {
		require.NotContains(t, out, "secret")
		require.NotContains(t, out, largeBody)
	}
	require.Equal(t, 2, counter.Snapshot().ModelRuntimeListReads)
	require.Equal(t, 1, counter.Snapshot().ModelRuntimeLookupReads)
	require.Equal(t, 3, counter.Snapshot().ModelReads)
}

func TestBuildChannelTaskActionHandlersCreateTaskValidatesSharedInput(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Channel Create Validation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	handlers := buildChannelTaskActionHandlers(channelTaskActionHandlerOptions{
		ProjectID: project.ID,
		TaskSvc:   NewTaskService(taskRepo, nil, nil),
	})

	for _, tt := range []struct {
		name      string
		input     json.RawMessage
		wantError string
	}{
		{name: "blank", input: nil, wantError: "create_task requires title and prompt"},
		{name: "whitespace", input: json.RawMessage(" \n\t "), wantError: "create_task requires title and prompt"},
		{name: "missing title", input: json.RawMessage(`{"prompt":"Do channel work"}`), wantError: "create_task requires title and prompt"},
		{name: "missing prompt", input: json.RawMessage(`{"title":"Channel task"}`), wantError: "create_task requires title and prompt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := handlers["create_task"](ctx, tt.input)
			require.ErrorContains(t, err, tt.wantError)
			require.Empty(t, out)
			tasks, listErr := taskRepo.ListByProject(ctx, project.ID, "")
			require.NoError(t, listErr)
			require.Empty(t, tasks)
		})
	}

	out, err := handlers["create_task"](ctx, json.RawMessage(`{"title":" Channel success ","prompt":"Do channel work"}`))
	require.NoError(t, err)
	require.Contains(t, out, "Channel success")
	tasks, err := taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, "Channel success", tasks[0].Title)
	require.Equal(t, 2, tasks[0].Priority)
}

func TestBuildChannelTaskActionHandlersCreateTaskUsesSharedLogicAndOriginCallback(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	ctx := testOrgContext(t)
	projectRepo := db.Projects
	llmConfigRepo := db.LLMConfigs
	taskRepo := db.Tasks
	project := &models.Project{Name: "Channel Actions"}
	require.NoError(t, projectRepo.Create(ctx, project))
	largeProviderJSON := strings.Repeat("large-provider-json", 4096)
	agent := &models.LLMConfig{
		Name: "Default", Provider: models.ProviderTest, Model: "test", IsDefault: true,
		APIKey: "secret-api-key", OAuthAccessToken: "secret-oauth-token", OAuthRefreshToken: "secret-refresh-token",
		OAuthClientSecret: "secret-client-secret", BaseURL: "https://example.com/v1/", ExtraHeadersJSON: `{"X-Secret":"value"}`,
		ExtraBodyJSON: largeProviderJSON, CustomAuthConfigJSON: `{"signing_secret":"secret"}`,
		CustomAuthStateJSON: `{"access":"secret"}`, MixtureConfigJSON: `{"large":"` + largeProviderJSON + `"}`,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	collector := newChannelActionSummaryCollector()
	var callbackTaskIDs []string
	handlers := buildChannelTaskActionHandlers(channelTaskActionHandlerOptions{
		ProjectID:     project.ID,
		TaskSvc:       NewTaskService(taskRepo, nil, nil),
		LLMConfigRepo: llmConfigRepo,
		Collector:     collector,
		OnTasksCreated: func(_ context.Context, _ []TaskCreationRequest, tasks []models.Task) error {
			for _, task := range tasks {
				callbackTaskIDs = append(callbackTaskIDs, task.ID)
			}
			return nil
		},
	})
	payload, err := json.Marshal(TaskCreationRequest{Title: "Shared action task", Prompt: "Do shared work"})
	require.NoError(t, err)

	counter.Reset()
	counter.SetEnabled(true)
	summary, err := handlers["create_task"](ctx, payload)
	counter.SetEnabled(false)
	require.NoError(t, err)
	require.Contains(t, summary, "Shared action task")
	require.Contains(t, summary, "[TASK_ID:")
	require.Len(t, callbackTaskIDs, 1)
	created, err := taskRepo.GetByID(ctx, callbackTaskIDs[0])
	require.NoError(t, err)
	require.NotNil(t, created)
	require.Equal(t, project.ID, created.ProjectID)
	require.Equal(t, 2, created.Priority)
	require.NotNil(t, created.AgentID)
	require.Equal(t, agent.ID, *created.AgentID)
	require.Contains(t, strings.Join(collector.createdLines, "\n"), callbackTaskIDs[0])
	require.Equal(t, 1, counter.Snapshot().ModelCreationSelectionReads)
	require.Equal(t, 1, counter.Snapshot().ModelOwnershipChecks)
	require.Equal(t, 1, counter.Snapshot().ModelReads)
}

func TestBuildChannelTaskActionHandlersEditTaskUpdatesPrimaryAgentDefinition(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Channel Edit Primary Agent"}
	require.NoError(t, projectRepo.Create(ctx, project))
	llmConfigRepo := env.LLMConfigs
	modelConfig := &models.LLMConfig{Name: "Channel Model", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, llmConfigRepo.Create(ctx, modelConfig))
	agentRepo := env.Agents
	agentDef := &models.Agent{Name: "Channel Reviewer", Key: "channel_reviewer", Enabled: true, SelectableAsPrimary: true}
	require.NoError(t, agentRepo.Create(ctx, agentDef))
	taskSvc := NewTaskService(taskRepo, nil, nil)
	taskSvc.SetAgentRepo(agentRepo)
	task := &models.Task{ProjectID: project.ID, Title: "Channel edit target", Prompt: "Prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, AgentID: &modelConfig.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	collector := newChannelActionSummaryCollector()
	handlers := buildChannelTaskActionHandlers(channelTaskActionHandlerOptions{ProjectID: project.ID, TaskSvc: taskSvc, Collector: collector})

	payload, err := json.Marshal(TaskEditRequest{ID: task.ID, Agent: agentDef.Name})
	require.NoError(t, err)
	summary, err := handlers["edit_task"](ctx, payload)
	require.NoError(t, err)
	require.Contains(t, summary, "Edited 1 task(s)")
	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.AgentDefinitionID)
	require.Equal(t, agentDef.ID, *updated.AgentDefinitionID)
	require.NotNil(t, updated.AgentID)
	require.Equal(t, modelConfig.ID, *updated.AgentID)

	clearPayload, err := json.Marshal(TaskEditRequest{ID: task.ID, ClearAgentDefinition: true})
	require.NoError(t, err)
	clearSummary, err := handlers["edit_task"](ctx, clearPayload)
	require.NoError(t, err)
	require.Contains(t, clearSummary, "Edited 1 task(s)")
	updated, err = taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, updated.AgentDefinitionID)
	require.NotNil(t, updated.AgentID)
	require.Equal(t, modelConfig.ID, *updated.AgentID)
	require.Contains(t, strings.Join(collector.editedLines, "\n"), task.ID)
}

func TestBuildChannelTaskActionHandlersEditTaskRejectsInvalidPriority(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Channel Edit Invalid Priority"}
	require.NoError(t, projectRepo.Create(ctx, project))
	taskSvc := NewTaskService(taskRepo, nil, nil)
	task := &models.Task{ProjectID: project.ID, Title: "Channel invalid priority target", Prompt: "Prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 3}
	require.NoError(t, taskRepo.Create(ctx, task))
	handlers := buildChannelTaskActionHandlers(channelTaskActionHandlerOptions{ProjectID: project.ID, TaskSvc: taskSvc})

	for _, priority := range []int{0, 5} {
		t.Run(fmt.Sprintf("priority %d", priority), func(t *testing.T) {
			payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Should Not Persist","priority":%d}`, task.ID, priority))
			summary, err := handlers["edit_task"](ctx, payload)
			require.Error(t, err)
			require.Contains(t, err.Error(), "edit_task: no tasks were updated")
			require.Contains(t, summary, "Failed to edit 1 task(s)")
			require.Contains(t, summary, ErrInvalidTaskPriority.Error())

			updated, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.NotNil(t, updated)
			require.Equal(t, "Channel invalid priority target", updated.Title)
			require.Equal(t, 3, updated.Priority)
		})
	}
}

func TestChannelListAgentsResultUsesRuntimeSummariesAndPreservesOutput(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	repo := env.Agents
	teststores.ClearAgents(t, env.Agents)

	agents := []*models.Agent{
		{Name: "Alpha Agent", Description: "alpha description", Model: "inherit", Skills: []models.SkillConfig{{Name: "one"}}, Enabled: true, SelectableAsPrimary: true},
		{Name: "Bravo Agent", Description: "bravo description", Model: "gpt-5", MCPServers: []models.MCPServerConfig{{Name: "one"}, {Name: "two"}}, Enabled: true, SelectableAsPrimary: true},
		{Name: "Archived Agent", Description: "hidden", Model: "gpt-5", GeneratedStatus: models.AgentStatusArchived, Enabled: true, SelectableAsPrimary: true},
	}
	for _, agent := range agents {
		require.NoError(t, repo.Create(ctx, agent))
	}

	out := channelListAgentsResult(ctx, repo, "")
	alphaLine := "- Alpha Agent — alpha description, 1 skills, 0 MCP servers"
	bravoLine := "- Bravo Agent — bravo description, model: gpt-5, 0 skills, 2 MCP servers"
	require.Contains(t, out, "Configured Agents:")
	require.Contains(t, out, alphaLine)
	require.Contains(t, out, bravoLine)
	require.NotContains(t, out, "Archived Agent")
	require.Less(t, strings.Index(out, alphaLine), strings.Index(out, bravoLine), "agents should remain ordered by name ASC")

	require.Equal(t, "Agent definitions not available.", channelListAgentsResult(ctx, nil, ""))
	require.Equal(t, "Channel unavailable.", channelListAgentsResult(ctx, nil, "Channel unavailable."))

	teststores.ClearAgents(t, env.Agents)
	// Simulate an empty catalog without bypassing system agent deletion protection.
	remaining, err := env.Agents.ListIncludingArchived(ctx)
	require.NoError(t, err)
	for _, a := range remaining {
		require.NoError(t, env.Fixtures.SetAgentArchivedAt(ctx, a.ID, time.Now()))
	}

	require.Equal(t, "No agents configured.", channelListAgentsResult(ctx, repo, ""))
}

type fakeProjectCloneProvider struct {
	cloneFn func(ctx context.Context, projectID, repoURL string) (string, string, error)
}

func (f fakeProjectCloneProvider) CloneProjectRepo(ctx context.Context, projectID, repoURL string) (string, string, error) {
	if f.cloneFn != nil {
		return f.cloneFn(ctx, projectID, repoURL)
	}
	return "/tmp/openvibely-test/" + projectID, "https://github.com/acme/widgets", nil
}

func projectWorkerAdmin(t *testing.T, store persistence.OrganizationStore) context.Context {
	t.Helper()
	require.NoError(t, store.InitializeServerAdmin(t.Context(), true))
	return models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, IsServerAdmin: true})
}

func projectRuntimeWorkers(store persistence.OrganizationStore, limit int) *WorkerService {
	workers := NewWorkerService(nil, limit, nil)
	workers.SetRunAuthorization(nil, store, nil, false)
	return workers
}

func TestCreateProjectWorkerLimitRequiresServerAdmin(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	// The organization owner has no stored server grant, despite the stale flag.
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner", IsServerAdmin: true})
	clones := 0
	opts := CreateGitHubProjectRuntimeOptions{WorkerSvc: projectRuntimeWorkers(env.Organizations, 1), ProjectSvc: NewProjectService(env.Projects), GitHubSvc: fakeProjectCloneProvider{cloneFn: func(ctx context.Context, id, url string) (string, string, error) {
		clones++
		return "/repos/" + id, url, nil
	}}}
	before, err := env.Projects.List(ctx)
	require.NoError(t, err)
	for _, caller := range []context.Context{ctx, owner} {
		out, err := ExecuteCreateGitHubProjectRuntime(caller, json.RawMessage(`{"name":"Limited","repo_url":"https://github.com/acme/widgets","max_workers":2}`), opts)
		require.NoError(t, err)
		var resp createGitHubProjectRuntimeResponse
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		require.False(t, resp.OK)
		require.Contains(t, resp.Error, "Server admin")
	}
	after, err := env.Projects.List(ctx)
	require.NoError(t, err)
	require.Len(t, after, len(before))
	require.Zero(t, clones)
	out, err := ExecuteCreateGitHubProjectRuntime(owner, json.RawMessage(`{"name":"Ordinary","repo_url":"https://github.com/acme/widgets"}`), opts)
	require.NoError(t, err)
	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK, resp.Error)
	require.Equal(t, 1, clones)
}

func TestExecuteCreateGitHubProjectRuntimeCreatesGitHubBackedProject(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	modelRepo := env.LLMConfigs
	model := &models.LLMConfig{Name: "Project Default", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, modelRepo.Create(ctx, model))

	var cloneProjectID, cloneRepoURL string
	out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(fmt.Sprintf(`{"name":" Runtime GitHub Project ","description":"from chat","repo_url":"https://github.com/acme/widgets","default_agent_config_id":%q,"max_workers":3}`, model.ID)), CreateGitHubProjectRuntimeOptions{
		WorkerSvc:  projectRuntimeWorkers(env.Organizations, 0),
		ProjectSvc: projectSvc,
		GitHubSvc: fakeProjectCloneProvider{cloneFn: func(ctx context.Context, projectID, repoURL string) (string, string, error) {
			cloneProjectID = projectID
			cloneRepoURL = repoURL
			return "/repos/" + projectID, "https://github.com/acme/widgets", nil
		}},
	})
	require.NoError(t, err)

	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK)
	require.NotEmpty(t, resp.ProjectID)
	require.Equal(t, "Runtime GitHub Project", resp.Name)
	require.Equal(t, "https://github.com/acme/widgets", resp.RepoURL)
	require.True(t, resp.RepoPathPresent)
	require.False(t, resp.Switched)
	require.Equal(t, resp.ProjectID, cloneProjectID)
	require.Equal(t, "https://github.com/acme/widgets", cloneRepoURL)

	created, err := projectRepo.GetByID(ctx, resp.ProjectID)
	require.NoError(t, err)
	require.NotNil(t, created)
	require.Equal(t, "Runtime GitHub Project", created.Name)
	require.Equal(t, "from chat", created.Description)
	require.Equal(t, "/repos/"+resp.ProjectID, created.RepoPath)
	require.Equal(t, "https://github.com/acme/widgets", created.RepoURL)
	require.NotNil(t, created.DefaultAgentConfigID)
	require.Equal(t, model.ID, *created.DefaultAgentConfigID)
	require.NotNil(t, created.MaxWorkers)
	require.Equal(t, 3, *created.MaxWorkers)
}

func TestExecuteCreateGitHubProjectRuntimeRejectsUnsupportedWorkerLimitsBeforeSideEffects(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	cloneCalls := 0
	opts := CreateGitHubProjectRuntimeOptions{
		WorkerSvc:  projectRuntimeWorkers(env.Organizations, 0),
		ProjectSvc: projectSvc,
		GitHubSvc: fakeProjectCloneProvider{cloneFn: func(ctx context.Context, projectID, repoURL string) (string, string, error) {
			cloneCalls++
			return "/repos/" + projectID, repoURL, nil
		}},
	}

	for _, tc := range []struct {
		name       string
		maxWorkers int
	}{
		{name: "negative", maxWorkers: -1},
		{name: "zero", maxWorkers: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectName := "Invalid Worker Limit " + tc.name
			out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(fmt.Sprintf(`{"name":%q,"repo_url":"https://github.com/acme/%s","max_workers":%d}`, projectName, tc.name, tc.maxWorkers)), opts)
			require.NoError(t, err)

			var resp createGitHubProjectRuntimeResponse
			require.NoError(t, json.Unmarshal([]byte(out), &resp))
			require.False(t, resp.OK)
			require.Contains(t, resp.Error, "max_workers")

			projects, err := projectRepo.List(ctx)
			require.NoError(t, err)
			for _, project := range projects {
				require.NotEqual(t, projectName, project.Name)
			}
		})
	}

	require.Zero(t, cloneCalls, "invalid worker limits must be rejected before cloning")
}

func TestExecuteCreateGitHubProjectRuntimeAllowsWorkerLimitAboveTen(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	cloneCalls := 0

	out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(`{"name":"High Limit Project","repo_url":"https://github.com/acme/high-limit","max_workers":100}`), CreateGitHubProjectRuntimeOptions{
		WorkerSvc:  projectRuntimeWorkers(env.Organizations, 0),
		ProjectSvc: projectSvc,
		GitHubSvc: fakeProjectCloneProvider{cloneFn: func(ctx context.Context, projectID, repoURL string) (string, string, error) {
			cloneCalls++
			return "/repos/" + projectID, repoURL, nil
		}},
	})
	require.NoError(t, err)

	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK, resp.Error)
	require.Equal(t, 1, cloneCalls)
	created, err := projectRepo.GetByID(ctx, resp.ProjectID)
	require.NoError(t, err)
	require.NotNil(t, created)
	require.NotNil(t, created.MaxWorkers)
	require.Equal(t, 100, *created.MaxWorkers)
}

func TestExecuteCreateGitHubProjectRuntimeHonorsFiniteGlobalWorkerLimit(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	workerSvc := projectRuntimeWorkers(env.Organizations, 25)
	cloneCalls := 0
	opts := CreateGitHubProjectRuntimeOptions{
		ProjectSvc: projectSvc,
		WorkerSvc:  workerSvc,
		GitHubSvc: fakeProjectCloneProvider{cloneFn: func(ctx context.Context, projectID, repoURL string) (string, string, error) {
			cloneCalls++
			return "/repos/" + projectID, repoURL, nil
		}},
	}

	for _, limit := range []int{20, 25} {
		name := fmt.Sprintf("Finite Global Project %d", limit)
		out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(fmt.Sprintf(`{"name":%q,"repo_url":"https://github.com/acme/%d","max_workers":%d}`, name, limit, limit)), opts)
		require.NoError(t, err)
		var resp createGitHubProjectRuntimeResponse
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		require.True(t, resp.OK, resp.Error)
	}

	out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(`{"name":"Over Global Project","repo_url":"https://github.com/acme/over-global","max_workers":26}`), opts)
	require.NoError(t, err)
	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.False(t, resp.OK)
	require.Contains(t, resp.Error, "global worker limit")
	require.Equal(t, 2, cloneCalls, "a project over the finite global limit must be rejected before cloning")
	projects, err := projectRepo.List(ctx)
	require.NoError(t, err)
	for _, project := range projects {
		require.NotEqual(t, "Over Global Project", project.Name)
	}
}

func TestExecuteCreateGitHubProjectRuntimeRollsBackOnCloneFailure(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)

	out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(`{"name":"Rollback Project","repo_url":"https://github.com/acme/fails"}`), CreateGitHubProjectRuntimeOptions{
		ProjectSvc: projectSvc,
		GitHubSvc: fakeProjectCloneProvider{cloneFn: func(ctx context.Context, projectID, repoURL string) (string, string, error) {
			return "", "", fmt.Errorf("clone failed for safe test")
		}},
	})
	require.NoError(t, err)
	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.False(t, resp.OK)
	require.Contains(t, resp.Error, "failed to clone")

	projects, err := projectRepo.List(ctx)
	require.NoError(t, err)
	for _, p := range projects {
		require.NotEqual(t, "Rollback Project", p.Name)
	}
}

func TestExecuteCreateGitHubProjectRuntimeRejectsLocalPathAndCreateDirectoryInput(t *testing.T) {
	env := teststores.New(t)
	ctx := context.Background()
	projectSvc := NewProjectService(env.Projects)
	opts := CreateGitHubProjectRuntimeOptions{ProjectSvc: projectSvc, GitHubSvc: fakeProjectCloneProvider{}}

	for _, tc := range []struct {
		name    string
		payload string
		want    string
	}{
		{name: "repo_path field", payload: `{"name":"Local","repo_url":"https://github.com/acme/widgets","repo_path":"/tmp/widgets"}`, want: `repo_path`},
		{name: "create_directory field", payload: `{"name":"Local","repo_url":"https://github.com/acme/widgets","create_directory":true}`, want: `create_directory`},
		{name: "absolute local repo_url", payload: `{"name":"Local","repo_url":"/tmp/widgets"}`, want: `local filesystem paths`},
		{name: "bare path repo_url", payload: `{"name":"Local","repo_url":"tmp/widgets"}`, want: `local filesystem paths`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(tc.payload), opts)
			require.NoError(t, err)
			var resp createGitHubProjectRuntimeResponse
			require.NoError(t, json.Unmarshal([]byte(out), &resp))
			require.False(t, resp.OK)
			require.Contains(t, resp.Error, tc.want)
		})
	}
}

func TestExecuteCreateGitHubProjectRuntimeSwitchAfterCreateWhenSupported(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectSvc := NewProjectService(env.Projects)
	var switchedTo string

	out, err := ExecuteCreateGitHubProjectRuntime(ctx, json.RawMessage(`{"name":"Switchable","repo_url":"https://github.com/acme/switchable","switch_after_create":true}`), CreateGitHubProjectRuntimeOptions{
		ProjectSvc: projectSvc,
		GitHubSvc:  fakeProjectCloneProvider{},
		SwitchProject: func(ctx context.Context, project *models.Project) error {
			switchedTo = project.ID
			return nil
		},
	})
	require.NoError(t, err)
	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK)
	require.True(t, resp.Switched)
	require.Equal(t, resp.ProjectID, switchedTo)
}

func TestSlackTelegramDiscordRuntimesCreateGitHubProject(t *testing.T) {
	ctx := testOrgContext(t)

	tests := []struct {
		name       string
		repoSuffix string
		runtime    func(projectID string, projectRepo persistence.ProjectStore, projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider) *llmcontracts.RuntimeTools
	}{
		{
			name:       "Slack",
			repoSuffix: "slack-runtime",
			runtime: func(projectID string, projectRepo persistence.ProjectStore, projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider) *llmcontracts.RuntimeTools {
				svc := &SlackService{projectRepo: projectRepo, userProjects: map[string]string{}}
				svc.SetProjectCreationServices(projectSvc, githubSvc, nil, nil)
				return svc.buildSlackActionToolRuntime(projectID, slackActionContext{TeamID: "T1", UserID: "U1"}, nil)
			},
		},
		{
			name:       "Telegram",
			repoSuffix: "telegram-runtime",
			runtime: func(projectID string, projectRepo persistence.ProjectStore, projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider) *llmcontracts.RuntimeTools {
				svc := &TelegramService{projectRepo: projectRepo, userProjects: map[int64]string{}, userProjectVersions: map[int64]uint64{}}
				svc.SetProjectCreationServices(projectSvc, githubSvc, nil, nil)
				return svc.buildTelegramActionToolRuntime(projectID, 12345, 67890, nil)
			},
		},
		{
			name:       "Discord",
			repoSuffix: "discord-runtime",
			runtime: func(projectID string, projectRepo persistence.ProjectStore, projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider) *llmcontracts.RuntimeTools {
				svc := &DiscordService{projectRepo: projectRepo, userProjects: map[string]string{}}
				svc.SetProjectCreationServices(projectSvc, githubSvc, nil, nil)
				return svc.buildDiscordActionToolRuntime(projectID, discordActionContext{ChannelID: "C1", UserID: "U1"}, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := teststores.New(t)
			projectRepo := env.Projects
			projectSvc := NewProjectService(projectRepo)
			current := &models.Project{Name: tt.name + " Current Project"}
			require.NoError(t, projectRepo.Create(ctx, current))

			normalizedURL := "https://github.com/acme/" + tt.repoSuffix
			cloneSvc := fakeProjectCloneProvider{cloneFn: func(ctx context.Context, projectID, repoURL string) (string, string, error) {
				require.Equal(t, normalizedURL, repoURL)
				return "/repos/" + projectID, normalizedURL, nil
			}}
			rt := tt.runtime(current.ID, projectRepo, projectSvc, cloneSvc)
			require.NotNil(t, rt)

			payload := json.RawMessage(fmt.Sprintf(`{"name":%q,"repo_url":%q,"switch_after_create":true}`, tt.name+" Created Project", normalizedURL))
			out, handled, isErr, err := rt.Executor(ctx, "create_project", payload)
			require.NoError(t, err)
			require.True(t, handled)
			require.False(t, isErr, out)

			var resp createGitHubProjectRuntimeResponse
			require.NoError(t, json.Unmarshal([]byte(out), &resp))
			require.True(t, resp.OK, resp.Error)
			require.NotEmpty(t, resp.ProjectID)
			require.Equal(t, tt.name+" Created Project", resp.Name)
			require.Equal(t, normalizedURL, resp.RepoURL)
			require.True(t, resp.RepoPathPresent)
			require.True(t, resp.Switched)

			created, err := projectRepo.GetByID(ctx, resp.ProjectID)
			require.NoError(t, err)
			require.NotNil(t, created)
			require.Equal(t, "/repos/"+resp.ProjectID, created.RepoPath)
			require.Equal(t, normalizedURL, created.RepoURL)
		})
	}
}

func TestExecuteUpdateProjectSettingsRuntimeUpdatesAndClearsDefaults(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	llmConfigRepo := env.LLMConfigs

	projectLimit := 1
	project := &models.Project{Name: "Runtime Settings Project", Description: "old", MaxWorkers: &projectLimit}
	require.NoError(t, projectRepo.Create(ctx, project))
	modelA := &models.LLMConfig{Name: "Runtime Model A", Provider: models.ProviderTest, Model: "test-a"}
	require.NoError(t, llmConfigRepo.Create(ctx, modelA))
	modelB := &models.LLMConfig{Name: "Runtime Model B", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "gpt-test"}
	require.NoError(t, llmConfigRepo.Create(ctx, modelB))

	dispatchCalls := 0
	out, err := ExecuteUpdateProjectSettingsRuntime(ctx, UpdateProjectSettingsRuntimeOptions{
		WorkerSvc:          projectRuntimeWorkers(env.Organizations, 0),
		ProjectID:          project.ID,
		Input:              json.RawMessage(`{"project_id":"` + project.ID + `","project_name":"Runtime Settings Project","new_name":"Renamed Runtime Project","description":"updated","default_model":"runtime model b","max_workers":2}`),
		ProjectSvc:         projectSvc,
		ProjectRepo:        projectRepo,
		LLMConfigRepo:      llmConfigRepo,
		DispatchQueuedWork: func() { dispatchCalls++ },
	})
	require.NoError(t, err)
	var resp updateProjectSettingsRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK, resp.Error)
	require.Equal(t, project.ID, resp.ProjectID)
	require.Equal(t, "Renamed Runtime Project", resp.Name)
	require.True(t, resp.DefaultModel.Set)
	require.Equal(t, modelB.ID, resp.DefaultModel.ModelID)
	require.True(t, resp.WorkerLimit.Set)
	require.Equal(t, 2, resp.WorkerLimit.MaxWorkers)
	require.Equal(t, 1, dispatchCalls, "increasing finite max_workers should dispatch queued work")

	updated, err := projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.DefaultAgentConfigID)
	require.Equal(t, modelB.ID, *updated.DefaultAgentConfigID)
	require.NotNil(t, updated.MaxWorkers)
	require.Equal(t, 2, *updated.MaxWorkers)
	require.Equal(t, "Renamed Runtime Project", updated.Name)
	require.Equal(t, "updated", updated.Description)

	out, err = ExecuteUpdateProjectSettingsRuntime(ctx, UpdateProjectSettingsRuntimeOptions{
		WorkerSvc:          projectRuntimeWorkers(env.Organizations, 0),
		ProjectID:          project.ID,
		Input:              json.RawMessage(`{"clear_default_model":true,"max_workers":0}`),
		ProjectSvc:         projectSvc,
		ProjectRepo:        projectRepo,
		LLMConfigRepo:      llmConfigRepo,
		DispatchQueuedWork: func() { dispatchCalls++ },
	})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK, resp.Error)
	require.False(t, resp.DefaultModel.Set)
	require.False(t, resp.WorkerLimit.Set)
	require.Equal(t, 2, dispatchCalls, "clearing finite max_workers should dispatch queued work")

	updated, err = projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Nil(t, updated.DefaultAgentConfigID)
	require.Nil(t, updated.MaxWorkers)
}

func TestExecuteUpdateProjectSettingsRuntimeTreatsZeroProjectLimitAsInherited(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	zero := 0
	project := &models.Project{Name: "Legacy Zero Project", MaxWorkers: &zero}
	require.NoError(t, projectRepo.Create(ctx, project))

	out, err := ExecuteUpdateProjectSettingsRuntime(ctx, UpdateProjectSettingsRuntimeOptions{
		ProjectID:   project.ID,
		Input:       json.RawMessage(`{}`),
		ProjectSvc:  projectSvc,
		ProjectRepo: projectRepo,
	})
	require.NoError(t, err)
	var resp updateProjectSettingsRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK, resp.Error)
	require.False(t, resp.WorkerLimit.Set)
}

func TestApplyProjectWorkerLimitUpdateClassifiesDispatchFromEffectiveLimits(t *testing.T) {
	ptr := func(v int) *int { return &v }

	for _, tt := range []struct {
		name            string
		oldLimit        *int
		inputLimit      *int
		clearMaxWorkers bool
		wantChanged     bool
		wantDispatch    bool
		wantLimit       *int
	}{
		{name: "lower finite cap", oldLimit: ptr(4), inputLimit: ptr(2), wantChanged: true, wantDispatch: false, wantLimit: ptr(2)},
		{name: "raise finite cap", oldLimit: ptr(2), inputLimit: ptr(4), wantChanged: true, wantDispatch: true, wantLimit: ptr(4)},
		{name: "clear finite cap", oldLimit: ptr(2), inputLimit: ptr(0), wantChanged: true, wantDispatch: true},
		{name: "clear legacy zero cap", oldLimit: ptr(0), clearMaxWorkers: true, wantChanged: false, wantDispatch: false},
		{name: "unchanged finite cap", oldLimit: ptr(2), inputLimit: ptr(2), wantChanged: false, wantDispatch: false, wantLimit: ptr(2)},
		{name: "unchanged inherited nil to zero", oldLimit: nil, inputLimit: ptr(0), wantChanged: false, wantDispatch: false},
		{name: "initially unlimited to finite", oldLimit: nil, inputLimit: ptr(3), wantChanged: true, wantDispatch: false, wantLimit: ptr(3)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			project := &models.Project{Name: "Runtime Dispatch Project", MaxWorkers: tt.oldLimit}
			changed, shouldDispatch, errMsg := applyProjectWorkerLimitUpdate(project, UpdateProjectSettingsRuntimeInput{MaxWorkers: tt.inputLimit, ClearMaxWorkers: tt.clearMaxWorkers}, 0)
			require.Empty(t, errMsg)
			require.Equal(t, tt.wantChanged, changed)
			require.Equal(t, tt.wantDispatch, shouldDispatch)
			if tt.wantLimit == nil {
				require.Nil(t, project.MaxWorkers)
			} else {
				require.NotNil(t, project.MaxWorkers)
				require.Equal(t, *tt.wantLimit, *project.MaxWorkers)
			}
		})
	}
}

func TestExecuteUpdateProjectSettingsRuntimeRejectsInvalidInputsWithoutPartialUpdate(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	llmConfigRepo := env.LLMConfigs

	limit := 2
	project := &models.Project{Name: "No Partial Project", Description: "keep", MaxWorkers: &limit, RepoPath: t.TempDir()}
	require.NoError(t, projectRepo.Create(ctx, project))
	model := &models.LLMConfig{Name: "Safe Model", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, llmConfigRepo.Create(ctx, model))
	project.DefaultAgentConfigID = &model.ID
	require.NoError(t, projectSvc.Update(ctx, project))

	run := func(input string) updateProjectSettingsRuntimeResponse {
		out, err := ExecuteUpdateProjectSettingsRuntime(ctx, UpdateProjectSettingsRuntimeOptions{
			WorkerSvc:     projectRuntimeWorkers(env.Organizations, 0),
			ProjectID:     project.ID,
			Input:         json.RawMessage(input),
			ProjectSvc:    projectSvc,
			ProjectRepo:   projectRepo,
			LLMConfigRepo: llmConfigRepo,
		})
		require.NoError(t, err)
		var resp updateProjectSettingsRuntimeResponse
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		return resp
	}

	for _, input := range []string{
		`{"default_model":"missing","max_workers":3}`,
		`{"project_id":"different-project","max_workers":3}`,
		`{"max_workers":-1}`,
		`{"repo_path":"/tmp/other","max_workers":3}`,
		`{"clear_default_model":true,"default_model":"Safe Model"}`,
	} {
		resp := run(input)
		require.False(t, resp.OK, input)
		updated, err := projectRepo.GetByID(ctx, project.ID)
		require.NoError(t, err)
		require.Equal(t, "No Partial Project", updated.Name)
		require.Equal(t, "keep", updated.Description)
		require.NotNil(t, updated.DefaultAgentConfigID)
		require.Equal(t, model.ID, *updated.DefaultAgentConfigID)
		require.NotNil(t, updated.MaxWorkers)
		require.Equal(t, 2, *updated.MaxWorkers)
		require.Equal(t, project.RepoPath, updated.RepoPath)
	}
}

func TestChannelProjectWorkerLimitDeniedBeforeValidation(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, IsServerAdmin: true})
	project := &models.Project{Name: "Original"}
	require.NoError(t, env.Projects.Create(ctx, project))
	update := buildChannelProjectActionHandlers(channelProjectActionHandlerOptions{
		ProjectID: project.ID, ProjectRepo: env.Projects, ProjectSvc: NewProjectService(env.Projects), WorkerSvc: projectRuntimeWorkers(env.Organizations, 5),
	})["update_project_settings"]
	for _, input := range []string{`{"max_workers":100,"new_name":"Rejected"}`, `{"max_workers":2}`, `{"max_workers":0}`, `{"clear_max_workers":true}`} {
		out, err := update(ctx, json.RawMessage(input))
		require.NoError(t, err)
		var resp updateProjectSettingsRuntimeResponse
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		require.False(t, resp.OK)
		require.Equal(t, "Server admin access is required to set max_workers", resp.Error)
	}
	out, err := update(ctx, json.RawMessage(`{"description":"Allowed"}`))
	require.NoError(t, err)
	require.Contains(t, out, `"ok":true`)
	saved, err := env.Projects.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", saved.Name)
	require.Equal(t, "Allowed", saved.Description)
	require.Nil(t, saved.MaxWorkers)
}

func TestExecuteUpdateProjectSettingsRuntimeRejectsWorkerLimitAboveFiniteGlobal(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	workerSvc := projectRuntimeWorkers(env.Organizations, 10)
	currentLimit := 5
	project := &models.Project{Name: "Finite Update Project", MaxWorkers: &currentLimit}
	require.NoError(t, projectRepo.Create(ctx, project))

	out, err := ExecuteUpdateProjectSettingsRuntime(ctx, UpdateProjectSettingsRuntimeOptions{
		ProjectID:   project.ID,
		Input:       json.RawMessage(`{"max_workers":11}`),
		ProjectSvc:  projectSvc,
		ProjectRepo: projectRepo,
		WorkerSvc:   workerSvc,
	})
	require.NoError(t, err)
	var resp updateProjectSettingsRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.False(t, resp.OK)
	require.Contains(t, resp.Error, "global worker limit")

	updated, err := projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.MaxWorkers)
	require.Equal(t, 5, *updated.MaxWorkers)
}

func TestExecuteUpdateProjectSettingsRuntimeRejectsAmbiguousModelName(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	llmConfigRepo := env.LLMConfigs
	project := &models.Project{Name: "Ambiguous Model Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	for _, model := range []models.LLMConfig{
		{Name: "Ambiguous Runtime Model", Provider: models.ProviderTest, Model: "test-a", AuthMethod: models.AuthMethodAPIKey},
		{Name: "Second unique runtime model", Provider: models.ProviderTest, Model: "test-b", AuthMethod: models.AuthMethodAPIKey},
	} {
		require.NoError(t, llmConfigRepo.Create(ctx, &model))
		require.NoError(t, env.Fixtures.SetLegacyModelName(ctx, model.ID, "Ambiguous Runtime Model"))
	}

	out, err := ExecuteUpdateProjectSettingsRuntime(ctx, UpdateProjectSettingsRuntimeOptions{
		ProjectID:     project.ID,
		Input:         json.RawMessage(`{"default_model":"AMBIGUOUS RUNTIME MODEL"}`),
		ProjectSvc:    projectSvc,
		ProjectRepo:   projectRepo,
		LLMConfigRepo: llmConfigRepo,
	})
	require.NoError(t, err)
	var resp updateProjectSettingsRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.False(t, resp.OK)
	require.Contains(t, resp.Error, "ambiguous")

	updated, err := projectRepo.GetByID(ctx, project.ID)
	require.NoError(t, err)
	require.Nil(t, updated.DefaultAgentConfigID)
}

func TestBuildChannelProjectActionHandlersUpdateProjectSettings(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	llmConfigRepo := env.LLMConfigs
	project := &models.Project{Name: "Channel Settings Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	model := &models.LLMConfig{Name: "Channel Settings Model", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, llmConfigRepo.Create(ctx, model))

	handlers := buildChannelProjectActionHandlers(channelProjectActionHandlerOptions{
		WorkerSvc: projectRuntimeWorkers(env.Organizations, 0),
		ProjectID: project.ID, ProjectRepo: projectRepo, ProjectSvc: projectSvc, LLMConfigRepo: llmConfigRepo,
	})
	out, err := handlers["update_project_settings"](ctx, json.RawMessage(`{"default_model_id":"`+model.ID+`","max_workers":1}`))
	require.NoError(t, err)
	var resp updateProjectSettingsRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.OK, resp.Error)
	require.Equal(t, model.ID, resp.DefaultModel.ModelID)
	require.True(t, resp.WorkerLimit.Set)
}

func TestBuildChannelProjectActionHandlersCreateProjectUsesOuterWorkerService(t *testing.T) {
	env := teststores.New(t)
	ctx := projectWorkerAdmin(t, env.Organizations)
	projectRepo := env.Projects
	projectSvc := NewProjectService(projectRepo)
	workerSvc := projectRuntimeWorkers(env.Organizations, 25)

	handlers := buildChannelProjectActionHandlers(channelProjectActionHandlerOptions{
		ProjectRepo: projectRepo,
		ProjectSvc:  projectSvc,
		WorkerSvc:   workerSvc,
		CreateProject: CreateGitHubProjectRuntimeOptions{
			ProjectSvc: projectSvc,
			GitHubSvc:  fakeProjectCloneProvider{},
		},
	})
	out, err := handlers["create_project"](ctx, json.RawMessage(`{"name":"Channel Over Global","repo_url":"https://github.com/acme/channel-over-global","max_workers":26}`))
	require.NoError(t, err)
	var resp createGitHubProjectRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.False(t, resp.OK)
	require.Contains(t, resp.Error, "global worker limit")
	projects, err := projectRepo.List(ctx)
	require.NoError(t, err)
	for _, project := range projects {
		require.NotEqual(t, "Channel Over Global", project.Name)
	}
}

func TestCreateAgentRuntimeRollsBackWhenMaterializationFails(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	agentRepo := env.Agents
	llmConfigRepo := env.LLMConfigs
	projectRepo := env.Projects
	project := &models.Project{Name: "Runtime Agent Rollback Project"}
	require.NoError(t, projectRepo.Create(ctx, project))

	input := CreateAgentRuntimeInput{
		Name:         "Retryable Agent",
		SystemPrompt: "Work safely.",
		Scope:        "project",
	}
	var failedAgentID string
	out, created, err := ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input:         input,
		Materialize: func(_ context.Context, agent *models.Agent) error {
			failedAgentID = agent.ID
			return fmt.Errorf("declaration storage is unavailable")
		},
	})
	require.Error(t, err)
	require.Nil(t, created)
	require.Contains(t, out, `"ok":false`)
	require.Contains(t, err.Error(), "declaration storage is unavailable")
	require.NotEmpty(t, failedAgentID)

	matches, err := agentRepo.ListByName(ctx, input.Name)
	require.NoError(t, err)
	require.Empty(t, matches)
	stored, err := agentRepo.GetByID(ctx, failedAgentID)
	require.NoError(t, err)
	require.Nil(t, stored)

	out, created, err = ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input:         input,
		Materialize:   func(context.Context, *models.Agent) error { return nil },
	})
	require.NoError(t, err, out)
	require.NotNil(t, created)
	matches, err = agentRepo.ListByName(ctx, input.Name)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, created.ID, matches[0].ID)
}

func TestCreateAgentRuntimeCreatesAgentAndRejectsUnsafeInputs(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	agentRepo := env.Agents
	llmConfigRepo := env.LLMConfigs
	projectRepo := env.Projects
	project := &models.Project{Name: "Runtime Agent Service Project"}
	require.NoError(t, projectRepo.Create(ctx, project))

	out, agent, err := ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input: CreateAgentRuntimeInput{
			Name:         "Docs Reviewer",
			Description:  "Reviews docs only.",
			SystemPrompt: "Review documentation changes only.",
			Model:        "inherit",
			Tools:        []string{"Read", "Grep", "read"},
			ScopedFiles:  []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read", "write", "read"}}},
			Scope:        "project",
		},
	})
	require.NoError(t, err, out)
	require.NotNil(t, agent)
	require.Contains(t, out, `"ok":true`)
	require.Equal(t, project.ID, agent.ProjectID)
	require.Equal(t, models.AgentScopeProject, agent.Scope)
	require.True(t, agent.Enabled)
	require.True(t, agent.SelectableAsPrimary)
	require.Equal(t, []string{"Read", "Grep", models.AgentToolScopedFiles}, agent.Tools)
	require.Equal(t, []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read", "write"}}}, agent.ToolConfig.ScopedFiles)

	stored, err := agentRepo.GetUniqueSelectableByName(ctx, "Docs Reviewer")
	require.NoError(t, err)
	require.NotNil(t, stored)

	for _, tc := range []struct {
		name      string
		input     CreateAgentRuntimeInput
		wantError string
	}{
		{name: "duplicate selectable name", input: CreateAgentRuntimeInput{Name: " docs reviewer ", SystemPrompt: "duplicate"}, wantError: "enabled selectable primary agent name already exists"},
		{name: "unknown tool", input: CreateAgentRuntimeInput{Name: "Tool Bad", SystemPrompt: "bad", Tools: []string{"Read", "RootShell"}}, wantError: `unknown tool "RootShell"`},
		{name: "invalid scoped file directory", input: CreateAgentRuntimeInput{Name: "Scoped Bad", SystemPrompt: "bad", ScopedFiles: []models.ScopedFilesConfig{{Directory: "../secrets", Permissions: []string{"read"}}}}, wantError: "scoped file directory must stay inside the project"},
		{name: "invalid scoped file permission", input: CreateAgentRuntimeInput{Name: "Perm Bad", SystemPrompt: "bad", ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"admin"}}}}, wantError: `unknown scoped file permission "admin"`},
		{name: "foreign project id", input: CreateAgentRuntimeInput{Name: "Foreign", SystemPrompt: "bad", Scope: "project", ProjectID: "other-project"}, wantError: "project_id must match the current project context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, created, err := ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{ProjectID: project.ID, AgentRepo: agentRepo, LLMConfigRepo: llmConfigRepo, ProjectRepo: projectRepo, Input: tc.input})
			require.Error(t, err)
			require.Nil(t, created)
			require.Contains(t, err.Error(), tc.wantError)
			matches, getErr := agentRepo.ListByName(ctx, tc.input.Name)
			require.NoError(t, getErr)
			if tc.name == "duplicate selectable name" {
				require.Len(t, matches, 1)
			} else {
				require.Empty(t, matches)
			}
		})
	}

	for _, raw := range []json.RawMessage{nil, json.RawMessage(`   `)} {
		decoded, decodeErr := DecodeCreateAgentRuntimeInput(raw)
		require.NoError(t, decodeErr)
		require.Empty(t, decoded.Name)
		require.Empty(t, decoded.SystemPrompt)
	}

	_, defaulted, err := ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input: CreateAgentRuntimeInput{
			Name:         "Default Tool Agent",
			SystemPrompt: "Use default tools.",
			Scope:        "project",
		},
	})
	require.NoError(t, err)
	require.Equal(t, defaultRuntimeAgentTools(), defaulted.Tools)

	_, blankDefaulted, err := ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input: CreateAgentRuntimeInput{
			Name:         "Blank Tool Agent",
			SystemPrompt: "Use default tools after blank normalization.",
			Tools:        []string{" ", "\t"},
			Scope:        "project",
		},
	})
	require.NoError(t, err)
	require.Equal(t, defaultRuntimeAgentTools(), blankDefaulted.Tools)

	_, normalized, err := ExecuteCreateAgentRuntime(ctx, CreateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input: CreateAgentRuntimeInput{
			Name:         "Normalized Tool Agent",
			SystemPrompt: "Normalize tools.",
			Tools:        []string{"  grep ", "READ", "Grep", "read"},
			Scope:        "project",
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"Grep", "Read"}, normalized.Tools)

	_, decodeErr := DecodeCreateAgentRuntimeInput(json.RawMessage(`{"name":"Unsafe","system_prompt":"x","mcp_servers":[{"env":{"API_KEY":"secret"}}]}`))
	require.Error(t, decodeErr)
	require.Contains(t, decodeErr.Error(), `create_agent does not support "mcp_servers"`)
	_, decodeErr = DecodeCreateAgentRuntimeInput(json.RawMessage(`{"name":"Unsafe","system_prompt":"x","plugins":["github@marketplace"]}`))
	require.Error(t, decodeErr)
	require.Contains(t, decodeErr.Error(), `create_agent does not support "plugins"`)
	_, decodeErr = DecodeCreateAgentRuntimeInput(json.RawMessage(`{"id":"protected","name":"Unsafe","system_prompt":"x"}`))
	require.Error(t, decodeErr)
	require.Contains(t, decodeErr.Error(), `create_agent does not support "id"`)
}

func TestUpdateAgentRuntimePatchesSafeFieldsAndPreservesOwnership(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	agentRepo := env.Agents
	llmConfigRepo := env.LLMConfigs
	projectRepo := env.Projects
	taskRepo := env.Tasks
	project := &models.Project{Name: "Runtime Agent Update Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	model := &models.LLMConfig{Name: "Specific Runtime Model", Provider: models.ProviderTest, Model: "specific-model"}
	require.NoError(t, llmConfigRepo.Create(ctx, model))

	agent := &models.Agent{
		Name:                "Docs Reviewer",
		Description:         "Old description",
		SystemPrompt:        "Old prompt",
		Model:               "specific-model",
		Tools:               []string{"Read", "Bash", "Grep", models.AgentToolScopedFiles},
		ToolConfig:          models.AgentToolConfig{ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read", "write"}}}},
		Plugins:             []string{"github@marketplace"},
		MCPServers:          []models.MCPServerConfig{{Name: "secret-server", Env: map[string]string{"API_KEY": "secret"}, Headers: map[string]string{"Authorization": "Bearer secret"}}},
		Skills:              []models.SkillConfig{{Name: "owned", Content: "preserve"}},
		Key:                 "docs_reviewer",
		Scope:               models.AgentScopeProject,
		ProjectID:           project.ID,
		SelectableAsPrimary: true,
		Enabled:             true,
		CreatedBy:           models.AgentCreatedByUser,
		GeneratedStatus:     models.AgentStatusUserEdited,
	}
	require.NoError(t, agentRepo.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "Historical Task", Prompt: "Use existing agent", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, AgentDefinitionID: &agent.ID}
	require.NoError(t, taskRepo.Create(ctx, task))

	out, updated, err := ExecuteUpdateAgentRuntime(ctx, UpdateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input: UpdateAgentRuntimeInput{
			AgentName:           "Docs Reviewer",
			Description:         ptrString("New description"),
			SystemPrompt:        ptrString("New prompt"),
			Model:               ptrString("inherit"),
			Tools:               &[]string{"Read", "Grep"},
			ScopedFiles:         &[]models.ScopedFilesConfig{{Directory: "src/docs", Permissions: []string{"read"}}},
			Enabled:             ptrBool(false),
			SelectableAsPrimary: ptrBool(false),
		},
	})
	require.NoError(t, err, out)
	require.NotNil(t, updated)
	require.Contains(t, out, `"ok":true`)
	require.ElementsMatch(t, []string{"description", "system_prompt", "model", "tools", "scoped_files", "enabled", "selectable_as_primary"}, decodeUpdateAgentChangedFields(t, out))

	stored, err := agentRepo.GetByID(ctx, agent.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, "Docs Reviewer", stored.Name)
	require.Equal(t, "New description", stored.Description)
	require.Equal(t, "New prompt", stored.SystemPrompt)
	require.Equal(t, "inherit", stored.Model)
	require.Equal(t, []string{"Read", "Grep", models.AgentToolScopedFiles}, stored.Tools)
	require.Equal(t, []models.ScopedFilesConfig{{Directory: "src/docs", Permissions: []string{"read"}}}, stored.ToolConfig.ScopedFiles)
	require.False(t, stored.Enabled)
	require.False(t, stored.SelectableAsPrimary)
	require.Equal(t, models.AgentScopeProject, stored.Scope)
	require.Equal(t, project.ID, stored.ProjectID)
	require.Equal(t, []string{"github@marketplace"}, stored.Plugins)
	require.Equal(t, "secret", stored.MCPServers[0].Env["API_KEY"])
	require.Equal(t, []models.SkillConfig{{Name: "owned", Content: "preserve"}}, stored.Skills)

	out, updated, err = ExecuteUpdateAgentRuntime(ctx, UpdateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input:         UpdateAgentRuntimeInput{Key: "docs_reviewer", Description: ptrString("Updated by key")},
	})
	require.NoError(t, err, out)
	require.NotNil(t, updated)
	require.Equal(t, "Updated by key", updated.Description)

	out, updated, err = ExecuteUpdateAgentRuntime(ctx, UpdateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input:         UpdateAgentRuntimeInput{AgentID: agent.ID, Tools: &[]string{"  grep ", "READ", "Grep", "read"}},
	})
	require.NoError(t, err, out)
	require.Equal(t, []string{"Grep", "Read"}, updated.Tools)

	explicitEmptyTools := []string{}
	out, updated, err = ExecuteUpdateAgentRuntime(ctx, UpdateAgentRuntimeOptions{
		ProjectID:     project.ID,
		AgentRepo:     agentRepo,
		LLMConfigRepo: llmConfigRepo,
		ProjectRepo:   projectRepo,
		Input:         UpdateAgentRuntimeInput{AgentID: agent.ID, Tools: &explicitEmptyTools},
	})
	require.NoError(t, err, out)
	require.Empty(t, updated.Tools)

	for _, raw := range []json.RawMessage{nil, json.RawMessage(`   `)} {
		decoded, decodeErr := DecodeUpdateAgentRuntimeInput(raw)
		require.NoError(t, decodeErr)
		require.Empty(t, decoded.AgentID)
		require.Empty(t, decoded.AgentName)
		require.Empty(t, decoded.Key)
	}

	selectable, err := agentRepo.ListSelectableForProject(ctx, project.ID, 10)
	require.NoError(t, err)
	require.Empty(t, selectable)
	storedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, storedTask.AgentDefinitionID)
	require.Equal(t, agent.ID, *storedTask.AgentDefinitionID)
}

func TestUpdateAgentRuntimeRejectsUnsafeTargetsAndInputsWithoutPartialSave(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	agentRepo := env.Agents
	llmConfigRepo := env.LLMConfigs
	projectRepo := env.Projects
	project := &models.Project{Name: "Runtime Agent Reject Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	foreign := &models.Project{Name: "Foreign Runtime Agent Project"}
	require.NoError(t, projectRepo.Create(ctx, foreign))

	base := &models.Agent{Name: "Safe Agent", Description: "original", SystemPrompt: "original prompt", Model: "inherit", Tools: []string{"Read", "Bash"}, Scope: models.AgentScopeProject, ProjectID: project.ID, Enabled: true, SelectableAsPrimary: true, GeneratedStatus: models.AgentStatusUserEdited}
	require.NoError(t, agentRepo.Create(ctx, base))
	duplicate := &models.Agent{Name: "Taken Name", SystemPrompt: "duplicate", Model: "inherit", Tools: []string{"Read"}, Scope: models.AgentScopeProject, ProjectID: project.ID, Enabled: true, SelectableAsPrimary: true, GeneratedStatus: models.AgentStatusUserEdited}
	require.NoError(t, agentRepo.Create(ctx, duplicate))
	protected := &models.Agent{Name: "System: Goal Agent", Key: models.AgentSystemKindGoal, SystemKind: models.AgentSystemKindGoal, SystemPrompt: "protected", Model: "inherit", Tools: []string{"Read"}, Scope: models.AgentScopeGlobal, Enabled: true, SelectableAsPrimary: false, GeneratedStatus: models.AgentStatusProtected}
	require.NoError(t, agentRepo.Create(ctx, protected))
	archived := &models.Agent{Name: "Archived Agent", SystemPrompt: "archived", Model: "inherit", Tools: []string{"Read"}, Scope: models.AgentScopeGlobal, Enabled: false, SelectableAsPrimary: false, GeneratedStatus: models.AgentStatusArchived}
	require.NoError(t, agentRepo.Create(ctx, archived))
	foreignAgent := &models.Agent{Name: "Foreign Agent", SystemPrompt: "foreign", Model: "inherit", Tools: []string{"Read"}, Scope: models.AgentScopeProject, ProjectID: foreign.ID, Enabled: true, SelectableAsPrimary: true, GeneratedStatus: models.AgentStatusUserEdited}
	require.NoError(t, agentRepo.Create(ctx, foreignAgent))
	ambiguousOne := &models.Agent{Name: "Ambiguous Agent", SystemPrompt: "one", Model: "inherit", Tools: []string{"Read"}, Scope: models.AgentScopeGlobal, Enabled: false, SelectableAsPrimary: false, GeneratedStatus: models.AgentStatusUserEdited}
	require.NoError(t, agentRepo.Create(ctx, ambiguousOne))
	ambiguousTwo := &models.Agent{Name: "Ambiguous Agent", SystemPrompt: "two", Model: "inherit", Tools: []string{"Read"}, Scope: models.AgentScopeGlobal, Enabled: false, SelectableAsPrimary: false, GeneratedStatus: models.AgentStatusUserEdited}
	require.NoError(t, agentRepo.Create(ctx, ambiguousTwo))

	for _, tc := range []struct {
		name      string
		input     UpdateAgentRuntimeInput
		wantError string
	}{
		{name: "missing target", input: UpdateAgentRuntimeInput{Description: ptrString("bad")}, wantError: "requires agent_id, agent_name, or key"},
		{name: "ambiguous selector fields", input: UpdateAgentRuntimeInput{AgentID: base.ID, Key: "safe"}, wantError: "only one target selector"},
		{name: "ambiguous name", input: UpdateAgentRuntimeInput{AgentName: "Ambiguous Agent", Description: ptrString("bad")}, wantError: `agent name "Ambiguous Agent" is ambiguous`},
		{name: "unknown tool", input: UpdateAgentRuntimeInput{AgentID: base.ID, Tools: &[]string{"Read", "RootShell"}}, wantError: `unknown tool "RootShell"`},
		{name: "invalid scoped directory", input: UpdateAgentRuntimeInput{AgentID: base.ID, ScopedFiles: &[]models.ScopedFilesConfig{{Directory: "../secrets", Permissions: []string{"read"}}}}, wantError: "scoped file directory must stay inside the project"},
		{name: "duplicate selectable name", input: UpdateAgentRuntimeInput{AgentID: base.ID, Name: ptrString("Taken Name")}, wantError: "enabled selectable primary agent name already exists"},
		{name: "protected", input: UpdateAgentRuntimeInput{AgentID: protected.ID, Description: ptrString("bad")}, wantError: "protected system agents cannot be updated"},
		{name: "archived", input: UpdateAgentRuntimeInput{AgentID: archived.ID, Description: ptrString("bad")}, wantError: "archived agents cannot be updated"},
		{name: "cross project", input: UpdateAgentRuntimeInput{AgentID: foreignAgent.ID, Description: ptrString("bad")}, wantError: "belongs to a different project"},
		{name: "foreign project assertion", input: UpdateAgentRuntimeInput{AgentID: base.ID, ProjectID: foreign.ID, Description: ptrString("bad")}, wantError: "project_id must match"},
		{name: "blank system prompt", input: UpdateAgentRuntimeInput{AgentID: base.ID, SystemPrompt: ptrString("  ")}, wantError: "system_prompt cannot be blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, updated, err := ExecuteUpdateAgentRuntime(ctx, UpdateAgentRuntimeOptions{ProjectID: project.ID, AgentRepo: agentRepo, LLMConfigRepo: llmConfigRepo, ProjectRepo: projectRepo, Input: tc.input})
			require.Error(t, err)
			require.Nil(t, updated)
			require.Contains(t, err.Error(), tc.wantError)
			stored, getErr := agentRepo.GetByID(ctx, base.ID)
			require.NoError(t, getErr)
			require.Equal(t, "Safe Agent", stored.Name)
			require.Equal(t, "original", stored.Description)
			require.Equal(t, "original prompt", stored.SystemPrompt)
			require.Equal(t, []string{"Read", "Bash"}, stored.Tools)
		})
	}

	for _, raw := range []string{
		`{"agent_id":"` + base.ID + `","mcp_servers":[{"env":{"API_KEY":"secret"}}]}`,
		`{"agent_id":"` + base.ID + `","plugins":["github@marketplace"]}`,
		`{"agent_id":"` + base.ID + `","skills":[{"content":"mutate"}]}`,
		`{"agent_id":"` + base.ID + `","lifecycle_hooks":[{"slot":"after_complete"}]}`,
		`{"agent_id":"` + base.ID + `","delete":true}`,
		`{"agent_id":"` + base.ID + `","api_key":"secret"}`,
		`{"agent_id":"` + base.ID + `","oauth_token":"secret"}`,
	} {
		_, err := DecodeUpdateAgentRuntimeInput(json.RawMessage(raw))
		require.Error(t, err)
		require.Contains(t, err.Error(), "update_agent does not support")
	}

	updateHandler := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: project.ID, AgentRepo: agentRepo, LLMConfigRepo: llmConfigRepo, ProjectRepo: projectRepo})["update_agent"]
	require.NotNil(t, updateHandler)
	for _, raw := range []string{
		`{"agent_id":"` + base.ID + `","scoped_files":[{"directory":"docs","permissions":["read"],"api_key":"secret"}]}`,
		`{"agent_id":"` + base.ID + `","scoped_files":[{"directory":"docs","permissions":["read"],"plugins":["github@marketplace"]}]}`,
		`{"agent_id":"` + base.ID + `","scoped_files":[{"directory":"docs","permissions":["read"],"skills":[{"content":"mutate"}]}]}`,
		`{"agent_id":"` + base.ID + `","scoped_files":[{"directory":"docs","permissions":["read"],"lifecycle_hooks":[{"slot":"after_complete"}]}]}`,
		`{"agent_id":"` + base.ID + `","scoped_files":[{"directory":"docs","permissions":["read"],"delete":true}]}`,
	} {
		_, err := updateHandler(ctx, json.RawMessage(raw))
		require.Error(t, err)
		require.Contains(t, err.Error(), "update_agent scoped_files[0] does not support")
		stored, getErr := agentRepo.GetByID(ctx, base.ID)
		require.NoError(t, getErr)
		require.Equal(t, []string{"Read", "Bash"}, stored.Tools)
		require.Empty(t, stored.ToolConfig.ScopedFiles)
	}
}

func ptrString(v string) *string { return &v }

func ptrBool(v bool) *bool { return &v }

func decodeUpdateAgentChangedFields(t *testing.T, out string) []string {
	t.Helper()
	var resp updateAgentRuntimeResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	return resp.ChangedFields
}

func TestChannelUtilityCreateAgentRuntimeAndCompactListAgents(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	agentRepo := env.Agents
	llmConfigRepo := env.LLMConfigs
	projectRepo := env.Projects
	project := &models.Project{Name: "Channel Runtime Agent Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	var saved []string
	tasks := &TaskService{}
	tasks.SetAgentSavedHook(func(agent *models.Agent) { saved = append(saved, agent.ID) })
	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{OnAgentSaved: tasks.notifyAgentSaved, ProjectID: project.ID, AgentRepo: agentRepo, LLMConfigRepo: llmConfigRepo, ProjectRepo: projectRepo})

	createHandler := handlers["create_agent"]
	require.NotNil(t, createHandler)
	out, err := createHandler(ctx, json.RawMessage(`{"name":"Channel Reuser","description":"Reusable from channel.","system_prompt":"Act as a reusable channel-created Agent.","model":"inherit","tools":["Read"]}`))
	require.NoError(t, err, out)
	require.Contains(t, out, `"ok":true`)

	stored, err := agentRepo.GetUniqueSelectableByName(ctx, "Channel Reuser")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, []string{stored.ID}, saved)
	require.Equal(t, project.ID, stored.ProjectID)
	require.Equal(t, []string{"Read"}, stored.Tools)

	updateHandler := handlers["update_agent"]
	require.NotNil(t, updateHandler)
	out, err = updateHandler(ctx, json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"description":"Updated from channel.","tools":["Read","Grep"],"enabled":false}`, stored.ID)))
	require.NoError(t, err, out)
	require.Contains(t, out, `"ok":true`)
	stored, err = agentRepo.GetByID(ctx, stored.ID)
	require.NoError(t, err)
	require.Equal(t, "Updated from channel.", stored.Description)
	require.Equal(t, []string{"Read", "Grep"}, stored.Tools)
	require.False(t, stored.Enabled)
	require.Equal(t, []string{stored.ID, stored.ID}, saved)

	listOut, err := handlers["list_agents"](ctx, nil)
	require.NoError(t, err)
	require.Contains(t, listOut, "Channel Reuser")
	require.Contains(t, listOut, "Updated from channel.")
	require.NotContains(t, listOut, "Act as a reusable channel-created Agent")
}

func TestChannelAlertResultHelpersPersistAndFormatAlerts(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := env.Projects
	alertSvc := NewAlertService(env.Alerts, nil)
	project := &models.Project{Name: "Channel Alert Helpers"}
	require.NoError(t, projectRepo.Create(ctx, project))

	require.Equal(t, "Alert service not available.", channelListAlertsResult(ctx, nil, project.ID))
	require.Equal(t, "No alerts found. You're all clear!", channelListAlertsResult(ctx, alertSvc, project.ID))
	require.Equal(t, "Invalid input for get_alert.", channelGetAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{`)))
	require.Equal(t, "get_alert requires alert_id.", channelGetAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{}`)))
	require.Equal(t, "create_alert requires title.", channelCreateAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{"message":"missing"}`)))
	require.Equal(t, "Invalid severity \"critical\".", channelCreateAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{"title":"Bad severity","severity":"critical"}`)))
	require.Equal(t, "Invalid alert type \"unknown\".", channelCreateAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{"title":"Bad type","type":"unknown"}`)))

	created := channelCreateAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{"title":"Investigate channel","message":"Channel worker stalled","severity":"warning","type":"task_needs_followup"}`))
	require.Contains(t, created, `Created alert "Investigate channel"`)
	require.Contains(t, created, "severity: warning")

	alerts, err := alertSvc.ListSummariesByProject(ctx, project.ID, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	alertID := alerts[0].ID

	listed := channelListAlertsResult(ctx, alertSvc, project.ID)
	require.Contains(t, listed, "Found 1 alerts (1 unread):")
	require.Contains(t, listed, "Investigate channel")
	require.Contains(t, listed, alertID)
	require.Contains(t, listed, "severity: warning")
	require.Contains(t, listed, "unread")

	got := channelGetAlertResult(ctx, alertSvc, project.ID, json.RawMessage(fmt.Sprintf(`{"alert_id":%q}`, alertID)))
	require.Contains(t, got, "Alert: Investigate channel")
	require.Contains(t, got, "Type: task_needs_followup")
	require.Contains(t, got, "Severity: warning")
	require.Contains(t, got, "Status: unread")
	require.Contains(t, got, "Message: Channel worker stalled")

	require.Equal(t, "toggle_alert requires alert_id.", channelToggleAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{}`)))
	toggled := channelToggleAlertResult(ctx, alertSvc, project.ID, json.RawMessage(fmt.Sprintf(`{"alert_id":%q}`, alertID)))
	require.Equal(t, "Marked alert "+alertID+" as read.", toggled)
	got = channelGetAlertResult(ctx, alertSvc, project.ID, json.RawMessage(fmt.Sprintf(`{"alert_id":%q}`, alertID)))
	require.Contains(t, got, "Status: read")

	require.Equal(t, "delete_alert requires alert_id.", channelDeleteAlertResult(ctx, alertSvc, project.ID, json.RawMessage(`{}`)))
	deleted := channelDeleteAlertResult(ctx, alertSvc, project.ID, json.RawMessage(fmt.Sprintf(`{"alert_id":%q}`, alertID)))
	require.Equal(t, "Deleted alert "+alertID+".", deleted)
	require.Equal(t, "No alerts found. You're all clear!", channelListAlertsResult(ctx, alertSvc, project.ID))
	require.Contains(t, channelGetAlertResult(ctx, alertSvc, project.ID, json.RawMessage(fmt.Sprintf(`{"alert_id":%q}`, alertID))), "not found")

	severity, errText := channelAlertSeverity("")
	require.Empty(t, errText)
	require.Equal(t, models.SeverityInfo, severity)
	severity, errText = channelAlertSeverity(" error ")
	require.Empty(t, errText)
	require.Equal(t, models.SeverityError, severity)
	alertType, errText := channelAlertType("")
	require.Empty(t, errText)
	require.Equal(t, models.AlertCustom, alertType)
	alertType, errText = channelAlertType("task_failed")
	require.Empty(t, errText)
	require.Equal(t, models.AlertTaskFailed, alertType)
}

func TestAutomationCardSummaryPreservesPromptSafeContract(t *testing.T) {
	templateRevision := 10
	nextRun := time.Date(2026, 8, 22, 12, 30, 0, 0, time.FixedZone("offset", -5*3600))
	lastRun := nextRun.Add(-time.Hour)
	card := models.AutomationCard{
		Automation:              models.Automation{ID: "auto-1", Name: "Nightly", LifecycleState: models.AutomationActive, TemplateRevision: &templateRevision},
		Version:                 models.AutomationVersion{AdapterKey: AutomationAdapterNativeSDLC},
		GraphNodeCount:          6,
		Counts:                  models.AutomationNodeCounts{Running: 2, Waiting: 3, Blocked: 1, Failed: 4, CompletedRecently: 5},
		TemplateUpdateAvailable: true,
		NextRun:                 &nextRun,
		LastRun:                 &lastRun,
	}

	summary := AutomationCardSummary(card)
	require.Equal(t, "auto-1", summary["id"])
	require.Equal(t, "Nightly", summary["name"])
	require.Equal(t, string(models.AutomationActive), summary["status"])
	require.False(t, summary["paused"].(bool))
	require.Equal(t, AutomationAdapterNativeSDLC, summary["adapter_key"])
	require.True(t, summary["template_update_available"].(bool))
	require.Equal(t, 6, summary["graph_node_count"])
	require.NotContains(t, summary, "node_count")
	require.NotContains(t, summary, "nodes")
	require.NotContains(t, summary, "automation_yaml")
	require.NotContains(t, summary, "config")
	require.Equal(t, map[string]int{
		"running":            2,
		"waiting":            3,
		"blocked":            1,
		"failed":             4,
		"completed_recently": 5,
	}, summary["counts"])
	require.Equal(t, templateRevision, summary["template_revision"])
	require.Equal(t, CurrentAutomationTemplateRevision(AutomationAdapterNativeSDLC), summary["current_template_revision"])
	require.Equal(t, "2026-08-22T17:30:00Z", summary["next_run"])
	require.Equal(t, "2026-08-22T16:30:00Z", summary["last_run"])

	paused := models.AutomationCard{
		Automation: models.Automation{ID: "auto-2", LifecycleState: models.AutomationPaused},
		Version:    models.AutomationVersion{AdapterKey: AutomationAdapterCustom},
	}
	pausedSummary := AutomationCardSummary(paused)
	require.Equal(t, string(models.AutomationPaused), pausedSummary["status"])
	require.True(t, pausedSummary["paused"].(bool))
	require.False(t, pausedSummary["template_update_available"].(bool))
	require.NotContains(t, pausedSummary, "template_revision")
	require.NotContains(t, pausedSummary, "current_template_revision")
	require.NotContains(t, pausedSummary, "next_run")
	require.NotContains(t, pausedSummary, "last_run")
}

func TestChannelStatusAndAutomationSummaryHelpers(t *testing.T) {
	targets := []models.ChannelTarget{
		{Platform: " Slack ", TargetKind: "channel", Name: "alerts", Home: true},
		{Platform: "slack", TargetKind: "", Name: "", Home: false},
		{Platform: "", TargetKind: "custom", Name: "mystery", Home: false},
	}
	summary := OutboundTargetStatusSummaryFromTargets(targets)
	require.Equal(t, 3, summary.Total)
	require.True(t, summary.Configured)
	require.Equal(t, 2, summary.ByPlatform["slack"].Total)
	require.Equal(t, 2, summary.ByPlatform["slack"].ByKind["channel"])
	require.Equal(t, 1, summary.ByPlatform["unknown"].ByKind["custom"])

	repoSummary := OutboundTargetStatusSummaryFromRepoSummary(persistence.ChannelTargetProjectSummary{Total: 2, Configured: true, ByPlatform: map[string]persistence.ChannelTargetPlatformSummary{"email": {Total: 2, Home: 1, Named: 1, ByKind: map[string]int{"address": 2}}}})
	require.Equal(t, 2, repoSummary.Total)
	require.Equal(t, 2, repoSummary.ByPlatform["email"].ByKind["address"])
	webhookSummary := summarizeChannelStatusWebhooks([]models.WebhookEndpoint{{Enabled: true}, {Enabled: false}, {Enabled: true}})
	require.Equal(t, 3, webhookSummary.Total)
	require.Equal(t, 2, webhookSummary.Active)
	require.Equal(t, 1, webhookSummary.Disabled)

	require.Equal(t, "connected", channelStatusConnected(true, true))
	require.Equal(t, "configured_not_connected", channelStatusConnected(true, false))
	require.Equal(t, "not_configured", channelStatusConnected(false, false))
	require.Equal(t, "running", channelStatusRunning(true, true))
	require.Equal(t, "configured_not_running", channelStatusRunning(true, false))
	require.Equal(t, "not_configured", channelStatusRunning(false, false))
	require.Equal(t, "connected", channelStatusDiscord(true, true, true))
	require.Equal(t, "gateway_offline", channelStatusDiscord(true, false, false))
	require.Equal(t, "configured_not_connected", channelStatusDiscord(true, false, true))
	require.Equal(t, "not_configured", channelStatusDiscord(false, false, false))
	longLine := strings.Repeat("word ", 80)
	require.LessOrEqual(t, len(channelStatusSafeSingleLine(longLine)), 240)
	require.Equal(t, "spaced value", channelStatusSafeSingleLine("  spaced\n\tvalue  "))

	nextRun := time.Date(2026, 8, 22, 12, 30, 0, 0, time.FixedZone("offset", -5*3600))
	lastRun := nextRun.Add(-time.Hour)
	card := models.AutomationCard{
		Automation:     models.Automation{ID: "auto-1", Name: "Nightly", LifecycleState: models.AutomationPaused},
		Version:        models.AutomationVersion{AdapterKey: "native"},
		GraphNodeCount: 6,
		Counts:         models.AutomationNodeCounts{Running: 2, Waiting: 3, Blocked: 1, Failed: 4, CompletedRecently: 5},
		NextRun:        &nextRun,
		LastRun:        &lastRun,
	}
	cardSummary := AutomationCardSummary(card)
	require.Equal(t, "auto-1", cardSummary["id"])
	require.Equal(t, true, cardSummary["paused"])
	require.Equal(t, "native", cardSummary["adapter_key"])
	require.Equal(t, 6, cardSummary["graph_node_count"])
	require.NotContains(t, cardSummary, "node_count")
	require.Equal(t, "2026-08-22T17:30:00Z", cardSummary["next_run"])
	require.Equal(t, "2026-08-22T16:30:00Z", cardSummary["last_run"])

	jsonResult, err := marshalChannelAutomationResult(map[string]any{"automation": cardSummary})
	require.NoError(t, err)
	require.Contains(t, jsonResult, "auto-1")

	listResult, err := channelListAutomationsResult(context.Background(), nil, "project-1", json.RawMessage(`{}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"automations":[],"pagination":{"limit":20,"offset":0,"returned":0,"has_more":false}}`, listResult)
	_, err = channelListAutomationsResult(context.Background(), nil, "project-1", json.RawMessage(`{"project_id":"other"}`))
	require.ErrorContains(t, err, "outside the caller's authorized project context")
	_, err = channelGetAutomationResult(context.Background(), nil, "project-1", json.RawMessage(`{"automation_id":"auto-1"}`))
	require.ErrorContains(t, err, "automations unavailable")
	_, err = channelGetAutomationResult(context.Background(), nil, "project-1", json.RawMessage(`{}`))
	require.ErrorContains(t, err, "automation_id is required")
}

func TestChannelScheduleToolsMakeConversationTasksRunnable(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	tasks := env.Tasks
	schedules := env.Schedules
	task := &models.Task{ProjectID: "default", Title: "Conversation", Prompt: "test", Category: models.CategoryScheduled, Status: models.StatusPending}
	require.NoError(t, tasks.Create(ctx, task))
	legacy := &models.Schedule{TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	require.NoError(t, schedules.Create(ctx, legacy))
	require.NoError(t, tasks.UpdateCategory(ctx, task.ID, models.CategoryChat))
	handlers := buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{ProjectID: "default", TaskRepo: tasks, ScheduleRepo: schedules})
	for _, payload := range []string{
		`{"task_id":"` + task.ID + `","time":"09:30","repeat":"once"}`,
		`{"task_id":"` + task.ID + `","time":"09:30","repeat":"daily"}`,
	} {
		require.NoError(t, tasks.UpdateCategory(ctx, task.ID, models.CategoryChat))
		out, err := handlers["schedule_task"](ctx, json.RawMessage(payload))
		require.NoError(t, err)
		require.NotContains(t, out, "Error")
	}
	require.NoError(t, tasks.UpdateCategory(ctx, task.ID, models.CategoryChat))
	out, err := handlers["modify_schedule"](ctx, json.RawMessage(`{"schedule_id":"`+legacy.ID+`","enabled":true}`))
	require.NoError(t, err)
	require.NotContains(t, out, "Error")
	stored, err := tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, stored.Category)
	all, err := schedules.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, all, 3)
}

func TestBackgroundGoalToolsResolveCallerTask(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	projects := env.Projects
	tasks := env.Tasks
	project := &models.Project{Name: "Goal runtime"}
	require.NoError(t, projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Caller", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, tasks.Create(ctx, task))
	goals := NewTaskGoalService(env.TaskGoals, tasks, nil)
	svc := &LLMService{taskRepo: tasks, taskGoalSvc: goals}
	runtime := svc.taskControlRuntimeTools(*task)
	for _, reference := range []string{`{}`, `{"task_id":null,"title":null}`, `{"task_id":"current"}`, `{"title":"Caller"}`} {
		for _, name := range []string{"set_task_goal", "get_task_goal", "pause_task_goal", "resume_task_goal", "clear_task_goal"} {
			t.Run(name+reference, func(t *testing.T) {
				_, err := goals.SetGoal(ctx, task.ID, "original", GoalOptions{})
				require.NoError(t, err)
				if name == "resume_task_goal" {
					require.NoError(t, goals.PauseGoal(ctx, task.ID, "test"))
				}
				var args map[string]any
				require.NoError(t, json.Unmarshal([]byte(reference), &args))
				if name == "set_task_goal" {
					args["goal"] = "replacement"
				}
				raw, err := json.Marshal(args)
				require.NoError(t, err)
				raw, err = toolschema.ValidateArguments(chatcontrol.Get(name).Schema, nil, raw)
				require.NoError(t, err)
				out, handled, bad, err := runtime.Executor(ctx, name, raw)
				require.NoError(t, err)
				require.True(t, handled)
				require.False(t, bad)
				require.Contains(t, out, task.ID)
			})
		}
	}
	plain := buildChannelGoalActionHandlers(channelGoalActionHandlerOptions{ProjectID: project.ID, TaskRepo: tasks, TaskGoalSvc: goals})
	for _, raw := range []string{`{}`, `{"task_id":"current"}`} {
		_, err := plain["get_task_goal"](ctx, json.RawMessage(raw))
		require.Error(t, err)
	}
	foreignProject := &models.Project{Name: "Foreign"}
	require.NoError(t, projects.Create(ctx, foreignProject))
	foreign := &models.Task{ProjectID: foreignProject.ID, Title: "Foreign", Prompt: "prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, tasks.Create(ctx, foreign))
	raw, _ := json.Marshal(map[string]string{"task_id": foreign.ID})
	_, _, bad, err := runtime.Executor(ctx, "get_task_goal", raw)
	require.True(t, bad || err != nil)
}

func TestChannelQueuedTurnFinishesBeforeInsert(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	project := &models.Project{Name: "Channel queue"}
	require.NoError(t, env.Projects.Create(ctx, project))
	agent, err := env.LLMConfigs.GetDefault(ctx)
	require.NoError(t, err)
	for _, chat := range []bool{false, true} {
		t.Run(fmt.Sprintf("chat=%t", chat), func(t *testing.T) {
			task := &models.Task{ProjectID: project.ID, Title: t.Name(), Prompt: "first", Category: models.CategoryActive, Status: models.StatusRunning, AgentID: &agent.ID}
			if chat {
				task.Category = models.CategoryChat
			}
			require.NoError(t, env.Tasks.Create(ctx, task))
			exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "first"}
			require.NoError(t, env.Executions.Create(ctx, exec))
			finish := func() *models.ThreadInput {
				require.NoError(t, env.Executions.Complete(ctx, exec.ID, models.ExecCompleted, "done", "", 0, 0))
				require.NoError(t, env.Tasks.UpdateStatus(ctx, task.ID, models.StatusCompleted))
				return nil
			}
			promoted := make(chan string, 1)
			promote := func(id string) { promoted <- id }
			want := task.ID
			if chat {
				want = project.ID
				require.True(t, runChannelChatIngress(ctx, channelChatIngressOptions{
					ProjectID: project.ID, Message: "next", LLMConfigRepo: env.LLMConfigs, ThreadInputRepo: env.ThreadInputs,
					FindActiveExecution: env.Executions.FindLatestActiveChatExecution, NewQueuedInput: finish, PromoteQueued: promote,
				}))
			} else {
				result := runChannelTaskThreadSend(ctx, task, channelTaskThreadSendOptions{
					ProjectID: project.ID, Message: "next", ExecRepo: env.Executions, ThreadInputRepo: env.ThreadInputs,
					NewQueuedInput: func(*models.Task, string, string) *models.ThreadInput { return finish() }, QueuedTaskThreadPromoter: promote,
				})
				require.Contains(t, result, "Queued message")
			}
			select {
			case got := <-promoted:
				require.Equal(t, want, got)
			case <-time.After(time.Second):
				t.Fatal("queue was not checked after insertion")
			}
		})
	}
}

func TestChannelQueuedTurnChangesBeforeInsert(t *testing.T) {
	for _, kind := range []string{"task", "chat", "email"} {
		t.Run(kind, func(t *testing.T) {
			env := teststores.New(t)
			ctx := testOrgContext(t)
			project := &models.Project{Name: "Channel queue"}
			require.NoError(t, env.Projects.Create(ctx, project))
			agent, err := env.LLMConfigs.GetDefault(ctx)
			require.NoError(t, err)
			newTask := func(session string) *models.Task {
				task := &models.Task{ProjectID: project.ID, Title: t.Name() + session, Prompt: "first", Category: models.CategoryChat, Status: models.StatusRunning, AgentID: &agent.ID}
				if kind == "task" {
					task.Category = models.CategoryActive
				}
				require.NoError(t, env.Tasks.Create(ctx, task))
				if session != "" {
					require.NoError(t, env.EmailTaskContexts.Upsert(ctx, &models.EmailTaskContext{TaskID: task.ID, EmailFrom: "alice@example.com", EmailSessionKey: session}))
				}
				return task
			}
			start := func(task *models.Task) string {
				exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "turn"}
				require.NoError(t, env.Executions.Create(ctx, exec))
				return exec.ID
			}
			session := ""
			if kind == "email" {
				session = "email:alice@example.com:root"
			}
			task := newTask(session)
			previous := start(task)
			var current string
			switchTurn := func() *models.ThreadInput {
				require.NoError(t, env.Executions.Complete(ctx, previous, models.ExecCompleted, "done", "", 0, 0))
				if kind == "email" {
					task = newTask("email:alice@example.com:other")
				}
				current = start(task)
				return &models.ThreadInput{EmailSessionKey: session}
			}
			var pending []models.ThreadInput
			var notified []models.ThreadInput
			if kind == "task" {
				result := runChannelTaskThreadSend(ctx, task, channelTaskThreadSendOptions{
					ProjectID: project.ID, Message: "next", ExecRepo: env.Executions, ThreadInputRepo: env.ThreadInputs,
					NewQueuedInput:    func(*models.Task, string, string) *models.ThreadInput { return switchTurn() },
					OnTaskInputQueued: func(input models.ThreadInput) { notified = append(notified, input) },
				})
				require.Contains(t, result, "Queued message")
				pending, err = env.ThreadInputs.ListPendingForTask(ctx, task.ID)
			} else {
				require.True(t, runChannelChatQueuedInput(ctx, channelChatIngressQueueOptions{
					ProjectID: project.ID, ActiveExecID: previous, AgentID: agent.ID, Message: "next",
					ThreadInputRepo: env.ThreadInputs, NewThreadInput: switchTurn,
				}))
				pending, err = env.ThreadInputs.ListPendingForChat(ctx, project.ID)
			}
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, current, pending[0].RunExecutionID)
			if kind == "task" {
				require.Len(t, notified, 1)
				require.Equal(t, pending[0].ID, notified[0].ID)
				require.Equal(t, current, notified[0].RunExecutionID)
			}
		})
	}
}

func TestConcurrentProjectChatAdmission(t *testing.T) {
	env := teststores.New(t)
	ctx, cancel := context.WithTimeout(testOrgContext(t), 10*time.Second)
	defer cancel()
	project := &models.Project{Name: "Simultaneous sends"}
	require.NoError(t, env.Projects.Create(ctx, project))
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	runs := make(chan ChannelChatRunRequest, 2)
	done := make(chan bool, 2)
	for _, source := range []string{models.TaskOriginEmail, models.TaskOriginTelegram} {
		go func() {
			done <- runChannelChatIngress(ctx, channelChatIngressOptions{
				Source: source, ProjectID: project.ID, Message: source, LLMConfigRepo: env.LLMConfigs,
				TaskRepo: env.Tasks, ExecRepo: env.Executions, ThreadInputRepo: env.ThreadInputs,
				FindActiveExecution: env.Executions.FindLatestActiveChatExecution,
				FirstTurn: channelChatIngressFirstTurnOptions{
					Task: &models.Task{Title: source},
					CreateExecution: func(ctx context.Context, e *models.Execution) (bool, error) {
						ready <- struct{}{}
						select {
						case <-start:
							return false, env.Executions.Create(ctx, e)
						case <-ctx.Done():
							return false, ctx.Err()
						}
					},
					ChannelChatRunner: func(_ context.Context, req ChannelChatRunRequest) { runs <- req },
				},
			})
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("both senders must reach execution creation")
		}
	}
	close(start)
	for range 2 {
		require.True(t, <-done)
	}
	require.Len(t, runs, 1)
	winner := <-runs
	pending, err := env.ThreadInputs.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, winner.ExecID, pending[0].RunExecutionID)
	require.NotEqual(t, winner.Message, pending[0].Content)
	tasks, err := env.Tasks.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
}

func TestChannelServiceListChannelsManagedX(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, project, other := setupXServiceTestWithStores(t, env)
	ctx, x, _, grant, _ := setupXGrant(t, env, base, project.ID, time.Hour)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project.ID, XUserID: "77", ApplicationUserID: models.BootstrapUserID}))
	require.NoError(t, x.router.ReloadConnections(ctx))
	require.Eventually(t, func() bool { return x.router.manager.Status(grant.C.ID, time.Hour).State == "ready" }, 3*time.Second, 10*time.Millisecond)
	slack := NewSlackService(env.Settings, env.Projects, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	discord := NewDiscordService(env.Settings, env.Projects, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	telegram := &TelegramService{settingsRepo: env.Settings, projectRepo: env.Projects}
	slack.SetChannelMessageRouter(x.router)
	discord.SetChannelMessageRouter(x.router)
	telegram.SetChannelMessageRouter(x.router)
	check := func(ctx context.Context, projectID string, configured, connected bool, count int) {
		t.Helper()
		for name, handlers := range map[string]map[string]chatcontrol.RuntimeActionHandler{
			"slack":    slack.slackActionHandlers(projectID, slackActionContext{}, nil),
			"discord":  discord.discordActionHandlers(projectID, discordActionContext{}, nil),
			"telegram": telegram.telegramActionHandlers(projectID, 1001, 2002, nil),
		} {
			out, err := handlers["list_channels"](ctx, json.RawMessage(`{}`))
			require.NoError(t, err, name)
			var result channelStatusActionResponse
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			require.Equal(t, configured, result.X.Configured, name)
			require.Equal(t, connected, result.X.Connected, name)
			require.Equal(t, count, result.X.AuthorizedUserCount, name)
			if configured {
				require.Len(t, result.X.Accounts, 1)
				account := result.X.Accounts[0]
				require.Equal(t, grant.C.ID, account.ConnectionID)
				require.Equal(t, connected, account.Enabled)
				require.Equal(t, new(false), account.SendResponses)
			} else {
				require.Empty(t, result.X.Accounts)
			}
			require.NotContains(t, out, "refresh-11")
		}
	}
	check(ctx, project.ID, true, true, 1)
	check(ctx, other.ID, false, false, 0)
	uid := discordTestMember(t, env, "x-reader")
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, uid, "editor"))
	reader := models.WithPrincipal(t.Context(), models.Principal{UserID: uid, OrgID: models.DefaultOrgID})
	check(reader, project.ID, true, true, 1)
	_, err := x.Manage(ctx, project.ID, XManage{Operation: "disable", Connection: grant.C.ID, Revision: grant.C.Revision})
	require.NoError(t, err)
	check(ctx, project.ID, true, false, 1)
	check(reader, project.ID, true, false, 1)
}
