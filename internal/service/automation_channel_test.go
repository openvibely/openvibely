package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/automationfixture"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestPublicationCustomYAML(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	h := newAutomationSaveStoreHarness(t, "Custom graph")
	s := h.drafts
	c := automationfixture.Publication()
	require.NotEmpty(t, s.ValidateCandidate(c))
	target := teststores.PermitOutbound(t, h.stores, h.project.ID, "slack", "channel", "C123")[0]
	s.SetPublicationTargets(h.stores.ChannelTargets)
	publicationTargetForTask(c, "draft").Config["destination"] = target.ID
	publicationTargetForTask(c, "draft").Config["thread_id"] = "https://team.slack.com/archives/C123/p1734567890123456"
	inbox, ok := findDraftNode(c, "inbox")
	require.True(t, ok)
	inbox.Config["prompt"] = nil
	delete(inbox.Config, "category")
	delete(inbox.Config, "priority")
	inbox.Config["goal"] = "Publish approved posts"
	inbox.Config["agent_ref"] = "missing-agent"
	inbox.Config["model_config_id"] = "missing-model"
	doc, err := EncodeAutomationDraftYAML(c)
	require.NoError(t, err)
	require.Contains(t, doc, "prompt: null")
	c, err = DecodeAutomationDraftYAML([]byte(strings.Replace(doc, "prompt: null", "prompt:", 1)))
	require.NoError(t, err)
	require.Empty(t, s.ValidateCandidateWithCapabilities(c, models.AutomationCapabilitySnapshot{}))
	require.False(t, automationCandidateHasAgentReferences(c))
	save := func(c models.AutomationDraftCandidate) *models.AutomationDefinition {
		saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: c})
		require.NoError(t, err)
		return saved.Definition
	}
	original := save(c)
	task, err := h.taskRepo.GetByID(ctx, automationResourceID(t, original, "inbox", "task"))
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, task.Category)
	require.Equal(t, 2, task.Priority)
	require.Nil(t, task.AgentID)
	require.Nil(t, task.AgentDefinitionID)
	goal, err := h.stores.TaskGoals.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, goal)
	reopened, err := s.LoadCurrentCandidate(ctx, h.project.ID, original.Automation.ID)
	require.NoError(t, err)
	require.Equal(t, "1734567890.123456", publicationTargetForTask(reopened.Candidate, "draft").Config["thread_id"])
	reopened.Candidate.Name = "Copy of " + c.Name
	copiedInbox, ok := findDraftNode(reopened.Candidate, "inbox")
	require.True(t, ok)
	require.NotContains(t, copiedInbox.Config, "goal")
	require.NotContains(t, copiedInbox.Config, "prompt")
	delete(copiedInbox.Config, "category")
	copiedInbox.Config["priority"] = 4
	duplicate := save(reopened.Candidate)
	require.NotEqual(t, original.Automation.ID, duplicate.Automation.ID)
	copiedTask, err := h.taskRepo.GetByID(ctx, automationResourceID(t, duplicate, "inbox", "task"))
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, copiedTask.Category)
	require.Equal(t, 4, copiedTask.Priority)
	require.NotEqual(t, automationResourceID(t, original, "schedule", "task"), automationResourceID(t, duplicate, "schedule", "task"))
}

func TestPublicationInboxScheduleValidation(t *testing.T) {
	s := NewAutomationDraftService(nil, NewAutomationAdapterRegistry())
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination_mode"] = "matching"
	inbox, _ := findDraftNode(c, "inbox")
	inbox.Config["category"] = "active"
	inbox.Config["priority"] = 0
	schedule, _ := findDraftNode(c, "schedule")
	delete(schedule.Config, "category")
	delete(schedule.Config, "priority")
	normalized, err := s.NormalizeCandidate(c)
	require.NoError(t, err)
	var issues []string
	for _, issue := range s.ValidateCandidate(normalized) {
		issues = append(issues, issue.NodeKey+"."+issue.Code)
	}
	require.ElementsMatch(t, []string{"inbox.category", "inbox.priority", "schedule.category", "schedule.priority"}, issues)
}

func TestPublicationInboxIgnoresOnlyPublishingGoals(t *testing.T) {
	s := NewAutomationDraftService(nil, NewAutomationAdapterRegistry())
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination_mode"] = "matching"
	impl := customNativeMailboxCandidate("Implementation")
	c.Nodes = append(c.Nodes, impl.Nodes...)
	c.Edges = append(c.Edges, impl.Edges...)
	for _, invalid := range []any{true, strings.Repeat("x", MaxTaskGoalLength+1)} {
		for _, node := range c.Nodes {
			if node.Role == "native_inbox" {
				node.Config["goal"] = invalid
			}
		}
		issues := s.ValidateCandidate(c)
		require.Len(t, issues, 1)
		require.Equal(t, "custom_approved_inbox", issues[0].NodeKey)
		require.Equal(t, "goal", issues[0].Code)
	}
}

func TestPublicationInboxClearsPreviousImplementationGoal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
		twoStep bool
		want    models.TaskGoalStatus
	}{
		{name: "configured goal", want: models.TaskGoalStatusCleared},
		{name: "independently replaced goal", replace: true, want: models.TaskGoalStatusActive},
		{name: "remove goal before switching", twoStep: true, want: models.TaskGoalStatusCleared},
		{name: "preserve replacement across both saves", replace: true, twoStep: true, want: models.TaskGoalStatusActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			h := newAutomationSaveStoreHarness(t, "Switch inbox")
			c := customNativeMailboxCandidate("Switch inbox")
			const key = "custom_approved_inbox"
			inbox, _ := findDraftNode(c, key)
			inbox.Config["goal"] = "Finish all implementation requests"
			req := AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: c}
			saved, err := h.compiler.Save(ctx, req)
			require.NoError(t, err)
			id := automationResourceID(t, saved.Definition, key, "task")
			goals := h.stores.TaskGoals
			original, err := goals.GetByTaskID(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, original)
			require.Equal(t, models.TaskGoalStatusActive, original.Status)
			if tc.replace {
				original = &models.TaskGoal{TaskID: id, GoalID: persistence.NewID(), Objective: "Manual goal", Status: models.TaskGoalStatusActive}
				require.NoError(t, goals.CreateOrReplace(ctx, original))
			}
			req.AutomationID = saved.Definition.Automation.ID
			delete(inbox.Config, "goal")
			if tc.twoStep {
				_, err = h.compiler.Save(ctx, req)
				require.NoError(t, err)
				goal, err := goals.GetByTaskID(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, goal)
				require.Equal(t, original.GoalID, goal.GoalID)
				require.Equal(t, tc.want, goal.Status)
			}
			for i, n := range c.Nodes {
				if n.Role == "implementation" {
					c.Nodes[i] = models.AutomationDraftNode{Key: n.Key, Name: "Publish", Type: models.AutomationNodeAction, Role: "publish_to_channel", Config: map[string]any{"destination_mode": "matching"}}
				}
			}
			updated, err := h.compiler.Save(ctx, req)
			require.NoError(t, err)
			require.Equal(t, id, automationResourceID(t, updated.Definition, key, "task"))
			goal, err := goals.GetByTaskID(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, goal)
			require.Equal(t, original.GoalID, goal.GoalID)
			require.Equal(t, tc.want, goal.Status)
			if !tc.replace {
				req.Candidate = customNativeMailboxCandidate(c.Name)
				restored, _ := findDraftNode(req.Candidate, key)
				restored.Config["goal"] = original.Objective
				_, err = h.compiler.Save(ctx, req)
				require.NoError(t, err)
				goal, err = goals.GetByTaskID(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, goal)
				require.Equal(t, models.TaskGoalStatusActive, goal.Status)
				require.Equal(t, original.Objective, goal.Objective)
			}
		})
	}
}

func TestPublicationInboxReconnectedToImplementation(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Reconnect inbox")
	c := customNativeMailboxCandidate("Reconnect inbox")
	inbox, _ := findDraftNode(c, "custom_approved_inbox")
	delete(inbox.Config, "prompt")
	plan, candidate, err := h.compiler.PreviewSave(t.Context(), h.project.ID, c)
	require.NoError(t, err)
	require.Len(t, plan.Validation, 1)
	require.Equal(t, "missing_prompt", plan.Validation[0].Code)
	inbox, _ = findDraftNode(candidate, "custom_approved_inbox")
	require.Equal(t, "", inbox.Config["prompt"])
	inbox.Config["prompt"] = "Process approved requests"
	saved, err := h.compiler.Save(testOrgContext(t), AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	task, err := h.taskRepo.GetByID(testOrgContext(t), automationResourceID(t, saved.Definition, "custom_approved_inbox", "task"))
	require.NoError(t, err)
	require.Contains(t, task.Prompt, "Process approved requests")
}

func TestPublicationInboxPromptRequirement(t *testing.T) {
	s := NewAutomationDraftService(nil, NewAutomationAdapterRegistry())
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination_mode"] = "matching"
	impl := customNativeMailboxCandidate("Implementation")
	c.Nodes = append(c.Nodes, impl.Nodes...)
	c.Edges = append(c.Edges, impl.Edges...)
	for _, prompt := range []any{" ", nil} {
		for _, n := range c.Nodes {
			if n.Role == "native_inbox" {
				n.Config["prompt"] = prompt
			}
		}
		issues := s.ValidateCandidate(c)
		require.Len(t, issues, 1)
		require.Equal(t, "custom_approved_inbox", issues[0].NodeKey)
		require.Equal(t, "missing_prompt", issues[0].Code)
	}
}

func TestPublicationInboxIgnoresOnlyNativeReferences(t *testing.T) {
	s := NewAutomationDraftService(nil, NewAutomationAdapterRegistry())
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination_mode"] = "matching"
	impl := customNativeMailboxCandidate("Implementation")
	c.Nodes = append(c.Nodes, impl.Nodes...)
	c.Edges = append(c.Edges, impl.Edges...)
	for _, node := range c.Nodes {
		if node.Role == "native_inbox" {
			node.Config["agent_ref"] = "missing-agent"
			node.Config["model_config_id"] = "missing-model"
		}
	}
	issues := s.ValidateCandidateWithCapabilities(c, models.AutomationCapabilitySnapshot{})
	require.Len(t, issues, 2)
	for _, issue := range issues {
		require.Equal(t, "custom_approved_inbox", issue.NodeKey)
	}
	require.ElementsMatch(t, []string{"agent_ref", "model_config_id"}, []string{issues[0].Code, issues[1].Code})
}

type publicationMock struct {
	mu          sync.Mutex
	calls       []string
	failure     *SendMessageResult
	onFirstSend func()
}

func (m *publicationMock) SendOutboundMessage(_ context.Context, to, subject, body string) SendMessageResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, to+"|"+subject+"|"+body)
	if len(m.calls) == 1 && m.onFirstSend != nil {
		m.onFirstSend()
	}
	if m.failure != nil {
		return *m.failure
	}
	return SendMessageResult{OK: true, MessageID: "123"}
}

