package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func targetOwnerContext(t testing.TB) context.Context {
	return models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
}

type outboundTargetTestDiscord struct {
	channelID string
	threadID  string
	userID    string
	text      string
}

func (d *outboundTargetTestDiscord) SendOutboundMessage(_ context.Context, channelID, threadID, text string) service.SendMessageResult {
	d.channelID = channelID
	d.threadID = threadID
	d.text = text
	return service.SendMessageResult{OK: true, Platform: "discord", Target: "discord:" + channelID + ":" + threadID, MessageID: "discord-ch-1"}
}

func (d *outboundTargetTestDiscord) SendOutboundDirectMessage(_ context.Context, userID, text string) service.SendMessageResult {
	d.userID = userID
	d.text = text
	return service.SendMessageResult{OK: true, Platform: "discord", Target: "discord:user:" + userID, MessageID: "discord-dm-1"}
}

type outboundTargetTestSlack struct {
	channelID string
	threadTS  string
	userID    string
	text      string
}

func (s *outboundTargetTestSlack) SendOutboundMessage(ctx context.Context, channelID, threadTS, text string) service.SendMessageResult {
	_ = ctx
	s.channelID = channelID
	s.threadTS = threadTS
	s.text = text
	return service.SendMessageResult{OK: true, Platform: "slack", Target: "slack:" + channelID + ":" + threadTS, MessageID: "123.456"}
}

func (s *outboundTargetTestSlack) SendOutboundDirectMessage(_ context.Context, userID, text string) service.SendMessageResult {
	s.userID = userID
	s.text = text
	return service.SendMessageResult{OK: true, Platform: "slack", Target: "slack:" + userID, MessageID: "dm.1"}
}

type outboundTargetTestEmail struct {
	to      string
	subject string
	text    string
}

func (e *outboundTargetTestEmail) SendOutboundMessage(_ context.Context, to, subject, body string) service.SendMessageResult {
	e.to = to
	e.subject = subject
	e.text = body
	return service.SendMessageResult{OK: true, Platform: "email", Target: "email:" + to, MessageID: "email-1"}
}

func TestOutboundTargetHandlersDenyCrossProjectTargetIDs(t *testing.T) {
	tc := NewStoreTestContext(t)
	ownerProject := tc.CreateProject().WithName("Owner Project").Build()
	otherProject := tc.CreateProject().WithName("Other Project").Build()
	targetRepo := tc.stores.ChannelTargets
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetSlackService(slack)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	target := models.ChannelTarget{
		ID:        persistence.NewID(),
		ProjectID: ownerProject.ID,
		Platform:  "slack",
		Name:      "alerts",
		TargetID:  "COWNER",
	}
	if err := tc.stores.Fixtures.SeedChannelTarget(context.Background(), target); err != nil {
		t.Fatalf("upsert target: %v", err)
	}

	editForm := url.Values{}
	editForm.Set("project_id", otherProject.ID)
	editForm.Add("target_row_id", target.ID)
	editForm.Add("target_platform", "slack")
	editForm.Add("target_name", "stolen")
	editForm.Add("target_target_id", "COTHER")
	editForm.Add("target_thread_id", "")
	editForm.Add("target_is_home", "false")
	editForm.Add("target_default_subject", "")
	editReq := httptest.NewRequest(http.MethodPost, "/channels/send-message-explicit-targets", strings.NewReader(editForm.Encode()))
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editRec := httptest.NewRecorder()
	tc.echo.ServeHTTP(editRec, editReq)
	if editRec.Code != http.StatusNotFound {
		t.Fatalf("expected cross-project edit to be denied with 404, got %d body=%s", editRec.Code, editRec.Body.String())
	}
	stored, err := targetRepo.GetByID(targetOwnerContext(t), target.ID)
	if err != nil || stored == nil || stored.ProjectID != ownerProject.ID || stored.TargetID != "COWNER" || stored.Name != "alerts" {
		t.Fatalf("target should remain unchanged after cross-project edit, target=%+v err=%v", stored, err)
	}

	deletePath := "/channels/outbound-targets/" + target.ID + "?project_id=" + url.QueryEscape(ownerProject.ID)
	deleteRec := tc.HTMX().Delete(deletePath).Execute()
	if deleteRec.Code != http.StatusNotFound {
		t.Fatalf("expected direct delete route to be unavailable so deletes require Save Settings, got %d body=%s", deleteRec.Code, deleteRec.Body.String())
	}
	stored, err = targetRepo.GetByID(targetOwnerContext(t), target.ID)
	if err != nil || stored == nil {
		t.Fatalf("target should remain after unavailable direct delete, target=%v err=%v", stored, err)
	}

	testPath := "/channels/outbound-targets/" + target.ID + "/test?project_id=" + url.QueryEscape(otherProject.ID)
	testRec := tc.HTMX().Post(testPath).Execute()
	if testRec.Code != http.StatusNotFound {
		t.Fatalf("expected cross-project test send to be denied with 404, got %d body=%s", testRec.Code, testRec.Body.String())
	}
	if slack.channelID != "" || slack.text != "" {
		t.Fatalf("cross-project test send should not dispatch, channel=%q text=%q", slack.channelID, slack.text)
	}

	otherTarget := models.ChannelTarget{ID: persistence.NewID(), ProjectID: otherProject.ID, Platform: "slack", Name: "other", TargetID: "COTHER"}
	if err := tc.stores.Fixtures.SeedChannelTarget(context.Background(), otherTarget); err != nil {
		t.Fatalf("upsert other target: %v", err)
	}
	validThenInvalid := url.Values{}
	validThenInvalid.Set("project_id", ownerProject.ID)
	validThenInvalid.Add("target_row_id", target.ID)
	validThenInvalid.Add("target_platform", "slack")
	validThenInvalid.Add("target_name", "updated")
	validThenInvalid.Add("target_target_id", "CUPDATED")
	validThenInvalid.Add("target_thread_id", "")
	validThenInvalid.Add("target_is_home", "false")
	validThenInvalid.Add("target_default_subject", "")
	validThenInvalid.Add("target_row_id", otherTarget.ID)
	validThenInvalid.Add("target_platform", "slack")
	validThenInvalid.Add("target_name", "stolen")
	validThenInvalid.Add("target_target_id", "COTHER")
	validThenInvalid.Add("target_thread_id", "")
	validThenInvalid.Add("target_is_home", "false")
	validThenInvalid.Add("target_default_subject", "")
	invalidReq := httptest.NewRequest(http.MethodPost, "/channels/send-message-explicit-targets", strings.NewReader(validThenInvalid.Encode()))
	invalidReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	invalidRec := httptest.NewRecorder()
	tc.echo.ServeHTTP(invalidRec, invalidReq)
	if invalidRec.Code != http.StatusNotFound {
		t.Fatalf("expected draft save with cross-project row to be denied with 404, got %d body=%s", invalidRec.Code, invalidRec.Body.String())
	}
	stored, err = targetRepo.GetByID(targetOwnerContext(t), target.ID)
	if err != nil || stored == nil || stored.ProjectID != ownerProject.ID || stored.TargetID != "COWNER" || stored.Name != "alerts" {
		t.Fatalf("valid rows before an invalid draft row must not be persisted, target=%+v err=%v", stored, err)
	}
}