func publicationMailbox(t *testing.T, db persistence.ChannelStore, id string, router *ChannelMessageRouter, sender *publicationMock) func(*publicationMock) {
	m := teststores.MailboxManager(t, db, id, func(a channel.Action) channel.Result {
		if sender == nil {
			return channel.Result{SafeToRetry: true}
		}
		result := sender.SendOutboundMessage(t.Context(), a.Target, a.Subject, a.Body)
		return channel.Result{OK: result.OK, MessageID: result.MessageID, SafeToRetry: result.SafeToRetry}
	})
	router.ConfigureConnections(db, m, func(context.Context, channel.Action) error { return nil })
	router.SetProjectAuthorization(nil, true)
	return func(next *publicationMock) { sender = next }
}

func TestPublicationFromOutboundPermissions(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Publish from permissions")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := h.project.ID
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	conn := teststores.AssignMailbox(t, h.stores.ChannelConnections, project)
	nativePolicy(t, owner, h.stores.ChannelConnections, project, "email", nativeMode("actions.send", "allow"), nativeList(conn, "outbound.email", "team@example.org"))
	targets, err := h.stores.ChannelTargets.ListByProject(owner, project)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	candidate := automationfixture.Publication()
	publicationTargetForTask(candidate, "draft").Config["destination"] = targets[0].ID
	saved, err := h.compiler.Save(owner, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	d := saved.Definition
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("draft")}})
	svc := NewAlertService(h.stores.Alerts, nil)
	task := automationResourceID(t, d, "draft", "task")
	a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: "copy", Message: "evidence", Metadata: map[string]any{"subject": "Report"}})
	require.NoError(t, err)
	require.NotNil(t, a.Publication)
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	publicationMailbox(t, h.stores.ChannelConnections, conn, router, mock)
	require.NoError(t, svc.deliverPublications(ctx, router, project, binding("inbox")))
	require.Empty(t, mock.calls)
	require.NoError(t, svc.ReviewPublication(owner, project, a.ID, a.Publication.Revision, "approve", "", ""))
	require.NoError(t, svc.deliverPublications(ctx, router, project, binding("inbox")))
	require.Equal(t, []string{"team@example.org|Report|copy"}, mock.calls)
}

func prepareConnectionPublication(t *testing.T, h automationSaveHarness, ctx, owner context.Context, mode, thread string) (*AlertService, context.Context, string) {
	t.Helper()
	project := h.project.ID
	targets, err := h.stores.ChannelTargets.ListByProject(owner, project)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	candidate := automationfixture.Publication()
	config := publicationTargetForTask(candidate, "draft").Config
	config["destination_mode"] = mode
	if mode == "fixed" {
		config["destination"] = targets[0].ID
		if thread != "" {
			config["thread_id"] = thread
		}
	} else {
		delete(config, "destination")
	}
	saved, err := h.compiler.Save(owner, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	d := saved.Definition
	binding := models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, "draft").ID}
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding}})
	task := automationResourceID(t, d, "draft", "task")
	return NewAlertService(h.stores.Alerts, nil), source, task
}

func TestPublicationBotRename(t *testing.T) {
	for _, tc := range []struct{ provider, kind, id, thread string }{
		{"slack", "channel", "C12345678", "1734567890.123456"},
		{"discord", "channel", "111", "222"},
		{"telegram", "chat", "-100123", "42"},
	} {
		for _, mode := range []string{"fixed", "matching"} {
			t.Run(tc.provider+"/"+mode, func(t *testing.T) {
				h := newAutomationSaveStoreHarness(t, "Rename publishing bot")
				project, store := h.project.ID, h.stores.ChannelConnections
				ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
				owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
				r := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
				m := channel.NewManager(1, store)
				defer m.Shutdown(ctx)
				r.ConfigureConnections(store, m, store.Authorize)
				r.SetProjectAuthorization(NewProjectAccessService(h.stores.ProjectAccess), false)
				r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
				r.OpenBots(nil, nil, nil)
				token := tc.provider + "_bot_token"
				r.native.bots[tc.provider] = func(_ context.Context, b persistence.SettingsStore) (botInstallation, error) {
					// Both tokens identify the same provider account.
					if v, _ := b.Get(ctx, token); v == "rotated" {
						b = &botSettings{values: map[string]string{token: "42"}}
					}
					return &simulatedBot{tc.provider, b, nil}, nil
				}
				op := NativeChange{Global: true, Provider: tc.provider, Operation: "save", Installation: "Engineering", BotValues: map[string]string{token: "42"}}
				save := func() {
					t.Helper()
					require.NoError(t, r.ManageNative(owner, models.AllProjectsID, op))
				}
				save()
				accounts := r.NativeAccounts(owner, models.AllProjectsID)
				require.Len(t, accounts, 1)
				op.ID, op.Revision = accounts[0].Connection.ID, accounts[0].Connection.Revision
				require.NoError(t, store.Assign(owner, project, op.ID, true, false, 0))
				origin, err := store.Resolve(owner, project, tc.provider, op.ID)
				require.NoError(t, err)
				field := "outbound." + tc.kind
				member := tc.id
				if tc.kind == "chat" {
					member += ":" + tc.thread
				}
				require.NoError(t, store.RecordMember(owner, origin, field, channel.Member{ID: member}, false))
				nativePolicy(t, owner, store, project, tc.provider, nativeMode("actions.send", "ask"), nativeMode(field, "list"), nativeList(op.ID, field, member))
				thread := ""
				if tc.kind == "channel" {
					thread = tc.thread
				}
				svc, source, task := prepareConnectionPublication(t, h, ctx, owner, mode, thread)
				svc.SetChannelMessageRouter(r)
				draft := func(body string) *models.Alert {
					t.Helper()
					a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: body, Metadata: map[string]any{"connection_id": op.ID, "platform": tc.provider, "target_kind": tc.kind, "target_id": tc.id, "thread_id": tc.thread}})
					require.NoError(t, err)
					require.NotNil(t, a.Publication)
					return a
				}
				approve := func(a *models.Alert) error {
					return svc.ReviewPublication(owner, project, a.ID, a.Publication.Revision, "approve", "", "")
				}
				a := draft("Unchanged settings")
				// The edit form sends blank credentials and explicit defaults.
				op.BotValues = map[string]string{token: "", tc.provider + "_send_responses": "true"}
				switch tc.provider {
				case "slack":
					op.BotValues[SlackSettingBotTokenSource] = SlackBotTokenSourceOAuth
				case "telegram":
					op.BotValues[TelegramSettingRichMessagesV2] = "true"
				}
				save()
				require.NoError(t, approve(a))
				require.Equal(t, op.Revision, r.NativeAccounts(owner, models.AllProjectsID)[0].Connection.Revision)
				a = draft("Release notes")
				op.Installation = "Engineering Bot"
				save()
				require.Equal(t, op.Installation, r.NativeAccounts(owner, models.AllProjectsID)[0].Connection.DisplayName)
				require.NoError(t, approve(a))
				a = draft("Next release")
				op.Installation, op.BotValues[token] = "New bot name", "rotated"
				save()
				require.ErrorContains(t, approve(a), "publication changed")
				op.Revision++
				a = draft("Configuration update")
				op.Installation, op.BotValues[token] = "Support", ""
				op.BotValues[tc.provider+"_send_responses"] = "false"
				save()
				require.ErrorContains(t, approve(a), "publication changed")
				op.Revision++
				a = draft("Project access revoked")
				op.Global = false
				op.Assignment, err = store.Assignment(owner, project, op.ID)
				require.NoError(t, err)
				op.Assignment.Active = false
				require.NoError(t, r.ManageNative(owner, project, op))
				require.ErrorContains(t, approve(a), "publication changed")
			})
		}
	}
}

func TestPublicationConnectionSave(t *testing.T) {
	for _, tc := range []struct{ provider, kind, target string }{
		{"slack", "channel", "C12345678"},
		{"email", "email", "team@example.org"},
	} {
		for _, mode := range []string{"fixed", "matching"} {
			t.Run(tc.provider+"/"+mode, func(t *testing.T) {
				h := newAutomationSaveStoreHarness(t, "Save publishing account")
				project, store := h.project.ID, h.stores.ChannelConnections
				ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
				owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
				r := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
				m := channel.NewManager(1, store)
				defer m.Shutdown(ctx)
				r.ConfigureConnections(store, m, store.Authorize)
				r.SetProjectAuthorization(NewProjectAccessService(h.stores.ProjectAccess), false)
				mail := &EmailService{connectIMAP: func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) {
					return newFakeEmailIMAPClient(), nil
				}, verifySMTP: func(context.Context, EmailRuntimeConfig) error { return nil }}
				// Exercise Save and approval without starting background mailbox polling.
				mail.SetStartGate(func() bool { return false })
				r.OpenNative(mail, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
				team, scopes := "Acme", "chat:write,channels:read"
				slack := &SlackService{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					require.Equal(t, "/api/auth.test", req.URL.Path)
					body := `{"ok":true,"team":"` + team + `","team_id":"T1","user":"helper","user_id":"U9","bot_id":"B9"}`
					resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}
					resp.Header.Set("X-OAuth-Scopes", scopes)
					return resp, nil
				})}}
				r.OpenBots(slack, nil, nil)
				op := NativeChange{Global: true, Provider: tc.provider, Operation: "save"}
				thread := ""
				if tc.provider == "slack" {
					op.Installation = "Engineering"
					op.BotValues = map[string]string{SlackSettingBotTokenSource: SlackBotTokenSourceManual, SlackSettingBotTokenOverride: "a"}
					thread = "1734567890.123456"
				} else {
					op.Email = EmailRuntimeConfig{Provider: "custom", Address: "bot@example.org", Password: "original", IMAPHost: "imap.example.org", SMTPHost: "smtp.example.org", IMAPPort: 993, SMTPPort: 587, PollInterval: 15 * time.Second}
				}
				save := func() {
					t.Helper()
					require.NoError(t, r.ManageNative(owner, project, op))
				}
				save()
				account := func() NativeAccount { return r.NativeAccounts(owner, models.AllProjectsID)[0] }
				c := account().Connection
				op.ID, op.Revision = c.ID, c.Revision
				require.NoError(t, store.Assign(owner, project, c.ID, true, false, 0))
				field := "outbound." + tc.kind
				if tc.provider == "slack" {
					origin, err := store.Resolve(owner, project, tc.provider, c.ID)
					require.NoError(t, err)
					require.NoError(t, store.RecordMember(owner, origin, field, channel.Member{ID: tc.target}, false))
				}
				nativePolicy(t, owner, store, project, tc.provider, nativeMode("actions.send", "allow"), nativeList(c.ID, field, tc.target))
				svc, source, task := prepareConnectionPublication(t, h, ctx, owner, mode, thread)
				check := func(body string, preserve bool) {
					t.Helper()
					a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: body, Metadata: map[string]any{"connection_id": c.ID, "platform": tc.provider, "target_kind": tc.kind, "target_id": tc.target, "thread_id": thread}})
					require.NoError(t, err)
					require.NotNil(t, a.Publication)
					save()
					err = svc.ReviewPublication(owner, project, a.ID, a.Publication.Revision, "approve", "", "")
					if preserve {
						require.NoError(t, err)
						require.Equal(t, op.Revision, account().Connection.Revision)
					} else {
						require.ErrorContains(t, err, "publication changed")
						op.Revision++
					}
				}
				if tc.provider == "slack" {
					delete(op.BotValues, SlackSettingBotTokenOverride)
					team = "New Workspace"
					check("Workspace renamed", true)
					require.Equal(t, team, account().Bot.Team)
					scopes = "channels:read, chat:write"
					check("Scopes reordered", true)
					scopes = "channels:read"
					check("Permission removed", false)
				} else {
					op.Email.Address, op.Email.Password = "", ""
					op.EmailIntakePresent = true
					enabled := true
					op.EmailSendResponses = &enabled
					check("Mailbox unchanged", true)
					op.Email.Password = "new credential"
					check("Password replaced", false)
					op.Email.Password = ""
					op.Email.PollInterval = 30 * time.Second
					check("Polling changed", false)
					op.Email.SMTPPort = 465
					check("SMTP port changed", false)
					op.Global = false
					assignment, err := store.Assignment(owner, project, c.ID)
					require.NoError(t, err)
					op.Assignment = assignment
					op.Assignment.Active = false
					check("Project access revoked", false)
				}
			})
		}
	}
}

func TestPublicationSlackDirectMessage(t *testing.T) {
	for _, tc := range []struct{ id, conversation string }{{"D2", "D2"}, {"U1", "D1"}} {
		t.Run(tc.id, func(t *testing.T) {
			h := newAutomationSaveStoreHarness(t, "Publish a Slack DM")
			project := h.project.ID
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			store := h.stores.ChannelConnections
			conn := channel.Connection{ID: "bot", Provider: "slack", Scope: "T1", Account: "U9", OwnerKind: "organization", OwnerID: "default", CredentialRef: "fixture", Enabled: true}
			require.NoError(t, store.Save(owner, conn, 0))
			require.NoError(t, store.Assign(owner, project, conn.ID, true, false, 0))
			origin, err := store.Resolve(owner, project, conn.Provider, conn.ID)
			require.NoError(t, err)
			service := &SlackService{}
			api := newSlackInstallationFixture(t, service)
			bot := stagedSlack(t, service, conn.ID, "a", false)
			verifySlackFixture(t, bot, conn.Scope)
			require.NoError(t, bot.ValidateMember(owner, "outbound.user", tc.id))
			require.NoError(t, store.RecordMember(owner, origin, "outbound.user", channel.Member{ID: tc.id}, false))
			nativePolicy(t, owner, store, project, conn.Provider, nativeMode("actions.send", "ask"), nativeMode("actions.dm", "ask"), nativeMode("outbound.user", "list"), nativeList(conn.ID, "outbound.user", tc.id))
			targets, err := h.stores.ChannelTargets.ListByProject(owner, project)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			require.Equal(t, "user", targets[0].TargetKind)
			h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
			candidate := automationfixture.Publication()
			publicationTargetForTask(candidate, "draft").Config["destination"] = targets[0].ID
			saved, err := h.compiler.Save(owner, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: candidate})
			require.NoError(t, err)
			d := saved.Definition
			binding := func(key string) models.AutomationBinding {
				return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
			}
			manager := channel.NewManager(1, store)
			defer manager.Shutdown(ctx)
			manager.Register(conn.Provider, func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
				return &botRuntime{botInstallation: bot, c: c, settings: &botSettings{values: map[string]string{}}}, nil
			})
			router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
			router.ConfigureConnections(store, manager, store.Authorize)
			require.NoError(t, router.ReloadConnections(owner))
			require.Eventually(t, func() bool { return manager.Status(conn.ID, 0).State == "ready" }, 5*time.Second, time.Millisecond)
			svc := NewAlertService(h.stores.Alerts, nil)
			source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("draft")}})
			task := automationResourceID(t, d, "draft", "task")
			approve := func() {
				t.Helper()
				a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: "Weekly report"})
				require.NoError(t, err)
				require.NotNil(t, a.Publication)
				require.Equal(t, tc.id, a.Publication.Target.TargetID)
				require.NoError(t, svc.deliverPublications(owner, router, project, binding("inbox")))
				require.Empty(t, api.posts)
				require.NoError(t, svc.ReviewPublication(owner, project, a.ID, a.Publication.Revision, "approve", "", ""))
			}
			approve()
			require.NoError(t, svc.deliverPublications(owner, router, project, binding("inbox")))
			require.Len(t, api.posts, 1)
			require.Equal(t, "a/"+tc.conversation+"//Weekly report", <-api.posts)
			approve()
			nativePolicy(t, owner, store, project, conn.Provider, nativeMode("actions.dm", "off"))
			require.NoError(t, svc.deliverPublications(owner, router, project, binding("inbox")))
			require.Empty(t, api.posts)
		})
	}
}