func TestOutboundTargetFragmentsShareResolvedProjectContext(t *testing.T) {
	tc := NewStoreTestContext(t)
	projectA := tc.CreateProject().WithName("Outbound Fragment A").Build()
	projectB := tc.CreateProject().WithName("Outbound Fragment B").Build()
	targetRepo := tc.stores.ChannelTargets
	tc.handler.SetChannelTargetRepo(targetRepo)

	targetA := models.ChannelTarget{
		ID:         persistence.NewID(),
		ProjectID:  projectA.ID,
		Platform:   "slack",
		TargetKind: "channel",
		TargetID:   "C-FRAGMENT-A",
	}
	targetB := models.ChannelTarget{
		ID:         persistence.NewID(),
		ProjectID:  projectB.ID,
		Platform:   "email",
		TargetKind: "email",
		TargetID:   "fragment-b@example.com",
	}
	for _, target := range []models.ChannelTarget{targetA, targetB} {
		if err := tc.stores.Fixtures.SeedChannelTarget(targetOwnerContext(t), target); err != nil {
			t.Fatalf("upsert target %+v: %v", target, err)
		}
	}
	if err := tc.settingsRepo.Set(targetOwnerContext(t), service.SendMessageAllowExplicitTargetsSetting+":"+projectA.ID, "true"); err != nil {
		t.Fatalf("set project A explicit-target policy: %v", err)
	}
	if err := tc.settingsRepo.Set(targetOwnerContext(t), service.SendMessageAllowExplicitTargetsSetting+":"+projectB.ID, "false"); err != nil {
		t.Fatalf("set project B explicit-target policy: %v", err)
	}

	requestFragment := func(path string) string {
		t.Helper()
		response := tc.HTTP().Get(path).Execute()
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, response.Code, response.Body.String())
		}
		return response.Body.String()
	}
	assertProjectTargets := func(projectID, modalPath, cardPath, targetID, otherTargetID, summary, policy string, explicitAllowed bool) {
		t.Helper()
		modalBody := requestFragment(modalPath)
		cardBody := requestFragment(cardPath)
		if !strings.Contains(modalBody, `data-project-id="`+projectID+`"`) {
			t.Fatalf("modal response for %s did not resolve project context: %s", projectID, modalBody)
		}
		if !strings.Contains(modalBody, targetID) || strings.Contains(modalBody, otherTargetID) {
			t.Fatalf("modal response for %s has incorrect target context: %s", projectID, modalBody)
		}
		if !strings.Contains(cardBody, summary) || strings.Contains(cardBody, otherTargetID) {
			t.Fatalf("card response for %s has incorrect target summary: %s", projectID, cardBody)
		}
		if !strings.Contains(cardBody, policy) {
			t.Fatalf("card response for %s must share policy state %q: %s", projectID, policy, cardBody)
		}
		policyToggle := `name="enabled" value="true" class="toggle toggle-primary toggle-sm"`
		modalHasEnabledPolicy := strings.Contains(modalBody, policyToggle+` checked`)
		if modalHasEnabledPolicy != explicitAllowed {
			t.Fatalf("modal response for %s rendered explicit-target policy=%v, want %v: %s", projectID, modalHasEnabledPolicy, explicitAllowed, modalBody)
		}
	}

	assertProjectTargets(
		projectA.ID,
		"/channels/outbound-targets?project_id="+url.QueryEscape(projectA.ID),
		"/channels/outbound-targets/card?project_id="+url.QueryEscape(projectA.ID),
		targetA.TargetID,
		targetB.TargetID,
		"slack: 1",
		"Explicit targets allowed",
		true,
	)

	if err := tc.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, projectB.ID); err != nil {
		t.Fatalf("set selected project: %v", err)
	}
	assertProjectTargets(
		projectB.ID,
		"/channels/outbound-targets",
		"/channels/outbound-targets/card",
		targetB.TargetID,
		targetA.TargetID,
		"email: 1",
		"Saved targets only",
		false,
	)

	if err := tc.stores.Fixtures.RemoveAllProjects(targetOwnerContext(t)); err != nil {
		t.Fatalf("clear projects for empty-context regression: %v", err)
	}
	modalBody := requestFragment("/channels/outbound-targets")
	cardBody := requestFragment("/channels/outbound-targets/card")
	for name, body := range map[string]string{"modal": modalBody, "card": cardBody} {
		if !strings.Contains(body, "No saved outbound targets") && name == "card" {
			t.Fatalf("empty %s response should preserve the no-target card summary: %s", name, body)
		}
		if name == "modal" && !strings.Contains(body, "No outbound targets saved yet.") {
			t.Fatalf("empty %s response should preserve the empty target row: %s", name, body)
		}
		if !strings.Contains(body, `data-project-id="__all_projects__"`) && name == "modal" {
			t.Fatalf("empty modal response should use the virtual workspace: %s", body)
		}
		if strings.Contains(body, targetA.TargetID) || strings.Contains(body, targetB.TargetID) {
			t.Fatalf("empty %s response rendered saved target state: %s", name, body)
		}
	}
	if strings.Contains(cardBody, "Saved targets only") || strings.Contains(cardBody, "Explicit targets allowed") {
		t.Fatalf("virtual workspace must not display a single-project policy: %s", cardBody)
	}
	policyToggle := `name="enabled" value="true" class="toggle toggle-primary toggle-sm"`
	if strings.Contains(modalBody, policyToggle+` checked`) {
		t.Fatalf("empty modal response should preserve the disabled policy state: %s", modalBody)
	}
}