func TestPublicationLifecycle(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Publish")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := automationfixture.Publication()
	for i, n := range c.Nodes {
		if n.Role == "publish_to_channel" {
			c.Nodes[i].Config["destination"] = target.ID
		}
	}
	save := func() *models.AutomationDefinition {
		saved, e := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
		require.NoError(t, e)
		return saved.Definition
	}
	d := save()
	other := save()
	binding := func(d *models.AutomationDefinition, k string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, k).ID}
	}
	inbox := binding(d, "inbox")
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding(d, "draft")}})
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	svc := NewAlertService(h.stores.Alerts, nil)
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	setSender := publicationMailbox(t, h.stores.ChannelConnections, target.ConnectionID, router, mock)
	draft := func() *models.Alert {
		task := automationResourceID(t, d, "draft", "task")
		a, e := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: "exact copy", Message: "evidence", Metadata: map[string]any{"subject": "Subject", "target": "evil"}})
		require.NoError(t, e)
		require.NotNil(t, a.Publication)
		return a
	}
	get := func(a *models.Alert) *models.Alert {
		v, e := svc.GetByID(ctx, project, a.ID)
		require.NoError(t, e)
		return v
	}
	review := func(a *models.Alert, op string) error {
		return svc.ReviewPublication(human, project, a.ID, a.Publication.Revision, op, "edited", "Edited subject")
	}
	run := func() { require.NoError(t, svc.deliverPublications(ctx, router, project, inbox)) }
	task := automationResourceID(t, d, "draft", "task")
	_, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, Title: "Missing body", SourceTaskID: &task, Message: "private"})
	require.Error(t, err)
	wrong := automationResourceID(t, other, "draft", "task")
	_, err = svc.CreateActionable(source, &models.Alert{ProjectID: project, Title: "Wrong task", SourceTaskID: &wrong, Body: "copy"})
	require.Error(t, err)
	a := draft()
	// Old fixed IDs must be reselected even when the same address is now allowed.
	old := target
	old.ID, old.Name = "saved", "old"
	require.NoError(t, h.stores.Fixtures.SeedChannelTarget(ctx, old))
	node := publicationTargetForTask(c, "draft")
	node.Config["destination"] = old.ID
	issues, err := h.drafts.validateCandidateForProject(ctx, project, c)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	require.Equal(t, "destination", issues[0].Code)
	node.Config["destination"] = target.ID
	require.Error(t, svc.SetDecision(ctx, project, a.ID, models.AlertDecisionApproved))
	require.Error(t, svc.ReviewPublication(source, project, a.ID, a.Publication.Revision, "approve", "", ""))
	require.Error(t, svc.ReviewPublication(human, "other", a.ID, a.Publication.Revision, "approve", "", ""))
	require.NoError(t, review(a, "reject"))
	run()
	require.Empty(t, mock.calls)
	a = draft()
	require.NoError(t, review(a, "approve"))
	require.NoError(t, review(a, "edit"))
	run()
	require.Empty(t, mock.calls)
	require.Error(t, review(a, "approve"))
	a = get(a)
	require.NoError(t, review(a, "approve"))
	require.Error(t, review(a, "approve"))
	_, err = svc.ClaimApproved(ctx, project, a.ID, "agent", time.Minute)
	require.Error(t, err)
	require.NoError(t, svc.deliverPublications(ctx, router, project, binding(other, "inbox")))
	require.Empty(t, mock.calls)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e := svc.deliverPublications(ctx, router, project, inbox); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	run()
	require.Equal(t, []string{"team@example.org|Edited subject|edited"}, mock.calls)
	require.Equal(t, models.AlertProcessingCompleted, get(a).ProcessingState)
	require.Equal(t, "123", get(a).Publication.Attempts[0].MessageID)
	analyst := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding(other, "draft")}})
	report, err := svc.ListFilteredSummariesForRuntime(analyst, project, models.AlertListFilter{ProcessingState: models.AlertProcessingCompleted})
	require.NoError(t, err)
	require.Len(t, report, 1)
	require.Contains(t, report[0].Message, "edited")
	require.NotContains(t, report[0].Message, "evidence")
	require.Equal(t, 1, nativeWorkCount(t, h.stores, storefixture.WorkItemMatch{AutomationID: d.Automation.ID, Key: "alert:" + a.ID, Status: "completed"}))
	t.Run("saved defaults do not override approved recipient or subject", func(t *testing.T) {
		sender := &publicationMock{}
		setSender(sender)
		defer setSender(mock)
		post := draft()
		require.NoError(t, review(post, "approve"))
		home := target
		home.ID, home.Name, home.TargetID, home.Home, home.DefaultSubject = "other", "other", "other@example.org", true, "New default"
		require.NoError(t, h.stores.Fixtures.SeedChannelTarget(ctx, home))
		run()
		require.Equal(t, []string{"team@example.org|Subject|exact copy"}, sender.calls)
		require.Equal(t, models.AlertProcessingCompleted, get(post).ProcessingState)
	})
	t.Run("deleted between scan and claim", func(t *testing.T) {
		for range 3 {
			require.NoError(t, review(draft(), "approve"))
		}
		store, err := svc.publications()
		require.NoError(t, err)
		ids, err := store.ReadyPublications(ctx, project, inbox)
		require.NoError(t, err)
		require.Len(t, ids, 3)
		sender := &publicationMock{onFirstSend: func() {
			require.NoError(t, svc.Delete(ctx, project, ids[1]))
		}}
		setSender(sender)
		defer setSender(mock)
		require.NoError(t, svc.deliverPublications(ctx, router, project, inbox))
		require.Len(t, sender.calls, 2)
		for _, id := range []string{ids[0], ids[2]} {
			delivered, err := svc.GetByID(ctx, project, id)
			require.NoError(t, err)
			require.Equal(t, models.AlertProcessingCompleted, delivered.ProcessingState)
		}
	})
	a = draft()
	require.NoError(t, review(a, "approve"))
	setSender(nil)
	run()
	require.True(t, get(a).CanRetryPublication())
	for _, tc := range []struct {
		result SendMessageResult
		retry  bool
	}{
		{SendMessageResult{Error: "email channel is not fully configured", SafeToRetry: true}, true},
		{SendMessageResult{Error: "email channel is not configured"}, false},
		{SendMessageResult{Error: "unknown", SafeToRetry: true, MessageID: "accepted"}, false},
	} {
		failed := draft()
		require.NoError(t, review(failed, "approve"))
		sender := &publicationMock{failure: &tc.result}
		setSender(sender)
		run()
		run()
		require.Len(t, sender.calls, 1)
		require.Equal(t, tc.retry, get(failed).CanRetryPublication())
		if !tc.retry {
			require.Error(t, review(failed, "retry"))
		}
	}
	setSender(mock)
	require.NoError(t, review(a, "retry"))
	run()
	require.Len(t, mock.calls, 2)
	a = draft()
	mock.failure = &SendMessageResult{Error: "timeout"}
	require.NoError(t, review(a, "approve"))
	run()
	require.Error(t, review(a, "retry"))
	run()
	require.Len(t, mock.calls, 3)
	a = draft()
	require.NoError(t, review(a, "approve"))
	store, _ := svc.publications()
	claimed, err := store.BeginPublication(ctx, project, a.ID, inbox)
	require.NoError(t, err)
	require.True(t, store.PublicationStillCurrent(ctx, claimed))
	svc = NewAlertService(h.stores.Alerts, nil)
	run()
	require.Len(t, mock.calls, 3)
	a = draft()
	require.NoError(t, review(a, "approve"))
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	// Reassignment must invalidate approval even if the mailbox ID stays the same.
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, target.ConnectionID, false, false, 1))
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, target.ConnectionID, true, false, 2))
	require.False(t, store.PublicationStillCurrent(ctx, claimed))
	run()
	require.Equal(t, models.AlertProcessingFailed, get(a).ProcessingState)
	require.Len(t, mock.calls, 3)
	a = draft()
	require.NoError(t, review(a, "approve"))
	setSender(nil)
	run()
	require.True(t, get(a).CanRetryPublication())
	require.NoError(t, review(a, "retry"))
	require.False(t, get(a).CanRetryPublication())
	setSender(mock)
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, target.ConnectionID, false, false, 3))
	run()
	stale := get(a)
	require.Contains(t, stale.ProcessingError, "Review invalidated")
	require.False(t, stale.CanRetryPublication())
	require.Error(t, review(stale, "retry"))
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, target.ConnectionID, true, false, 4))
	require.Len(t, mock.calls, 3)
	a = draft()
	require.NoError(t, review(a, "approve"))
	pending := draft()
	require.NoError(t, h.lifecycle.Pause(ctx, project, d.Automation.ID))
	run()
	require.Len(t, mock.calls, 3)
	require.NoError(t, h.lifecycle.Delete(ctx, project, d.Automation.ID))
	require.Error(t, review(pending, "approve"))
	require.Equal(t, models.AlertDecisionDismissed, get(pending).DecisionState)
	// Removing the original inbox must neither unlock an active attempt nor
	// leave it permanently claimed once its lease expires.
	require.NoError(t, svc.reconcileExpiredPublications(ctx, time.Now().UTC()))
	require.Error(t, svc.Delete(ctx, project, claimed.ID))
	require.NoError(t, svc.reconcileExpiredPublications(ctx, claimed.ClaimExpiresAt.Add(time.Second)))
	recovered := get(claimed)
	require.Equal(t, models.AlertProcessingFailed, recovered.ProcessingState)
	require.Contains(t, recovered.ProcessingError, "unconfirmed")
	require.False(t, recovered.CanRetryPublication())
	require.Error(t, review(recovered, "retry"))
	require.Len(t, recovered.Publication.Attempts, 1)
	require.Equal(t, claimed.Claimant, recovered.Publication.Attempts[0].ID)
	require.NotNil(t, recovered.Publication.Attempts[0].Finished)
	require.NoError(t, svc.Delete(ctx, project, claimed.ID))
	run()
	require.Len(t, mock.calls, 3)
}

func TestPublicationDeletionCancelsOutstandingWork(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Publication deletion")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination"] = target.ID
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("schedule")}})
	task := automationResourceID(t, d, "schedule", "task")
	svc := NewAlertService(h.stores.Alerts, nil)
	draft := func(approve bool) string {
		a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, Title: "Draft", SourceTaskID: &task, Body: "text"})
		require.NoError(t, err)
		if approve {
			require.NoError(t, svc.ReviewPublication(ctx, project, a.ID, a.Publication.Revision, "approve", "", ""))
		}
		return a.ID
	}
	check := func(id, status string) {
		t.Helper()
		require.Equal(t, 1, nativeWorkCount(t, h.stores, storefixture.WorkItemMatch{AutomationID: d.Automation.ID, Key: "alert:" + id, Status: status}), status)
	}
	inbox := binding("inbox")
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	sender := &publicationMock{}
	publicationMailbox(t, h.stores.ChannelConnections, target.ConnectionID, router, sender)
	sent := draft(true)
	require.NoError(t, svc.deliverPublications(ctx, router, project, inbox))
	failed := draft(true)
	require.NoError(t, svc.deliverPublications(ctx, nil, project, inbox))
	pending, queued := draft(false), draft(true)
	require.NoError(t, svc.Delete(ctx, project, pending))
	check(pending, "cancelled")
	check(queued, "active")
	require.Error(t, svc.DeleteBulk(ctx, project, []string{queued, "missing"}))
	check(queued, "active")
	require.NoError(t, svc.DeleteBulk(ctx, project, []string{queued, sent}))
	check(queued, "cancelled")
	check(sent, "completed")
	check(failed, "failed")
	pending, queued = draft(false), draft(true)
	require.NoError(t, svc.DeleteAll(ctx, project))
	check(pending, "cancelled")
	check(queued, "cancelled")
	check(failed, "cancelled")
	for _, status := range []string{"failed", "completed"} {
		require.Equal(t, 1, nativeActivityCount(t, h.stores, storefixture.ActivityMatch{AutomationID: d.Automation.ID, Type: "publish_to_channel", Status: status}))
	}
	require.NoError(t, svc.deliverPublications(ctx, router, project, inbox))
	require.Len(t, sender.calls, 1)
	counts, _, active, err := h.stores.Automations.LiveNodeCounts(ctx, project, d.Automation.ID, d.Version.ID, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Zero(t, active)
	require.Zero(t, counts[binding("review").NodeID].Waiting)
	require.Zero(t, counts[binding("publish").NodeID].Failed)

	t.Run("retry then edit and delete", func(t *testing.T) {
		id := draft(true)
		checkLive := func(failed, waiting int) {
			t.Helper()
			counts, _, _, err := h.stores.Automations.LiveNodeCounts(ctx, project, d.Automation.ID, d.Version.ID, time.Now().Add(-time.Hour))
			require.NoError(t, err)
			require.EqualValues(t, failed, counts[binding("publish").NodeID].Failed)
			require.EqualValues(t, waiting, counts[binding("review").NodeID].Waiting)
		}
		for attempt := 1; attempt <= 2; attempt++ {
			require.NoError(t, svc.deliverPublications(ctx, nil, project, inbox))
			checkLive(1, 0)
			a, err := svc.GetByID(ctx, project, id)
			require.NoError(t, err)
			require.NoError(t, svc.ReviewPublication(ctx, project, id, a.Publication.Revision, "retry", "", ""))
			checkLive(0, 0)
			positions, err := h.stores.Fixtures.CountMatchingPositions(ctx, storefixture.PositionMatch{WorkItemKey: "alert:" + id, NodeID: inbox.NodeID, State: "active"})
			require.NoError(t, err)
			require.Equal(t, 1, positions)
			queued, err := svc.GetByID(ctx, project, id)
			require.NoError(t, err)
			require.Equal(t, a.Publication.Attempts, queued.Publication.Attempts)
		}
		a, err := svc.GetByID(ctx, project, id)
		require.NoError(t, err)
		require.NoError(t, svc.ReviewPublication(ctx, project, id, a.Publication.Revision, "edit", "updated", "subject"))
		checkLive(0, 1)
		require.NoError(t, svc.Delete(ctx, project, id))
		checkLive(0, 0)
		check(id, "cancelled")
	})

	inFlight := draft(true)
	store, err := svc.publications()
	require.NoError(t, err)
	claimed, err := store.BeginPublication(ctx, project, inFlight, inbox)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Error(t, svc.Delete(ctx, project, inFlight))
	require.NoError(t, svc.DeleteBulk(ctx, project, []string{inFlight}))
	require.NoError(t, svc.DeleteAll(ctx, project))
	check(inFlight, "active")
	require.NoError(t, store.FinishPublication(ctx, project, inFlight, claimed.Claimant, "abc", "", false))
	check(inFlight, "completed")

	interrupted := draft(true)
	lost, err := store.BeginPublication(ctx, project, interrupted, inbox)
	require.NoError(t, err)
	require.NotNil(t, lost)
	require.NoError(t, svc.reconcileExpiredPublications(ctx, lost.ClaimExpiresAt.Add(time.Second)))
	check(interrupted, "failed")
	check(inFlight, "completed")
	require.NoError(t, svc.deliverPublications(ctx, router, project, inbox))
	require.Len(t, sender.calls, 1)
	require.NoError(t, svc.Delete(ctx, project, interrupted))
	check(interrupted, "cancelled")
}

func scheduledPublication() models.AutomationDraftCandidate {
	c := automationfixture.Publication()
	c.Nodes[0].Config["prompt"] = c.Nodes[1].Config["prompt"]

	c.Nodes = append(c.Nodes[:1], c.Nodes[2:]...)
	c.Edges = c.Edges[1:]
	c.Edges[0].From = "schedule"
	c.Edges[0].Key = "schedule_to_proposal"
	return c
}

func TestPublicationWorkerDispatch(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Publish worker")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	for i, n := range c.Nodes {
		if n.Role == "publish_to_channel" {
			c.Nodes[i].Config["destination"] = target.ID
		}
	}
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	worker := NewWorkerService(nil, 1, h.stores.Projects)
	worker.SetTaskRepo(h.taskRepo)
	worker.automationRepo = h.automationRepo
	svc := NewAlertService(h.stores.Alerts, nil)
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	publicationMailbox(t, h.stores.ChannelConnections, target.ConnectionID, router, mock)
	worker.llmSvc = &LLMService{taskRepo: h.taskRepo, automationRepo: h.automationRepo, taskSvc: NewTaskService(h.taskRepo, h.stores.Attachments, worker), alertSvc: svc, channelMessageRouter: router}
	src := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, "schedule").ID}}})
	taskID := automationResourceID(t, d, "schedule", "task")
	proposal, err := svc.CreateActionable(src, &models.Alert{ProjectID: project, SourceTaskID: &taskID, Title: "Reviewed", Body: "Approved message"})
	require.NoError(t, err)
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	require.NoError(t, svc.ReviewPublication(human, project, proposal.ID, proposal.Publication.Revision, "approve", "", ""))
	require.Empty(t, mock.calls)
	_, dispatches, err := h.lifecycle.RunNow(ctx, project, d.Automation.ID)
	require.NoError(t, err)
	require.Len(t, dispatches, 2)
	var drafts int
	for range dispatches {
		leased, err := h.automationRepo.LeaseNextDispatch(ctx, "worker", time.Now().UTC(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, leased)
		envelope, err := h.automationRepo.GetDispatchEnvelope(ctx, leased.ID)
		require.NoError(t, err)
		require.NoError(t, h.automationRepo.MarkDispatchQueued(ctx, leased.ID, "worker"))
		claim, err := h.taskRepo.ClaimQueuedAutomationDispatch(ctx, leased.ID)
		require.NoError(t, err)
		runCtx := withPreparedAutomationExecution(WithAutomationContext(ctx, envelope.Context), claim.Execution.ID)
		handled, err := worker.runNativeSchedule(runCtx, claim.Task)
		require.NoError(t, err)
		if claim.Task.ID == taskID {
			drafts++
			require.False(t, handled)
			require.Contains(t, claim.Task.Prompt, "metadata.subject")
			require.True(t, worker.llmSvc.publicationTask(runCtx, &claim.Task))
			require.Contains(t, claim.Task.Prompt, "Destination platform for this draft: email")
		} else {
			require.True(t, handled)
		}
		require.NoError(t, h.automationRepo.CompleteDispatch(ctx, leased.ID, claim.Execution.ID, models.ExecCompleted, ""))
	}
	require.Equal(t, 1, drafts)
	require.Equal(t, []string{"team@example.org|Reviewed|Approved message"}, mock.calls)
	receipt, err := svc.GetByID(ctx, project, proposal.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingCompleted, receipt.ProcessingState)
	require.Len(t, receipt.Publication.Attempts, 1)
	require.NotEmpty(t, receipt.Publication.Attempts[0].InvocationID)
}

func TestPublicationGenerationAndToolBoundaries(t *testing.T) {
	s := NewAutomationDraftService(nil, NewAutomationAdapterRegistry())
	c := automationfixture.Publication()
	for _, node := range c.Nodes {
		if node.Role == "publish_to_channel" {
			node.Config["destination"] = "agent-chosen"
			node.Config["thread_id"] = "123.456"
		}
	}
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	generated, err := s.PreviewDescription(context.Background(), "Draft a post for human approval and publish", models.AutomationCapabilitySnapshot{}, func(_ context.Context, prompt string) (string, error) {
		require.Contains(t, prompt, "publish_to_channel")
		return string(raw), nil
	})
	require.NoError(t, err)
	publisher := publicationTargetForTask(generated.Candidate, "draft")
	require.NotNil(t, publisher)
	require.Empty(t, publisher.Config["destination"])
	require.NotContains(t, publisher.Config, "thread_id")
	c.Edges[4].From = "draft"
	require.NotEmpty(t, s.ValidateCandidate(c))
	tools := &llmcontracts.RuntimeTools{Executor: func(_ context.Context, name string, _ json.RawMessage) (string, bool, bool, error) {
		return name, true, false, nil
	}}
	for _, name := range []string{"send_message", "create_task", "decide_alert", "create_notification", "list_alerts", "web_search"} {
		tools.Definitions = append(tools.Definitions, llmcontracts.RuntimeToolDefinition{Name: name})
	}
	restrictPublicationTools(tools)
	for _, name := range []string{"send_message", "create_task", "decide_alert"} {
		require.False(t, tools.HasDefinition(name))
		_, _, _, err := tools.Executor(context.Background(), name, nil)
		require.Error(t, err)
	}
	for _, name := range []string{"create_notification", "list_alerts", "web_search"} {
		require.True(t, tools.HasDefinition(name))
	}
}

func TestPublicationTaskRegeneration(t *testing.T) {
	for _, scenario := range []string{"queue failure", "approved", "success", "success with prior execution"} {
		t.Run(scenario, func(t *testing.T) {
			success := strings.HasPrefix(scenario, "success")
			h := newAutomationSaveStoreHarness(t, "Regenerate draft")
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
			project := h.project.ID
			target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
			h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
			c := automationfixture.Publication()
			publicationTargetForTask(c, "draft").Config["destination"] = target.ID
			saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
			require.NoError(t, err)
			d := saved.Definition
			id := automationResourceID(t, d, "draft", "task")
			// The initial scheduled parent finished before the drafting task ran.
			parentID := automationResourceID(t, d, "schedule", "task")
			require.NoError(t, h.taskRepo.UpdateStatus(ctx, parentID, models.StatusCompleted))
			require.NoError(t, h.taskRepo.UpdateStatus(ctx, id, models.StatusCompleted))
			producer := models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, "draft").ID}
			ac := models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{producer}}
			if scenario == "success with prior execution" {
				item, _, err := h.automationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
					Context: ac, Binding: producer, ActivityKey: "execution:prior:run", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityCompleted,
					Resources:   []models.AutomationActivityResource{{ResourceType: "task", ResourceID: id}},
					WorkItemKey: "execution:prior:root", WorkItemKind: "task_execution", WorkItemTitle: "Prior draft",
					EventKey: "execution:prior:entered", ToNodeID: producer.NodeID, Transition: models.AutomationTransitionEntered,
				})
				require.NoError(t, err)
				ac.Bindings[0].WorkItemID = item.ID
			}
			src := WithAutomationContext(ctx, ac)
			alerts := NewAlertService(h.stores.Alerts, nil)
			worker := NewWorkerService(nil, 1, h.stores.Projects)
			worker.SetTaskRepo(h.taskRepo)
			tasks := NewTaskService(h.taskRepo, h.stores.Attachments, worker)
			a, err := alerts.CreateActionable(src, &models.Alert{ProjectID: project, SourceTaskID: &id, Title: "Draft", Body: "original"})
			require.NoError(t, err)
			rev := a.Publication.Revision
			if scenario == "approved" {
				require.NoError(t, alerts.ReviewPublication(ctx, project, a.ID, rev, "approve", "", ""))
			}
			before, err := alerts.GetByID(ctx, project, a.ID)
			require.NoError(t, err)
			task, err := h.taskRepo.GetByID(ctx, id)
			require.NoError(t, err)
			if scenario == "queue failure" {
				require.NoError(t, h.stores.Fixtures.FailExecutionCreation(ctx))
			}
			regen := func() error { return tasks.RegeneratePublication(ctx, alerts, a, rev) }
			require.Error(t, tasks.RegeneratePublication(ctx, alerts, a, "stale"))
			err = regen()
			if success {
				require.NoError(t, err)
				require.Error(t, regen())
			} else if scenario == "approved" {
				require.Error(t, err)
			} else {
				require.ErrorContains(t, err, "forced execution create failure")
			}
			current, err := alerts.GetByID(ctx, project, a.ID)
			require.NoError(t, err)
			queue, err := h.taskRepo.ListReservedActiveLaneAdmissions(ctx)
			require.NoError(t, err)
			if !success {
				require.Equal(t, before.DecisionState, current.DecisionState)
				require.Equal(t, before.Publication, current.Publication)
				require.Equal(t, before.Body, current.Body)
				after, err := h.taskRepo.GetByID(ctx, id)
				require.NoError(t, err)
				require.Equal(t, task.Status, after.Status)
				require.Equal(t, task.Category, after.Category)
				require.Empty(t, queue)
				require.Empty(t, worker.Submitted())
				return
			}
			require.Equal(t, models.AlertDecisionRejected, current.DecisionState)
			require.Len(t, queue, 1)
			require.Equal(t, id, queue[0].Task.ID)
			require.NotEmpty(t, queue[0].ExecutionID)
			require.Len(t, worker.Submitted(), 1)
			require.Equal(t, id, (<-worker.Submitted()).ID)
			require.Equal(t, queue[0].ExecutionID, worker.reserved[id])

			repairs, err := h.automationRepo.ListExecutionProjectionRepairs(ctx, 100)
			require.NoError(t, err)
			require.Empty(t, repairs, "a pending activity is correct for a queued execution")

			// Claim from the durable reservation, as a worker would after restart.
			claim, admitted, err := h.taskRepo.ClaimReservedTaskForDispatch(ctx, id, queue[0].ExecutionID)
			require.NoError(t, err)
			require.True(t, admitted)
			next := withAutomationExecution(WithAutomationContext(ctx, claim.AutomationContext), id, queue[0].ExecutionID)
			handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project, CallerTaskID: id, AlertSvc: alerts})
			_, err = handlers["create_notification"](next, json.RawMessage(`{"type":"publication","title":"Replacement","body":"Updated draft"}`))
			require.NoError(t, err)
			require.Len(t, claim.AutomationContext.Bindings, 1)
			binding := claim.AutomationContext.Bindings[0]
			require.NotEmpty(t, binding.WorkItemID)
			require.NotEqual(t, ac.Bindings[0].WorkItemID, binding.WorkItemID)
			require.Equal(t, producer.NodeID, binding.NodeID)
			require.Equal(t, d.Version.ID, binding.VersionID)
			drafts, err := alerts.ListByProject(ctx, project, 10)
			require.NoError(t, err)
			require.Len(t, drafts, 2)
			for _, draft := range drafts {
				if draft.ID == a.ID {
					require.Equal(t, models.AlertDecisionRejected, draft.DecisionState)
					continue
				}
				require.Equal(t, "Updated draft", draft.Body)
				require.Equal(t, models.AlertDecisionPending, draft.DecisionState)
				require.NotNil(t, draft.Publication)
				require.Empty(t, draft.Publication.ApprovedBy)
				require.Equal(t, d.Version.ID, draft.Publication.VersionID)
				require.Equal(t, target.ID, draft.Publication.Target.ID)
			}
		})
	}
}