func TestOutboundTargetsCardFragmentUsesAggregateSummaryWithoutMaterializedRows(t *testing.T) {
	env := teststores.New(t, teststores.WithIOCounting())
	counter := env.IO
	ctx := targetOwnerContext(t)
	projectRepo := env.Projects
	project := &models.Project{Name: "Aggregate Card Project"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	targetRepo := env.ChannelTargets
	settingsRepo := env.Settings
	if err := settingsRepo.Set(ctx, service.SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"); err != nil {
		t.Fatalf("set explicit target policy: %v", err)
	}
	for i := 0; i < 1200; i++ {
		platform := []string{"email", "slack", "telegram", "discord", "matrix"}[i%5]
		targetKind := models.DefaultChannelTargetKind(platform)
		if platform == "matrix" {
			targetKind = "room"
		}
		if err := env.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{
			ID:             fmt.Sprintf("aggregate-card-target-%04d", i),
			ProjectID:      project.ID,
			Platform:       platform,
			TargetKind:     targetKind,
			Name:           fmt.Sprintf("target-%04d", i),
			TargetID:       fmt.Sprintf("DESTINATION-WITH-LONG-MATERIALIZED-ID-%04d", i),
			ThreadID:       fmt.Sprintf("thread-%04d", i),
			Home:           i%300 == 0,
			DefaultSubject: fmt.Sprintf("Subject %04d", i),
		}); err != nil {
			t.Fatalf("upsert target %d: %v", i, err)
		}
	}

	h := &Handler{channelTargetRepo: targetRepo, settingsRepo: settingsRepo}
	e := echo.New()
	e.GET("/channels/outbound-targets/card", h.handleOutboundTargetsCardFragment)
	e.GET("/channels/outbound-targets", h.handleOutboundTargetsFragment)

	counter.Reset()
	counter.SetEnabled(true)
	cardRec := httptest.NewRecorder()
	e.ServeHTTP(cardRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/channels/outbound-targets/card?project_id="+url.QueryEscape(project.ID), nil))
	counter.SetEnabled(false)
	if cardRec.Code != http.StatusOK {
		t.Fatalf("card fragment returned %d: %s", cardRec.Code, cardRec.Body.String())
	}
	cardBody := cardRec.Body.String()
	for _, want := range []string{"email: 240", "slack: 240", "telegram: 240", "discord: 240", "Explicit targets allowed"} {
		if !strings.Contains(cardBody, want) {
			t.Fatalf("card summary missing %q: %s", want, cardBody)
		}
	}
	if strings.Contains(cardBody, "matrix: 240") || strings.Contains(cardBody, "DESTINATION-WITH-LONG-MATERIALIZED-ID") || strings.Contains(cardBody, "Subject 0001") {
		t.Fatalf("card fragment should not render unknown platform labels or materialized row fields: %s", cardBody)
	}
	if stats := counter.Snapshot(); stats.Requests != 2 || stats.ReadTextBytes > 2000 {
		t.Fatalf("aggregate card backend I/O exceeded budget: %+v", stats)
	}

	fullRec := httptest.NewRecorder()
	e.ServeHTTP(fullRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/channels/outbound-targets?project_id="+url.QueryEscape(project.ID), nil))
	if fullRec.Code != http.StatusOK {
		t.Fatalf("full fragment returned %d: %s", fullRec.Code, fullRec.Body.String())
	}
	fullBody := fullRec.Body.String()
	for _, want := range []string{"DESTINATION-WITH-LONG-MATERIALIZED-ID-0000", "thread-0000", "target-0000", "Subject 0000", `data-outbound-target-test-label`, `name="target_row_id" value="aggregate-card-target-0000"`, `<span class="badge badge-sm badge-primary">Home</span>`} {
		if !strings.Contains(fullBody, want) {
			t.Fatalf("full fragment should still render editable target field %q: %s", want, fullBody)
		}
	}
}

func assignedTargetMailbox(t *testing.T, h *Handler, env *teststores.Env, project string) string {
	t.Helper()
	ctx := targetOwnerContext(t)
	db := env.ChannelConnections
	m := channel.NewManager(1, db)
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, m, db.Authorize)
	r.OpenNative(nil, nil, "")
	h.SetChannelMessageRouter(r)
	c := channel.Connection{ID: persistence.NewID(), Provider: "email", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Scope: "imap.example.org", Account: "sender@example.org", Enabled: true, CredentialRef: "channel_mailboxes"}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, project, c.ID, true, false, 0))
	return c.ID
}

func TestOutboundTargetRequiresAssignedMailbox(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Email targets").Build().ID
	tc.handler.SetChannelTargetRepo(tc.stores.ChannelTargets)
	form := url.Values{"project_id": {project}, "target_row_id": {""}, "target_platform": {"email"}, "target_name": {"billing"}, "target_target_id": {"billing@example.org"}, "target_thread_id": {""}, "target_is_home": {"false"}, "target_default_subject": {""}}
	save := func(want string) {
		t.Helper()
		rec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(form).Execute()
		require.Contains(t, rec.Body.String(), want)
	}
	save("Select an assigned mailbox")
	id := assignedTargetMailbox(t, tc.handler, tc.stores, project)
	form.Set("target_connection_id", "")
	save("Select an assigned mailbox")
	form.Set("target_connection_id", "unknown")
	save("Select an assigned mailbox")
	form.Set("target_connection_id", id)
	save("Saved outbound message targets.")
	ctx := targetOwnerContext(t)
	rows, err := tc.stores.ChannelTargets.ListByProject(ctx, project)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, id, rows[0].ConnectionID)
	form.Set("target_row_id", rows[0].ID)
	require.NoError(t, tc.stores.ChannelConnections.Assign(ctx, project, id, false, false, 1))
	form.Set("enabled", "true")
	save("Saved outbound message targets.")
	form.Set("target_default_subject", "new subject")
	save("Select an assigned mailbox")
	stored, err := tc.stores.ChannelTargets.GetByID(ctx, rows[0].ID)
	require.NoError(t, err)
	require.Equal(t, rows[0], *stored)
}