func TestPublicationScheduledSourceRegeneration(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Scheduled draft")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID})
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination"] = "missing"
	plan, _, err := h.compiler.PreviewSave(ctx, project, c)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Validation)
	publicationTargetForTask(c, "schedule").Config["destination"] = target.ID
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	task := automationResourceID(t, d, "schedule", "task")
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, "schedule").ID}}})
	svc := NewAlertService(h.stores.Alerts, nil)
	a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, Title: "Draft", SourceTaskID: &task, Body: "text"})
	require.NoError(t, err)
	require.True(t, a.Publication.ScheduledSource)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, target.ConnectionID, false, false, 1))
	require.Error(t, svc.ReviewPublication(ctx, project, a.ID, a.Publication.Revision, "regenerate", "", ""))
	blocked, err := h.automationRepo.LeaseNextDispatch(ctx, "worker", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Nil(t, blocked)
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, target.ConnectionID, true, false, 2))
	require.NoError(t, svc.ReviewPublication(ctx, project, a.ID, a.Publication.Revision, "regenerate", "", ""))
	dispatch, err := h.automationRepo.LeaseNextDispatch(ctx, "worker", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	require.Equal(t, task, dispatch.TaskID)
	current, err := h.taskRepo.GetByID(ctx, task)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, current.Category)
}

func TestPublicationMatching(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Replies")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := h.project.ID
	c := scheduledPublication()
	node := publicationTargetForTask(c, "schedule")
	node.Config["destination_mode"] = "auto"
	require.NotEmpty(t, h.drafts.ValidateCandidate(c))
	node.Config["destination_mode"] = "matching"
	node.Config["destination"] = "saved"
	require.NotEmpty(t, h.drafts.ValidateCandidate(c))
	delete(node.Config, "destination")
	doc, err := EncodeAutomationDraftYAML(c)
	require.NoError(t, err)
	c, err = DecodeAutomationDraftYAML([]byte(doc))
	require.NoError(t, err)
	require.Empty(t, h.drafts.ValidateCandidate(c))
	// Matching can be saved without a configured channel.
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("schedule")}})
	task := automationResourceID(t, d, "schedule", "task")
	svc := NewAlertService(h.stores.Alerts, nil)
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	mailboxID := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0].ConnectionID
	propose := func(platform, kind, id, thread string) *models.Alert {
		connection := ""
		if platform == "email" {
			connection = mailboxID
		}
		a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Finding", Message: "Context", Body: "Reply", Metadata: map[string]any{"connection_id": connection, "platform": platform, "target_kind": kind, "target_id": id, "thread_id": thread, "original_url": "https://example.org/post"}})
		require.NoError(t, err)
		return a
	}
	before := propose("slack", "channel", "C123", "123.456")
	require.NoError(t, h.stores.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "thread", ProjectID: project, Platform: "slack", TargetKind: "channel", Name: "thread", TargetID: "C123", ThreadID: "123.456"}))
	for _, a := range []*models.Alert{
		before,
		propose("slack", "channel", "C123", "123.456"),
		propose("telegram", "chat", "0", "42"),
		propose("telegram", "chat", "-100123", "0"),
		propose("telegram", "chat", "-100123", "-1"),
		propose("slack", "channel", "C123", ""),
		propose("slack", "channel", "C123", "123.457"),
		propose("slack", "user", "C123", "123.456"),
		propose("other", "channel", "C123", "123.456"),
		propose("slack", "channel", "C124", "123.456"),
		propose("", "", "", ""),
	} {
		require.True(t, a.ManualResponse())
		require.Equal(t, models.AlertDecisionNotRequired, a.DecisionState)
		require.Error(t, svc.SetDecision(human, project, a.ID, models.AlertDecisionApproved))
		require.NoError(t, svc.SetDecision(human, project, a.ID, models.AlertDecisionDismissed))
		current, err := svc.GetByID(ctx, project, a.ID)
		require.NoError(t, err)
		require.Equal(t, models.AlertDecisionDismissed, current.DecisionState)
	}
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	router.SetSlackService(mock)
	publicationMailbox(t, h.stores.ChannelConnections, mailboxID, router, mock)
	run := func() { require.NoError(t, svc.deliverPublications(ctx, router, project, binding("inbox"))) }
	approve := func(a *models.Alert) {
		require.NotNil(t, a.Publication)
		require.NoError(t, svc.ReviewPublication(human, project, a.ID, a.Publication.Revision, "approve", "", ""))
	}
	email := propose("email", "email", "team@example.org", "")
	run()
	require.Empty(t, mock.calls)
	approve(email)
	run()
	run()
	require.Equal(t, []string{"team@example.org|Finding|Reply"}, mock.calls)
	stale := propose("email", "email", "team@example.org", "")
	approve(stale)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	require.NoError(t, h.stores.ChannelConnections.Assign(owner, project, mailboxID, false, false, 1))
	run()
	require.Len(t, mock.calls, 1)
	current, err := svc.GetByID(ctx, project, stale.ID)
	require.NoError(t, err)
	require.Equal(t, models.AlertProcessingFailed, current.ProcessingState)
}

func TestPublicationAndImplementationInboxIsolation(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	h := newAutomationSaveStoreHarness(t, "Mixed approvals")
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination"] = target.ID
	impl := customNativeMailboxCandidate("Implementation")
	c.Nodes = append(c.Nodes, impl.Nodes...)
	c.Edges = append(c.Edges, impl.Edges...)
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	bound := func(key string) context.Context {
		return WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding(key)}})
	}
	svc := NewAlertService(h.stores.Alerts, nil)
	propose := func(key string) *models.Alert {
		task := automationResourceID(t, d, key, "task")
		a, err := svc.CreateActionable(bound(key), &models.Alert{ProjectID: project, SourceTaskID: &task, Title: key, Body: "Proposal"})
		require.NoError(t, err)
		return a
	}
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	work := propose("custom_producer")
	require.NoError(t, svc.SetDecision(human, project, work.ID, models.AlertDecisionApproved))
	post := propose("schedule")
	require.NotNil(t, post.Publication)
	require.NoError(t, svc.ReviewPublication(human, project, post.ID, post.Publication.Revision, "approve", "", ""))
	linked := false
	filter := models.AlertListFilter{DecisionState: models.AlertDecisionApproved, ProcessingState: models.AlertProcessingUnclaimed, ImplementationTaskLinked: &linked}
	all, err := svc.ListSummariesPage(ctx, project, filter)
	require.NoError(t, err)
	require.Len(t, all, 2)
	history, err := svc.ListExistingAutomationNotificationSummariesForRuntime(bound("schedule"), project, filter)
	require.NoError(t, err)
	require.Len(t, history, 2)
	store, err := svc.publications()
	require.NoError(t, err)
	ids, err := store.ReadyPublications(ctx, project, binding("inbox"))
	require.NoError(t, err)
	require.Equal(t, []string{post.ID}, ids)
	items, err := svc.ListFilteredSummariesForRuntime(bound("custom_approved_inbox"), project, filter)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, work.ID, items[0].ID)
}

func TestPublicationXRequiresManagedAccount(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	h := newAutomationSaveStoreHarness(t, "X approvals")
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "x", "account", "me")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination"] = target.ID
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("schedule")}})
	task := automationResourceID(t, d, "schedule", "task")
	svc := NewAlertService(h.stores.Alerts, nil)
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	t.Run("oversized draft and previously approved post", func(t *testing.T) {
		a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: strings.Repeat("x", 281)})
		require.NoError(t, err)
		require.NotEmpty(t, a.Publication.Account)
		rev := a.Publication.Revision
		require.ErrorContains(t, svc.ReviewPublication(human, project, a.ID, rev, "approve", "", ""), "280 weighted characters")
		// Simulate an approval saved before the service checked post length.
		store, err := svc.publications()
		require.NoError(t, err)
		require.NoError(t, store.ReviewPublication(human, project, a.ID, rev, "approve", "", "", "", nil))
		router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
		run := func() { require.NoError(t, svc.deliverPublications(ctx, router, project, binding("inbox"))) }
		run()
		failed, err := svc.GetByID(ctx, project, a.ID)
		require.NoError(t, err)
		require.Contains(t, failed.ProcessingError, "280 weighted characters")
		options := svc.PublicationReviewOptions(ctx, failed)
		require.True(t, options.CanRecover)
		require.Equal(t, failed.ProcessingError, options.ContentError)
		require.ErrorContains(t, svc.ReviewPublication(human, project, a.ID, rev, "retry", "", ""), "280 weighted characters")
		valid := strings.Repeat("x", 280)
		require.NoError(t, svc.ReviewPublication(human, project, a.ID, rev, "edit", valid, a.Publication.Subject))
		edited, err := svc.GetByID(ctx, project, a.ID)
		require.NoError(t, err)
		require.Equal(t, models.AlertDecisionPending, edited.DecisionState)
		require.Empty(t, edited.Publication.ApprovedBy)
		require.Equal(t, failed.Publication.Attempts, edited.Publication.Attempts)
		require.Error(t, svc.ReviewPublication(human, project, a.ID, rev, "approve", "", ""))
		run()
		require.NoError(t, svc.ReviewPublication(human, project, a.ID, edited.Publication.Revision, "approve", "", ""))
		run()
		blocked, err := svc.GetByID(ctx, project, a.ID)
		require.NoError(t, err)
		require.Contains(t, blocked.ProcessingError, "Nothing was sent")
	})
}

func TestPublicationChainedDraftDispatch(t *testing.T) {
	t.Run("Run button", func(t *testing.T) { testPublicationDraftDispatch(t, 2, false) })
	t.Run("Drag to Running", func(t *testing.T) { testPublicationDraftDispatch(t, 2, true) })
}

func TestPublicationStandaloneDraftDispatch(t *testing.T) {
	t.Run("Run button", func(t *testing.T) { testPublicationDraftDispatch(t, 0, false) })
	t.Run("Drag to Running", func(t *testing.T) { testPublicationDraftDispatch(t, 0, true) })
}

func testPublicationDraftDispatch(t *testing.T, scheduledRounds int, dragToRunning bool) {
	h := newAutomationSaveStoreHarness(t, "Publish worker")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := automationfixture.Publication()
	if scheduledRounds == 0 {
		// Remove the upstream Schedule and its edge, leaving the Approved Inbox intact.
		c.Nodes = c.Nodes[1:]
		c.Edges = c.Edges[1:]
		c.Nodes[0].Config["category"] = "backlog"
	}
	publicationTargetForTask(c, "draft").Config["destination"] = target.ID
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	svc := NewAlertService(h.stores.Alerts, nil)
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	publicationMailbox(t, h.stores.ChannelConnections, target.ConnectionID, router, mock)
	childID := automationResourceID(t, d, "draft", "task")
	draftNode := automationNodeByKey(t, d, "draft").ID
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: project, CallerTaskID: childID, AlertSvc: svc})
	var previousInvocation string
	for round := 1; round <= scheduledRounds; round++ {
		worker := NewWorkerService(nil, 1, h.stores.Projects)
		worker.SetTaskRepo(h.taskRepo)
		worker.automationRepo = h.automationRepo
		worker.llmSvc = &LLMService{taskRepo: h.taskRepo, automationRepo: h.automationRepo, taskSvc: NewTaskService(h.taskRepo, h.stores.Attachments, worker), alertSvc: svc, channelMessageRouter: router}
		_, dispatches, err := h.lifecycle.RunNow(ctx, project, d.Automation.ID)
		require.NoError(t, err)
		require.Len(t, dispatches, 2)
		var invocation string
		for range dispatches {
			leased, err := h.automationRepo.LeaseNextDispatch(ctx, "worker", time.Now().UTC(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, leased)
			env, err := h.automationRepo.GetDispatchEnvelope(ctx, leased.ID)
			require.NoError(t, err)
			require.NoError(t, h.automationRepo.MarkDispatchQueued(ctx, leased.ID, "worker"))
			claim, err := h.taskRepo.ClaimQueuedAutomationDispatch(ctx, leased.ID)
			require.NoError(t, err)
			runCtx := withPreparedAutomationExecution(WithAutomationContext(ctx, env.Context), claim.Execution.ID)
			handled, err := worker.runNativeSchedule(runCtx, claim.Task)
			require.NoError(t, err)
			if !handled {
				invocation = env.Context.Bindings[0].InvocationID
				ok, err := worker.llmSvc.activatePublishedCustomAutomationChild(withAutomationExecution(runCtx, claim.Task.ID, claim.Execution.ID), claim.Task, "upstream result")
				require.NoError(t, err)
				require.True(t, ok)
			}
			require.NoError(t, h.automationRepo.CompleteDispatch(ctx, leased.ID, claim.Execution.ID, models.ExecCompleted, ""))
		}
		require.NotEmpty(t, invocation)
		require.NotEqual(t, previousInvocation, invocation)
		previousInvocation = invocation
		require.Len(t, worker.Submitted(), 1)
		require.Equal(t, childID, (<-worker.Submitted()).ID)
		child, ok, err := h.taskRepo.ClaimTaskForDispatch(ctx, childID)
		require.NoError(t, err)
		require.True(t, ok)
		exec := models.Execution{TaskID: childID, Status: models.ExecRunning, PromptSent: child.Task.Prompt}
		require.NoError(t, h.stores.Executions.Create(ctx, &exec))
		require.Len(t, child.AutomationContext.Bindings, 1)
		binding := child.AutomationContext.Bindings[0]
		_, _, err = h.automationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: child.AutomationContext, Binding: binding,
			ActivityKey: "execution:" + exec.ID + ":run", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityRunning,
			Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: childID}, {ResourceType: "execution", ResourceID: exec.ID}},
		})
		require.NoError(t, err)
		next := withAutomationExecution(WithAutomationContext(ctx, child.AutomationContext), childID, exec.ID)
		_, err = handlers["create_notification"](next, json.RawMessage(`{"type":"publication","title":"draft","body":"Exact copy"}`))
		require.NoError(t, err)
		require.Equal(t, draftNode, binding.NodeID)
		require.Equal(t, invocation, binding.InvocationID)
		require.NotEmpty(t, binding.WorkItemID)
		drafts, err := svc.ListByProject(ctx, project, 10)
		require.NoError(t, err)
		require.Len(t, drafts, round)
		for _, draft := range drafts {
			require.Equal(t, models.AlertDecisionPending, draft.DecisionState)
			require.NotNil(t, draft.Publication)
			require.Equal(t, childID, *draft.SourceTaskID)
			require.Equal(t, d.Version.ID, draft.Publication.VersionID)
			require.Empty(t, draft.Publication.ApprovedBy)
		}
		require.Empty(t, mock.calls)
		require.NoError(t, h.stores.Executions.Complete(ctx, exec.ID, models.ExecCompleted, "ok", "", 1, 1))
		require.NoError(t, h.taskRepo.UpdateStatus(ctx, childID, models.StatusCompleted))
	}
	// A manual run needs a fresh root even when there is no parent Schedule.
	runManual := func(drag bool, round int) []models.Alert {
		t.Helper()
		worker := NewWorkerService(nil, 1, h.stores.Projects)
		worker.SetTaskRepo(h.taskRepo)
		tasks := NewTaskService(h.taskRepo, h.stores.Attachments, worker)
		var manual *persistence.TaskDispatchClaim
		var ok bool
		execID := ""
		if drag {
			move := persistence.ActiveLaneTaskMove{ID: childID, ExpectedCategory: models.CategoryActive, ExpectedStatus: models.StatusCompleted}
			require.NoError(t, tasks.MoveTasksToActiveLane(ctx, project, []persistence.ActiveLaneTaskMove{move}, models.StatusRunning))
			execID = worker.reserved[childID]
			require.NotEmpty(t, execID)
			manual, ok, err = h.taskRepo.ClaimReservedTaskForDispatch(ctx, childID, execID)
		} else {
			require.NoError(t, tasks.RunTask(ctx, childID))
			manual, ok, err = h.taskRepo.ClaimTaskForDispatch(ctx, childID)
		}
		require.Len(t, worker.Submitted(), 1)
		require.NoError(t, err)
		require.True(t, ok)
		ac := manual.AutomationContext
		require.Len(t, ac.Bindings, 1)
		binding := ac.Bindings[0]
		require.Equal(t, draftNode, binding.NodeID)
		require.Equal(t, d.Version.ID, binding.VersionID)
		require.Empty(t, binding.InvocationID)
		require.Empty(t, binding.WorkItemID)
		if !drag {
			exec := models.Execution{TaskID: childID, Status: models.ExecRunning, PromptSent: manual.Task.Prompt}
			require.NoError(t, h.stores.Executions.Create(ctx, &exec))
			execID = exec.ID
		}
		key := "execution:" + execID
		item, _, err := h.automationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: ac, Binding: binding, ActivityKey: key + ":run", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityRunning,
			Resources:   []models.AutomationActivityResource{{ResourceType: "task", ResourceID: childID}, {ResourceType: "execution", ResourceID: execID}},
			WorkItemKey: key + ":root", WorkItemKind: "task_execution", WorkItemTitle: manual.Task.Title,
			EventKey: key + ":entered", ToNodeID: draftNode, Transition: models.AutomationTransitionEntered,
		})
		require.NoError(t, err)
		require.NotNil(t, item)
		ac.Bindings[0].WorkItemID = item.ID
		next := withAutomationExecution(WithAutomationContext(ctx, ac), childID, execID)
		_, err = handlers["create_notification"](next, json.RawMessage(`{"type":"publication","title":"Manual draft","body":"New copy"}`))
		require.NoError(t, err)
		drafts, err := svc.ListByProject(ctx, project, 10)
		require.NoError(t, err)
		require.Len(t, drafts, round)
		require.NoError(t, h.stores.Executions.Complete(ctx, execID, models.ExecCompleted, "ok", "", 1, 1))
		require.NoError(t, h.taskRepo.UpdateStatus(ctx, childID, models.StatusCompleted))
		return drafts
	}
	if scheduledRounds == 0 {
		runManual(false, 1)
		runManual(dragToRunning, 2)
	}
	prior, err := svc.ListByProject(ctx, project, 10)
	require.NoError(t, err)
	require.Len(t, prior, 2)
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	require.NoError(t, svc.ReviewPublication(human, project, prior[0].ID, prior[0].Publication.Revision, "approve", "", ""))
	drafts := runManual(dragToRunning, 3)
	for _, draft := range drafts {
		require.NotNil(t, draft.Publication)
		switch draft.ID {
		case prior[0].ID:
			require.Equal(t, models.AlertDecisionApproved, draft.DecisionState)
		case prior[1].ID:
			require.Equal(t, models.AlertDecisionPending, draft.DecisionState)
		default:
			require.Equal(t, "New copy", draft.Body)
			require.Equal(t, models.AlertDecisionPending, draft.DecisionState)
			require.Empty(t, draft.Publication.ApprovedBy)
		}
	}
	require.Empty(t, mock.calls)
}