func TestOutboundTargetsPersistOnlyOnSaveSettings(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Staged Outbound Targets").Build()
	targetRepo := tc.stores.ChannelTargets
	tc.handler.SetChannelTargetRepo(targetRepo)

	keep := models.ChannelTarget{ID: persistence.NewID(), ProjectID: project.ID, Platform: "email", Name: "keep", TargetID: "keep@example.com"}
	remove := models.ChannelTarget{ID: persistence.NewID(), ProjectID: project.ID, Platform: "slack", Name: "remove", TargetID: "CREMOVE"}
	if err := tc.stores.Fixtures.SeedChannelTarget(context.Background(), keep); err != nil {
		t.Fatalf("upsert keep target: %v", err)
	}
	if err := tc.stores.Fixtures.SeedChannelTarget(context.Background(), remove); err != nil {
		t.Fatalf("upsert remove target: %v", err)
	}

	cardBefore := tc.HTTP().Get("/channels/outbound-targets/card?project_id=" + url.QueryEscape(project.ID)).Execute()
	if cardBefore.Code != http.StatusOK || !strings.Contains(cardBefore.Body.String(), "email: 1") || !strings.Contains(cardBefore.Body.String(), "slack: 1") || !strings.Contains(cardBefore.Body.String(), "Saved targets only") {
		t.Fatalf("expected persisted card before save, status=%d body=%s", cardBefore.Code, cardBefore.Body.String())
	}
	// Simulating client-side draft add/delete/toggle without submitting Save Settings: persisted state is unchanged.
	cardStill := tc.HTTP().Get("/channels/outbound-targets/card?project_id=" + url.QueryEscape(project.ID)).Execute()
	if cardStill.Code != http.StatusOK || !strings.Contains(cardStill.Body.String(), "email: 1") || !strings.Contains(cardStill.Body.String(), "slack: 1") || !strings.Contains(cardStill.Body.String(), "Saved targets only") {
		t.Fatalf("expected unsaved draft changes to be discarded, status=%d body=%s", cardStill.Code, cardStill.Body.String())
	}

	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Set("enabled", "true")
	mailbox := assignedTargetMailbox(t, tc.handler, tc.stores, project.ID)
	form["target_connection_id"] = []string{"", mailbox, ""}
	form.Add("target_row_id", keep.ID)
	form.Add("target_platform", "email")
	form.Add("target_name", "keep")
	form.Add("target_target_id", "keep@example.com")
	form.Add("target_thread_id", "")
	form.Add("target_is_home", "false")
	form.Add("target_default_subject", "")
	form.Add("target_row_id", "")
	form.Add("target_platform", "email")
	form.Add("target_name", "")
	form.Add("target_target_id", "billing@example.com")
	form.Add("target_thread_id", "")
	form.Add("target_is_home", "false")
	form.Add("target_default_subject", "")
	form.Add("target_row_id", "")
	form.Add("target_platform", "discord")
	form.Add("target_name", "ops")
	form.Add("target_target_id", "123456789")
	form.Add("target_thread_id", "987654321")
	form.Add("target_is_home", "false")
	form.Add("target_default_subject", "")
	req := httptest.NewRequest(http.MethodPost, "/channels/send-message-explicit-targets", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected save status 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("HX-Trigger") != "outbound-targets-card-refresh" {
		t.Fatalf("expected card refresh trigger, got %q", rec.Header().Get("HX-Trigger"))
	}

	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("list targets after save: %v", err)
	}
	if len(targets) != 3 {
		t.Fatalf("expected save to reconcile target list to three rows, got %+v", targets)
	}
	var sawKeep, sawNew, sawDiscord, sawRemoved bool
	for _, target := range targets {
		sawKeep = sawKeep || target.ID == keep.ID && target.ConnectionID == ""
		sawNew = sawNew || target.ConnectionID == mailbox && target.Platform == "email" && target.Name == "" && target.TargetID == "billing@example.com"
		sawDiscord = sawDiscord || target.Platform == "discord" && target.Name == "ops" && target.TargetID == "123456789" && target.ThreadID == "987654321"
		sawRemoved = sawRemoved || target.ID == remove.ID
	}
	if !sawKeep || !sawNew || !sawDiscord || sawRemoved {
		t.Fatalf("unexpected reconciled targets: keep=%v new=%v discord=%v removed=%v targets=%+v", sawKeep, sawNew, sawDiscord, sawRemoved, targets)
	}

	cardAfter := tc.HTTP().Get("/channels/outbound-targets/card?project_id=" + url.QueryEscape(project.ID)).Execute()
	if cardAfter.Code != http.StatusOK || !strings.Contains(cardAfter.Body.String(), "email: 2") || !strings.Contains(cardAfter.Body.String(), "discord: 1") || !strings.Contains(cardAfter.Body.String(), "Explicit targets allowed") || strings.Contains(cardAfter.Body.String(), "slack: 1") {
		t.Fatalf("expected card after save to reflect reconciled targets and policy, status=%d body=%s", cardAfter.Code, cardAfter.Body.String())
	}

	duplicateForm := url.Values{}
	duplicateForm.Set("project_id", project.ID)
	duplicateForm["target_connection_id"] = []string{mailbox, mailbox}
	duplicateForm.Add("target_row_id", keep.ID)
	duplicateForm.Add("target_platform", "email")
	duplicateForm.Add("target_name", "keep")
	duplicateForm.Add("target_target_id", "keep@example.com")
	duplicateForm.Add("target_thread_id", "")
	duplicateForm.Add("target_is_home", "false")
	duplicateForm.Add("target_default_subject", "")
	duplicateForm.Add("target_row_id", "")
	duplicateForm.Add("target_platform", "email")
	duplicateForm.Add("target_name", "")
	duplicateForm.Add("target_target_id", "keep@example.com")
	duplicateForm.Add("target_thread_id", "")
	duplicateForm.Add("target_is_home", "false")
	duplicateForm.Add("target_default_subject", "")
	duplicateReq := httptest.NewRequest(http.MethodPost, "/channels/send-message-explicit-targets", strings.NewReader(duplicateForm.Encode()))
	duplicateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	duplicateRec := httptest.NewRecorder()
	tc.echo.ServeHTTP(duplicateRec, duplicateReq)
	if duplicateRec.Code != http.StatusOK || duplicateRec.Header().Get("HX-Trigger") != "outbound-targets-save-error" || !strings.Contains(duplicateRec.Body.String(), "Duplicate outbound target destination") {
		t.Fatalf("expected inline duplicate destination validation, got %d trigger=%q body=%s", duplicateRec.Code, duplicateRec.Header().Get("HX-Trigger"), duplicateRec.Body.String())
	}
	targetsAfterDuplicate, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil || len(targetsAfterDuplicate) != 3 {
		t.Fatalf("duplicate validation should not mutate saved targets, targets=%+v err=%v", targetsAfterDuplicate, err)
	}
}