func TestPublicationDispatchWithBusyModel(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Publish worker")
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()
	project := h.project.ID
	target := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org")[0]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	publicationTargetForTask(c, "schedule").Config["destination"] = target.ID
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
	require.NoError(t, err)
	d := saved.Definition
	agent := models.LLMConfig{Name: "Busy", Provider: models.ProviderTest, Model: "test", IsDefault: true, MaxWorkers: 1}
	require.NoError(t, h.stores.LLMConfigs.Create(ctx, &agent))
	llm := NewLLMService(h.stores.LLMConfigs, h.stores.Executions, h.taskRepo, h.stores.Projects, h.scheduleRepo, h.stores.Attachments)
	worker := NewWorkerService(llm, 1, h.stores.Projects)
	worker.SetLLMConfigRepo(h.stores.LLMConfigs)
	worker.SetExecutionRepo(h.stores.Executions)
	worker.SetAutomationRepo(h.automationRepo)
	worker.SetTaskRepo(h.taskRepo)

	svc := NewAlertService(h.stores.Alerts, nil)
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	publicationMailbox(t, h.stores.ChannelConnections, target.ConnectionID, router, mock)
	llm.SetAlertService(svc)
	llm.SetChannelMessageRouter(router)
	llm.SetAutomationRepo(h.automationRepo)
	llm.taskSvc = NewTaskService(h.taskRepo, h.stores.Attachments, worker)
	src := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, "schedule").ID}}})
	taskID := automationResourceID(t, d, "schedule", "task")
	proposal, err := svc.CreateActionable(src, &models.Alert{ProjectID: project, SourceTaskID: &taskID, Title: "Reviewed", Body: "Approved message"})
	require.NoError(t, err)
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	require.NoError(t, svc.ReviewPublication(human, project, proposal.ID, proposal.Publication.Revision, "approve", "", ""))
	require.Empty(t, mock.calls)
	worker.Start(ctx)
	defer worker.Stop()
	require.True(t, worker.TryAcquireModelSlot(agent.ID))
	defer worker.ReleaseModelSlot(agent.ID)
	require.Equal(t, agent.ID, worker.resolveAgentConfigID(ctx, models.Task{ProjectID: project}))

	id := automationResourceID(t, d, "inbox", "task")
	schedules, err := h.scheduleRepo.ListByTask(ctx, id)
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	sc := schedules[0]
	now := sc.NextRun.Add(time.Second)
	_, dispatch, err := h.automationRepo.ClaimScheduledOccurrence(ctx, sc, now, sc.ComputeNextRun(now))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	// Block both pools, then free only worker capacity.
	require.True(t, worker.tryAcquireWorkerSlots(project, "", true))
	ok, err := NewAutomationDispatcher(h.automationRepo, h.taskRepo, worker).DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, worker.QueueSize())
	worker.ReleaseWorkerSlots(project, "")
	worker.DispatchNext()

	require.Eventually(t, func() bool {
		receipt, err := svc.GetByID(ctx, project, proposal.ID)
		return err == nil && receipt != nil && receipt.ProcessingState == models.AlertProcessingCompleted && worker.TotalRunning() == 0
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, 1, worker.ModelRunning(agent.ID))
	mock.mu.Lock()
	defer mock.mu.Unlock()
	require.Equal(t, []string{"team@example.org|Reviewed|Approved message"}, mock.calls)
}

func TestPublicationInboxScheduleEdit(t *testing.T) {
	t.Run("fixed", func(t *testing.T) { testPublicationInboxScheduleEdit(t, false) })
	t.Run("matching", func(t *testing.T) { testPublicationInboxScheduleEdit(t, true) })
}

func testPublicationInboxScheduleEdit(t *testing.T, matching bool) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	h := newAutomationSaveStoreHarness(t, "Publish edit")
	project := h.project.ID
	destinations := teststores.PermitOutbound(t, h.stores, project, "email", "email", "team@example.org", "other@example.org")
	target, other := destinations[0], destinations[1]
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	c := scheduledPublication()
	publish, _ := findDraftNode(c, "publish")
	publish.Config["destination"] = target.ID
	if matching {
		publish.Config["destination_mode"] = "matching"
		publish.Config["destination"] = ""
	}
	req := AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c}
	save := func() *models.AutomationDefinition {
		saved, err := h.compiler.Save(ctx, req)
		require.NoError(t, err)
		req.AutomationID = saved.Definition.Automation.ID
		return saved.Definition
	}
	d := save()
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	src := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("schedule")}})
	task := automationResourceID(t, d, "schedule", "task")
	svc := NewAlertService(h.stores.Alerts, nil)
	draft := func(body string) *models.Alert {
		a, err := svc.CreateActionable(src, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Test", Body: body,
			Metadata: map[string]any{"connection_id": target.ConnectionID, "platform": target.Platform, "target_kind": target.TargetKind, "target_id": target.TargetID, "thread_id": ""}})
		require.NoError(t, err)
		return a
	}
	get := func(a *models.Alert) *models.Alert {
		v, err := svc.GetByID(ctx, project, a.ID)
		require.NoError(t, err)
		return v
	}
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	approve := func(a *models.Alert) error {
		return svc.ReviewPublication(human, project, a.ID, a.Publication.Revision, "approve", "", "")
	}
	approved, pending := draft("queued"), draft("pending")
	require.NoError(t, approve(approved))
	old := binding("inbox")
	if matching {
		// The graph builder omits the empty fixed destination from imported YAML.
		delete(publish.Config, "destination")
	}
	inbox, _ := findDraftNode(c, "inbox")
	inbox.Config["repeat_type"], inbox.Config["repeat_interval"], inbox.Config["run_at"] = "minutes", 10, "13:00"
	d = save()
	require.Equal(t, models.AlertDecisionApproved, get(approved).DecisionState)
	require.Equal(t, models.AlertDecisionPending, get(pending).DecisionState)
	require.NoError(t, h.lifecycle.Pause(ctx, project, d.Automation.ID))
	inbox.Config["repeat_interval"] = 5
	d = save()
	require.NoError(t, h.lifecycle.Resume(ctx, project, d.Automation.ID))
	require.Error(t, approve(pending))
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	mock := &publicationMock{}
	publicationMailbox(t, h.stores.ChannelConnections, target.ConnectionID, router, mock)
	require.NoError(t, svc.deliverPublications(ctx, router, project, old))
	require.Empty(t, mock.calls)
	for range 2 {
		require.NoError(t, svc.deliverPublications(ctx, router, project, binding("inbox")))
	}
	require.Equal(t, []string{"team@example.org|Test|queued"}, mock.calls)
	require.NoError(t, approve(get(pending)))
	publish.Config["destination_mode"] = "fixed"
	publish.Config["destination"] = other.ID
	d = save()
	require.Equal(t, models.AlertDecisionDismissed, get(pending).DecisionState)
	require.NoError(t, svc.deliverPublications(ctx, router, project, binding("inbox")))
	require.Len(t, mock.calls, 1)
}

func TestPublicationSchedulePauseResume(t *testing.T) {
	for _, mode := range []string{"manual", "scheduled"} {
		t.Run(mode, func(t *testing.T) {
			ctx := testOrgContext(t)
			h := newAutomationSaveStoreHarness(t, "Resume publication")
			project := h.project.ID
			c := scheduledPublication()
			publish, _ := findDraftNode(c, "publish")
			publish.Config["destination_mode"] = "matching"
			saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: c})
			require.NoError(t, err)
			id := saved.Definition.Automation.ID
			draft := automationResourceID(t, saved.Definition, "schedule", "task")
			inbox := automationResourceID(t, saved.Definition, "inbox", "task")
			check := func(taskID string, enabled bool) models.Schedule {
				t.Helper()
				task, err := h.taskRepo.GetByID(ctx, taskID)
				require.NoError(t, err)
				require.Equal(t, models.CategoryScheduled, task.Category)
				require.Equal(t, models.StatusPending, task.Status)
				schedules, err := h.scheduleRepo.ListByTask(ctx, taskID)
				require.NoError(t, err)
				require.Len(t, schedules, 1)
				require.Equal(t, enabled, schedules[0].Enabled)
				return schedules[0]
			}
			before := check(draft, true)
			require.NoError(t, h.lifecycle.Pause(ctx, project, id))
			check(inbox, false)
			check(draft, false)
			if mode == "manual" {
				// Older versions moved pending trigger tasks to Backlog on pause.
				require.NoError(t, h.taskRepo.UpdateCategory(ctx, draft, models.CategoryBacklog))
			}
			require.NoError(t, h.lifecycle.Resume(ctx, project, id))
			check(inbox, true)
			after := check(draft, true)
			require.Equal(t, before.NextRun, after.NextRun)
			if mode == "manual" {
				_, dispatches, err := h.lifecycle.RunNow(ctx, project, id)
				require.NoError(t, err)
				require.Len(t, dispatches, 2)
			} else {
				due := *after.NextRun
				_, dispatch, err := h.automationRepo.ClaimScheduledOccurrence(ctx, after, due, after.ComputeNextRun(due))
				require.NoError(t, err)
				require.NotNil(t, dispatch)
			}
		})
	}
}