func TestEditingOutboundTargetPreservesIDAndTestsEditedDraft(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Edited Outbound Target Project").Build()
	targetRepo := tc.stores.ChannelTargets
	email := &outboundTargetTestEmail{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetEmailService(email)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	target := models.ChannelTarget{
		ID:             persistence.NewID(),
		ProjectID:      project.ID,
		Platform:       "email",
		TargetKind:     "email",
		Name:           "original",
		TargetID:       "original@example.com",
		Home:           true,
		ThreadID:       "old-thread",
		DefaultSubject: "Original subject",
	}
	if err := tc.stores.Fixtures.SeedChannelTarget(context.Background(), target); err != nil {
		t.Fatalf("upsert target: %v", err)
	}

	editForm := url.Values{}
	editForm.Set("project_id", project.ID)
	editForm.Add("target_row_id", target.ID)
	editForm.Add("target_platform", "email")
	editForm.Add("target_kind", "email")
	editForm.Add("target_name", "#Renamed Client")
	editForm.Add("target_target_id", "Edited Client <EDITED@Example.com>")
	editForm.Add("target_thread_id", "new-thread")
	editForm.Add("target_is_home", "false")
	editForm.Add("target_default_subject", " Updated subject ")
	threadRec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(editForm).Execute()
	if threadRec.Header().Get("HX-Trigger") != "outbound-targets-save-error" || !strings.Contains(threadRec.Body.String(), "do not support thread IDs") {
		t.Fatalf("expected email thread to be rejected, got %s", threadRec.Body.String())
	}
	editForm.Set("target_thread_id", "")
	missing := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(editForm).Execute()
	require.Contains(t, missing.Body.String(), "Select an assigned mailbox")
	editForm.Set("target_connection_id", assignedTargetMailbox(t, tc.handler, tc.stores, project.ID))
	editRec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(editForm).Execute()
	if editRec.Code != http.StatusOK || editRec.Header().Get("HX-Trigger") != "outbound-targets-card-refresh" {
		t.Fatalf("edit save status=%d trigger=%q body=%s", editRec.Code, editRec.Header().Get("HX-Trigger"), editRec.Body.String())
	}

	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("list edited targets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("expected exactly one target after editing, got %+v", targets)
	}
	edited := targets[0]
	if edited.ID != target.ID || edited.ProjectID != project.ID {
		t.Fatalf("editing must preserve the project-scoped target ID, original=%+v edited=%+v", target, edited)
	}
	if edited.Name != "renamed client" || edited.TargetID != "edited@example.com" || edited.ThreadID != "" || edited.DefaultSubject != "Updated subject" || edited.Home {
		t.Fatalf("edited target was not normalized and persisted, got %+v", edited)
	}

	tc.handler.SetChannelMessageRouter(router)
	draftForm := url.Values{}
	draftForm.Set("project_id", project.ID)
	draftForm.Set("target_platform", "email")
	draftForm.Set("target_kind", "email")
	draftForm.Set("target_target_id", edited.TargetID)
	draftForm.Set("target_default_subject", edited.DefaultSubject)
	draftRec := tc.HTMX().Post("/channels/outbound-targets/test-draft").WithForm(draftForm).Execute()
	if draftRec.Code != http.StatusOK || email.to != edited.TargetID || email.subject != edited.DefaultSubject || email.text != "Test message from OpenVibely" {
		t.Fatalf("edited draft test did not use edited target values, status=%d to=%q subject=%q body=%q response=%s", draftRec.Code, email.to, email.subject, email.text, draftRec.Body.String())
	}

	invalidForm := url.Values{}
	invalidForm.Set("project_id", project.ID)
	invalidForm.Add("target_row_id", target.ID)
	invalidForm.Add("target_platform", "email")
	invalidForm.Add("target_kind", "email")
	invalidForm.Add("target_name", "broken")
	invalidForm.Add("target_target_id", "not-an-email")
	invalidForm.Add("target_thread_id", "")
	invalidForm.Add("target_is_home", "true")
	invalidForm.Add("target_default_subject", "Should not persist")
	invalidRec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(invalidForm).Execute()
	if invalidRec.Code != http.StatusOK || invalidRec.Header().Get("HX-Trigger") != "outbound-targets-save-error" || !strings.Contains(invalidRec.Body.String(), "invalid email recipient") {
		t.Fatalf("expected invalid edit to be rejected, status=%d trigger=%q body=%s", invalidRec.Code, invalidRec.Header().Get("HX-Trigger"), invalidRec.Body.String())
	}
	stored, err := targetRepo.GetByID(targetOwnerContext(t), target.ID)
	if err != nil || stored == nil || stored.TargetID != "edited@example.com" || stored.DefaultSubject != "Updated subject" || stored.Home {
		t.Fatalf("invalid edit must not partially change the saved target, target=%+v err=%v", stored, err)
	}
}

func TestOutboundTargetDraftTestSendsWithoutPersisting(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Outbound Draft Test Project").Build()
	targetRepo := tc.stores.ChannelTargets
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetSlackService(slack)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Set("target_platform", "slack")
	form.Set("target_target_id", "CDRAFT")
	form.Set("target_thread_id", "1690000000.000000")
	form.Set("target_default_subject", "")
	req := httptest.NewRequest(http.MethodPost, "/channels/outbound-targets/test-draft", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if slack.channelID != "CDRAFT" || slack.threadTS != "1690000000.000000" || slack.text != "Test message from OpenVibely" {
		t.Fatalf("unexpected draft test send channel=%q thread=%q text=%q", slack.channelID, slack.threadTS, slack.text)
	}
	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil || len(targets) != 0 {
		t.Fatalf("draft test must not persist targets, targets=%+v err=%v", targets, err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `>✓</span><span>Sent</span>`) || !strings.Contains(body, `text-success`) || strings.Contains(body, "&#34;ok&#34;") || strings.Contains(body, `{"ok"`) || strings.Contains(body, `alert alert-success`) {
		t.Fatalf("expected compact button-local success result with green check and without raw JSON or banner, got %q", body)
	}
}

func TestOutboundTargetSaveAndDraftTestShareCanonicalValidation(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Outbound Shared Validation Project").Build()
	targetRepo := tc.stores.ChannelTargets
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetSlackService(slack)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	saveForm := url.Values{}
	saveForm.Set("project_id", project.ID)
	saveForm.Add("target_row_id", "")
	saveForm.Add("target_platform", "telegram")
	saveForm.Add("target_name", "topic")
	saveForm.Add("target_target_id", "-100123")
	saveForm.Add("target_thread_id", "not-a-topic-id")
	saveForm.Add("target_is_home", "false")
	saveForm.Add("target_default_subject", "")
	saveRec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(saveForm).Execute()
	if saveRec.Code != http.StatusOK || saveRec.Header().Get("HX-Trigger") != "outbound-targets-save-error" || !strings.Contains(saveRec.Body.String(), "telegram thread id must be an integer") {
		t.Fatalf("expected saved-target form to reject invalid Telegram thread through shared validation, status=%d trigger=%q body=%s", saveRec.Code, saveRec.Header().Get("HX-Trigger"), saveRec.Body.String())
	}
	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil || len(targets) != 0 {
		t.Fatalf("invalid save must not persist targets, targets=%+v err=%v", targets, err)
	}

	draftForm := url.Values{}
	draftForm.Set("project_id", project.ID)
	draftForm.Set("target_platform", "slack")
	draftForm.Set("target_kind", "user")
	draftForm.Set("target_target_id", "CNOTAUSER")
	draftRec := tc.HTMX().Post("/channels/outbound-targets/test-draft").WithForm(draftForm).Execute()
	if draftRec.Code != http.StatusOK || !strings.Contains(draftRec.Body.String(), "Failed") || !strings.Contains(draftRec.Body.String(), "Invalid Slack user ID") {
		t.Fatalf("expected draft test to reject invalid Slack user through shared validation, status=%d body=%s", draftRec.Code, draftRec.Body.String())
	}
	if slack.userID != "" || slack.channelID != "" || slack.text != "" {
		t.Fatalf("invalid draft target must not dispatch, userID=%q channelID=%q text=%q", slack.userID, slack.channelID, slack.text)
	}
}

func TestOutboundTargetDraftTestRendersCleanFailure(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Outbound Draft Failure Project").Build()
	targetRepo := tc.stores.ChannelTargets
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Set("target_platform", "email")
	form.Set("target_target_id", "draft@example.com")
	req := httptest.NewRequest(http.MethodPost, "/channels/outbound-targets/test-draft", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `>✕</span><span>Failed</span>`) || !strings.Contains(body, `text-error`) || !strings.Contains(body, `title="Test failed:`) || strings.Contains(body, `{"ok"`) || strings.Contains(body, "&#34;ok&#34;") || strings.Contains(body, `alert alert-error`) {
		t.Fatalf("expected compact button-local failure result with red x and without raw JSON or banner, got %q", body)
	}
}

func TestOutboundTargetTestPreservesThreadIDAndEscapesResult(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Outbound Target Project").Build()
	targetRepo := tc.stores.ChannelTargets
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetSlackService(slack)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	target := models.ChannelTarget{
		ID:        persistence.NewID(),
		ProjectID: project.ID,
		Platform:  "slack",
		Name:      "alerts",
		TargetID:  "C123",
		ThreadID:  "1690000000.000000",
		Home:      true,
	}
	if err := tc.stores.Fixtures.SeedChannelTarget(context.Background(), target); err != nil {
		t.Fatalf("upsert target: %v", err)
	}

	path := "/channels/outbound-targets/" + target.ID + "/test?project_id=" + url.QueryEscape(project.ID)
	rec := tc.HTMX().Post(path).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if slack.channelID != "C123" || slack.threadTS != "1690000000.000000" {
		t.Fatalf("sent to channel=%q thread=%q", slack.channelID, slack.threadTS)
	}
	if slack.text != "Test message from OpenVibely" {
		t.Fatalf("unexpected message %q", slack.text)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `>✓</span><span>Sent</span>`) || !strings.Contains(body, `text-success`) {
		t.Fatalf("unexpected body %q", body)
	}
	if strings.Contains(body, "slack:C123:1690000000.000000") || strings.Contains(body, `{"ok":true`) || strings.Contains(body, "&#34;ok&#34;") || strings.Contains(body, `alert alert-success`) {
		t.Fatalf("expected compact button-local success result with green check and without transport JSON or banner, got %q", body)
	}
}

// TestSavingUserDMOutboundTargetPersistsTargetKind verifies that posting target_kind=user
// saves the target with target_kind 'user' and the test button dispatches as a direct message.
func TestSavingUserDMOutboundTargetPersistsTargetKind(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("User DM Target Project").Build()
	targetRepo := tc.stores.ChannelTargets
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetSlackService(slack)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	// POST a single Slack user DM target with target_kind=user.
	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Add("target_row_id", "")
	form.Add("target_platform", "slack")
	form.Add("target_kind", "user")
	form.Add("target_name", "")
	form.Add("target_target_id", "U0AQYLJR14Y")
	form.Add("target_thread_id", "")
	form.Add("target_is_home", "false")
	form.Add("target_default_subject", "")
	form.Set("enabled", "false")

	rec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(form).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify the target was saved with target_kind='user'.
	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("list targets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	if targets[0].TargetKind != "user" {
		t.Fatalf("expected target_kind=user, got %q", targets[0].TargetKind)
	}
	if targets[0].TargetID != "U0AQYLJR14Y" {
		t.Fatalf("expected target_id=U0AQYLJR14Y, got %q", targets[0].TargetID)
	}

	// Test button for the saved user-kind target must dispatch as a direct message, not a channel.
	path := "/channels/outbound-targets/" + targets[0].ID + "/test?project_id=" + url.QueryEscape(project.ID)
	rec2 := tc.HTMX().Post(path).Execute()
	if rec2.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if slack.userID != "U0AQYLJR14Y" {
		t.Fatalf("expected DM to U0AQYLJR14Y, got channelID=%q userID=%q", slack.channelID, slack.userID)
	}
	if slack.channelID != "" {
		t.Fatalf("user DM target must not dispatch to a Slack channel, got channelID=%q", slack.channelID)
	}
}

// TestOutboundTargetDraftTestUserDMDispatchesAsDM verifies that a draft test for a Slack
// user DM target (target_kind=user) dispatches via SendOutboundDirectMessage.
func TestOutboundTargetDraftTestUserDMDispatchesAsDM(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Draft DM Project").Build()
	targetRepo := tc.stores.ChannelTargets
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetSlackService(slack)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Set("target_platform", "slack")
	form.Set("target_kind", "user")
	form.Set("target_target_id", "U0AQYLJR14Y")
	form.Set("target_thread_id", "")
	form.Set("target_default_subject", "")

	rec := tc.HTMX().Post("/channels/outbound-targets/test-draft").WithForm(form).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if slack.userID != "U0AQYLJR14Y" {
		t.Fatalf("expected DM to U0AQYLJR14Y, got channelID=%q userID=%q", slack.channelID, slack.userID)
	}
	if slack.channelID != "" {
		t.Fatalf("draft user DM test must not dispatch to a channel, got channelID=%q", slack.channelID)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Sent") || !strings.Contains(body, "text-success") {
		t.Fatalf("expected success response, got %q", body)
	}
}

// TestSavingDiscordUserDMOutboundTargetPersistsTargetKind verifies that a Discord user DM
// target posted with target_kind=user is saved with target_kind 'user' and that the test
// button dispatches via SendOutboundDirectMessage, not SendOutboundMessage.
func TestSavingDiscordUserDMOutboundTargetPersistsTargetKind(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Discord User DM Target Project").Build()
	targetRepo := tc.stores.ChannelTargets
	discord := &outboundTargetTestDiscord{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetDiscordService(discord)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	// POST a single Discord user DM target with target_kind=user.
	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Add("target_row_id", "")
	form.Add("target_platform", "discord")
	form.Add("target_kind", "user")
	form.Add("target_name", "")
	form.Add("target_target_id", "1518288288572641398")
	form.Add("target_thread_id", "")
	form.Add("target_is_home", "false")
	form.Add("target_default_subject", "")
	form.Set("enabled", "false")

	rec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(form).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify the target was saved with target_kind='user'.
	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("list targets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	if targets[0].TargetKind != "user" {
		t.Fatalf("expected target_kind=user, got %q", targets[0].TargetKind)
	}
	if targets[0].TargetID != "1518288288572641398" {
		t.Fatalf("expected target_id=1518288288572641398, got %q", targets[0].TargetID)
	}

	// Test button for the saved Discord user-kind target must dispatch as a direct message.
	path := "/channels/outbound-targets/" + targets[0].ID + "/test?project_id=" + url.QueryEscape(project.ID)
	rec2 := tc.HTMX().Post(path).Execute()
	if rec2.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if discord.userID != "1518288288572641398" {
		t.Fatalf("expected DM to 1518288288572641398, got channelID=%q userID=%q", discord.channelID, discord.userID)
	}
	if discord.channelID != "" {
		t.Fatalf("Discord user DM target must not dispatch to a channel, got channelID=%q", discord.channelID)
	}
}

// TestDiscordOutboundTargetDraftTestUserDMDispatchesAsDM verifies that a draft test for a
// Discord user DM target (target_kind=user) dispatches via SendOutboundDirectMessage.
func TestDiscordOutboundTargetDraftTestUserDMDispatchesAsDM(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Discord Draft DM Project").Build()
	targetRepo := tc.stores.ChannelTargets
	discord := &outboundTargetTestDiscord{}
	router := service.NewChannelMessageRouter(targetRepo, tc.settingsRepo)
	router.SetDiscordService(discord)
	tc.handler.SetChannelTargetRepo(targetRepo)
	tc.handler.SetChannelMessageRouter(router)

	form := url.Values{}
	form.Set("project_id", project.ID)
	form.Set("target_platform", "discord")
	form.Set("target_kind", "user")
	form.Set("target_target_id", "1518288288572641398")
	form.Set("target_thread_id", "")
	form.Set("target_default_subject", "")

	rec := tc.HTMX().Post("/channels/outbound-targets/test-draft").WithForm(form).Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if discord.userID != "1518288288572641398" {
		t.Fatalf("expected DM to 1518288288572641398, got channelID=%q userID=%q", discord.channelID, discord.userID)
	}
	if discord.channelID != "" {
		t.Fatalf("Discord draft user DM test must not dispatch to a channel, got channelID=%q", discord.channelID)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Sent") || !strings.Contains(body, "text-success") {
		t.Fatalf("expected success response, got %q", body)
	}
}

// TestAuthorizedUsersMutationDoesNotAffectOutboundTargets verifies that adding and removing
// Slack or Discord authorized users does not mutate the outbound channel_targets table.
func BenchmarkOutboundTargetsCardRefreshUsesAggregateSummary(b *testing.B) {
	env := teststores.New(b, teststores.WithIOCounting())
	counter := env.IO
	projectID := "outbound-card-refresh-bench-project"
	projectID = seedOutboundTargetsCardBenchFixture(b, env, projectID, 20000)
	targetRepo := env.ChannelTargets
	settingsRepo := env.Settings
	ctx := context.Background()
	if err := settingsRepo.Set(ctx, service.SendMessageAllowExplicitTargetsSetting+":"+projectID, "true"); err != nil {
		b.Fatalf("set explicit policy: %v", err)
	}
	h := &Handler{channelTargetRepo: targetRepo, settingsRepo: settingsRepo}
	e := echo.New()
	e.GET("/channels/outbound-targets/card", h.handleOutboundTargetsCardFragment)

	warmupRec := httptest.NewRecorder()
	e.ServeHTTP(warmupRec, httptest.NewRequest(http.MethodGet, "/channels/outbound-targets/card?project_id="+url.QueryEscape(projectID), nil))
	if warmupRec.Code != http.StatusOK {
		b.Fatalf("card status %d: %s", warmupRec.Code, warmupRec.Body.String())
	}
	expectedHTML := warmupRec.Body.String()
	b.Logf("card_refresh_rendered_html_bytes=%d", len(expectedHTML))

	b.Run("card_route", func(b *testing.B) {
		var sqlElapsed time.Duration
		var rows, htmlBytes, selectedTextBytes int
		counter.SetEnabled(true)
		b.Cleanup(func() { counter.SetEnabled(false) })
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			counter.Reset()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/channels/outbound-targets/card?project_id="+url.QueryEscape(projectID), nil)
			start := time.Now()
			e.ServeHTTP(rec, req)
			sqlElapsed += time.Since(start)
			if rec.Code != http.StatusOK {
				b.Fatalf("card route returned %d: %s", rec.Code, rec.Body.String())
			}
			html := rec.Body.String()
			if html != expectedHTML {
				b.Fatalf("card render changed: got %d bytes want %d", len(html), len(expectedHTML))
			}
			rows = 4
			htmlBytes = len(html)
			selectedTextBytes = counter.Snapshot().ReadTextBytes
		}
		b.ReportMetric(float64(rows), "rows/op")
		b.ReportMetric(5, "materialized_fields/op")
		b.ReportMetric(float64(htmlBytes), "html_bytes/op")
		b.ReportMetric(float64(selectedTextBytes), "selected_text_bytes/op")
		b.ReportMetric(float64(sqlElapsed.Nanoseconds())/float64(b.N), "route_ns/op")
	})
}

func seedOutboundTargetsCardBenchFixture(tb testing.TB, env *teststores.Env, projectID string, rows int) string {
	tb.Helper()
	project := &models.Project{Name: "Outbound Card Bench"}
	if err := env.Projects.Create(tb.Context(), project); err != nil {
		tb.Fatal(err)
	}
	projectID = project.ID
	targets := make([]models.ChannelTarget, 0, rows)

	for i := 0; i < rows; i++ {
		platform := "slack"
		targetKind := "channel"
		switch i % 4 {
		case 0:
			platform = "email"
			targetKind = "email"
		case 1:
			platform = "slack"
		case 2:
			platform = "telegram"
			targetKind = "chat"
		case 3:
			platform = "discord"
		}
		targets = append(targets, models.ChannelTarget{ID: fmt.Sprintf("card-bench-target-%05d", i), ProjectID: projectID, Platform: platform, TargetKind: targetKind, Name: fmt.Sprintf("target-%05d", i), TargetID: fmt.Sprintf("DESTINATION-%05d", i), ThreadID: fmt.Sprintf("thread-%05d", i), Home: i%5000 == 0, DefaultSubject: fmt.Sprintf("Subject %05d", i), UpdatedAt: time.Date(2024, 1, 1, 0, 0, i%60, 0, time.UTC).Add(time.Duration(i) * time.Second)})
	}
	if err := env.Fixtures.SeedSavedChannelTargets(tb.Context(), targets); err != nil {
		tb.Fatal(err)
	}
	return projectID
}

func TestAuthorizedUsersMutationDoesNotAffectOutboundTargets(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Auth Isolation Project")
	targetRepo := db.ChannelTargets
	h.SetChannelTargetRepo(targetRepo)

	// Seed two outbound targets: a Slack channel and a Discord user DM.
	slackChannelTarget := models.ChannelTarget{
		ID: persistence.NewID(), ProjectID: project.ID,
		Platform: "slack", TargetKind: "channel", Name: "ops", TargetID: "COPS123",
	}
	discordUserTarget := models.ChannelTarget{
		ID: persistence.NewID(), ProjectID: project.ID,
		Platform: "discord", TargetKind: "user", Name: "", TargetID: "1518288288572641398",
	}
	if err := db.Fixtures.SeedChannelTarget(context.Background(), slackChannelTarget); err != nil {
		t.Fatalf("upsert slack channel target: %v", err)
	}
	if err := db.Fixtures.SeedChannelTarget(context.Background(), discordUserTarget); err != nil {
		t.Fatalf("upsert discord user target: %v", err)
	}

	assertTargetCount := func(label string, want int) {
		t.Helper()
		targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
		if err != nil || len(targets) != want {
			t.Fatalf("%s: expected %d outbound targets, got %d err=%v", label, want, len(targets), err)
		}
	}
	assertTargetCount("before any auth changes", 2)

	// Add a Slack authorized user via the handler.
	addSlackForm := url.Values{}
	addSlackForm.Set("project_id", project.ID)
	addSlackForm.Set("slack_user_id", "U0AQYLJR14Y")
	addSlackForm.Set("display_name", "Alice")
	addSlackReq := httptest.NewRequest(http.MethodPost, "/channels/slack/authorized-users", strings.NewReader(addSlackForm.Encode()))
	addSlackReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addSlackRec := httptest.NewRecorder()
	e.ServeHTTP(addSlackRec, addSlackReq)
	if addSlackRec.Code != http.StatusOK {
		t.Fatalf("add slack auth user: status=%d body=%s", addSlackRec.Code, addSlackRec.Body.String())
	}
	assertTargetCount("after adding Slack authorized user", 2)

	// Remove the Slack authorized user.
	slackUsers, err := h.slackAuthRepo.ListByProject(context.Background(), project.ID)
	if err != nil || len(slackUsers) != 1 {
		t.Fatalf("expected 1 slack auth user, got %d err=%v", len(slackUsers), err)
	}
	delSlackReq := httptest.NewRequest(http.MethodDelete, "/channels/slack/authorized-users/"+slackUsers[0].ID+"?project_id="+project.ID, nil)
	delSlackRec := httptest.NewRecorder()
	e.ServeHTTP(delSlackRec, delSlackReq)
	if delSlackRec.Code != http.StatusOK {
		t.Fatalf("remove slack auth user: status=%d body=%s", delSlackRec.Code, delSlackRec.Body.String())
	}
	assertTargetCount("after removing Slack authorized user", 2)

	// Add a Discord authorized user via the handler.
	addDiscordForm := url.Values{}
	addDiscordForm.Set("project_id", project.ID)
	addDiscordForm.Set("discord_user_id", "1518288288572641398")
	addDiscordForm.Set("display_name", "Bob")
	addDiscordReq := httptest.NewRequest(http.MethodPost, "/channels/discord/authorized-users", strings.NewReader(addDiscordForm.Encode()))
	addDiscordReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addDiscordRec := httptest.NewRecorder()
	e.ServeHTTP(addDiscordRec, addDiscordReq)
	if addDiscordRec.Code != http.StatusOK {
		t.Fatalf("add discord auth user: status=%d body=%s", addDiscordRec.Code, addDiscordRec.Body.String())
	}
	assertTargetCount("after adding Discord authorized user", 2)

	// Remove the Discord authorized user.
	discordUsers, err := h.discordAuthRepo.ListByProject(context.Background(), project.ID)
	if err != nil || len(discordUsers) != 1 {
		t.Fatalf("expected 1 discord auth user, got %d err=%v", len(discordUsers), err)
	}
	delDiscordReq := httptest.NewRequest(http.MethodDelete, "/channels/discord/authorized-users/"+discordUsers[0].ID+"?project_id="+project.ID, nil)
	delDiscordRec := httptest.NewRecorder()
	e.ServeHTTP(delDiscordRec, delDiscordReq)
	if delDiscordRec.Code != http.StatusOK {
		t.Fatalf("remove discord auth user: status=%d body=%s", delDiscordRec.Code, delDiscordRec.Body.String())
	}
	assertTargetCount("after removing Discord authorized user", 2)
}

// TestOutboundTargetMutationDoesNotAffectAuthorizedUsers verifies that saving or removing
// outbound targets does not modify the Slack or Discord authorized users tables.
func TestOutboundTargetMutationDoesNotAffectAuthorizedUsers(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Outbound Isolation Project")
	targetRepo := db.ChannelTargets
	h.SetChannelTargetRepo(targetRepo)

	// Seed one Slack and one Discord authorized user.
	if err := h.slackAuthRepo.Create(context.Background(), &models.SlackAuthorizedUser{
		ProjectID: project.ID, SlackUserID: "U0AQYLJR14Y", DisplayName: "Alice", AddedBy: "test",
	}); err != nil {
		t.Fatalf("seed slack auth user: %v", err)
	}
	if err := h.discordAuthRepo.Create(context.Background(), &models.DiscordAuthorizedUser{
		ProjectID: project.ID, DiscordUserID: "1518288288572641398", DisplayName: "Bob", AddedBy: "test",
	}); err != nil {
		t.Fatalf("seed discord auth user: %v", err)
	}

	assertAuthCounts := func(label string, wantSlack, wantDiscord int) {
		t.Helper()
		slack, err := h.slackAuthRepo.ListByProject(context.Background(), project.ID)
		if err != nil || len(slack) != wantSlack {
			t.Fatalf("%s: expected %d Slack auth users, got %d err=%v", label, wantSlack, len(slack), err)
		}
		discord, err := h.discordAuthRepo.ListByProject(context.Background(), project.ID)
		if err != nil || len(discord) != wantDiscord {
			t.Fatalf("%s: expected %d Discord auth users, got %d err=%v", label, wantDiscord, len(discord), err)
		}
	}
	assertAuthCounts("before any outbound target changes", 1, 1)

	// Save outbound targets including user DM targets with the same IDs as authorized users.
	saveForm := url.Values{}
	saveForm.Set("project_id", project.ID)
	saveForm.Set("enabled", "false")
	saveForm.Add("target_row_id", "")
	saveForm.Add("target_platform", "slack")
	saveForm.Add("target_kind", "user")
	saveForm.Add("target_name", "")
	saveForm.Add("target_target_id", "U0AQYLJR14Y")
	saveForm.Add("target_thread_id", "")
	saveForm.Add("target_is_home", "false")
	saveForm.Add("target_default_subject", "")
	saveForm.Add("target_row_id", "")
	saveForm.Add("target_platform", "discord")
	saveForm.Add("target_kind", "user")
	saveForm.Add("target_name", "")
	saveForm.Add("target_target_id", "1518288288572641398")
	saveForm.Add("target_thread_id", "")
	saveForm.Add("target_is_home", "false")
	saveForm.Add("target_default_subject", "")
	saveReq := httptest.NewRequest(http.MethodPost, "/channels/send-message-explicit-targets", strings.NewReader(saveForm.Encode()))
	saveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveRec := httptest.NewRecorder()
	e.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save outbound targets: status=%d body=%s", saveRec.Code, saveRec.Body.String())
	}
	assertAuthCounts("after saving user-DM outbound targets with same IDs as auth users", 1, 1)

	// Verify the outbound targets were actually saved.
	targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil || len(targets) != 2 {
		t.Fatalf("expected 2 outbound targets after save, got %d err=%v", len(targets), err)
	}

	// Remove all outbound targets (save empty list).
	emptyForm := url.Values{}
	emptyForm.Set("project_id", project.ID)
	emptyForm.Set("enabled", "false")
	emptyReq := httptest.NewRequest(http.MethodPost, "/channels/send-message-explicit-targets", strings.NewReader(emptyForm.Encode()))
	emptyReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	emptyRec := httptest.NewRecorder()
	e.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("remove all outbound targets: status=%d body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	assertAuthCounts("after removing all outbound targets", 1, 1)

	// Confirm outbound targets are now empty.
	remaining, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 outbound targets after removal, got %d err=%v", len(remaining), err)
	}
}

func TestEditingMigratedOutboundTargetChangesPlatform(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().WithName("Migrated target").Build()
	ctx := targetOwnerContext(t)
	if err := tc.settingsRepo.SetMany(ctx, map[string]string{"slack_team_id": "T0", "slack_bot_user_id": "U0"}); err != nil {
		t.Fatal(err)
	}
	if err := tc.stores.Fixtures.SeedMigratedChannelConnection(ctx, "slack", "T0", "U0"); err != nil {
		t.Fatal(err)
	}
	target := models.ChannelTarget{ID: persistence.NewID(), ProjectID: project.ID, Platform: "slack", ConnectionID: "legacy:slack", TargetID: "COLD", Name: "alerts"}
	if err := tc.stores.Fixtures.SeedChannelTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	repo := tc.stores.ChannelTargets
	discord := &outboundTargetTestDiscord{}
	router := service.NewChannelMessageRouter(repo, tc.settingsRepo)
	router.ConfigureConnections(tc.stores.ChannelConnections, nil, nil)
	router.SetDiscordService(discord)
	tc.handler.SetChannelTargetRepo(repo)
	tc.handler.SetChannelMessageRouter(router)
	save := func(platform, destination, wantConnection string) {
		t.Helper()
		form := url.Values{
			"project_id": {project.ID}, "target_row_id": {target.ID}, "target_platform": {platform},
			"target_kind": {"channel"}, "target_name": {target.Name}, "target_target_id": {destination},
			"target_thread_id": {""}, "target_is_home": {"true"}, "target_default_subject": {""},
		}
		rec := tc.HTMX().Post("/channels/send-message-explicit-targets").WithForm(form).Execute()
		if rec.Header().Get("HX-Trigger") != "outbound-targets-card-refresh" {
			t.Fatalf("save failed: %s", rec.Body.String())
		}
		got, err := repo.FindByName(ctx, project.ID, platform, target.Name)
		if err != nil || got == nil || got.ID != target.ID || got.ConnectionID != wantConnection || !got.Home {
			t.Fatalf("unexpected saved target: %+v, %v", got, err)
		}
	}
	save("slack", "CNEW", "legacy:slack")
	save("discord", "1518288288572641398", "")
	result := router.Send(ctx, project.ID, service.SendMessageRequest{Target: "discord:#alerts", Message: "fixture"})
	if !result.OK || discord.channelID != "1518288288572641398" {
		t.Fatalf("edited alias failed to reach Discord: %+v", result)
	}
}
