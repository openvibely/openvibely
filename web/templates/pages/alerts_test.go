package pages

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
)

func alertDetailForTest(alert models.Alert) templ.Component {
	return AlertDetailWithState(alert, CardListState{ProjectID: alert.ProjectID}, models.PublicationReviewOptions{})
}

func TestAlertsContent_SystemUpdateShowsExactDockerDigestAndLiveProgress(t *testing.T) {
	var buf bytes.Buffer
	if err := AlertsContent(nil, "project-1", 0).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, required := range []string{"system-update-digest", "view.imageRef", "window.openVibelyRenderSystemUpdateCard = renderSystemUpdateCard", "window.refreshGlobalSystemUpdateIndicators()", "window.openVibelyNormalizeSystemUpdateSnapshot(data)", "view.hidden", "view.showCancel", "window.openVibelyHandleSystemUpdateSnapshot(data)", "window.openVibelyHandleSystemUpdateSnapshot(null)"} {
		if !strings.Contains(html, required) {
			t.Fatalf("system update UI missing %q", required)
		}
	}
	if strings.Contains(html, "setInterval(refreshSystemUpdateCard, 1000)") {
		t.Fatal("Alerts page should use the shared system update poll instead of polling every second")
	}
	for _, duplicatedRule := range []string{"data.current_version === available", "localPackagedReady", "data.release.apply_supported", "data.distribution === 'hosted' ||"} {
		if strings.Contains(html, duplicatedRule) {
			t.Fatalf("system update UI still duplicates normalized rule %q", duplicatedRule)
		}
	}
}

func TestAlertsContent_SystemUpdateUsesSingleAcceptanceActionAndExplainsDrain(t *testing.T) {
	var buf bytes.Buffer
	if err := AlertsContent(nil, "project-1", 0).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, required := range []string{
		`id="system-update-accept"`,
		`Update OpenVibely`,
		`The replacement is downloaded and verified before approval. After you accept, OpenVibely waits for active work to finish, restarts, validates the new version, and rolls back automatically if needed.`,
		`view.actionable`,
		`systemUpdateAction('apply')`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("single-action update UI missing %q", required)
		}
	}
}

func TestAlertsContent_DeleteActionsDoNotDependOnHxConfirm(t *testing.T) {
	alerts := []models.AlertSummary{{ID: "alert-1", Title: "Disk full", ProjectID: "project-1"}}

	var buf bytes.Buffer
	err := AlertsContent(alerts, "project-1", 1).Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("render alerts content: %v", err)
	}

	html := buf.String()
	if !strings.Contains(html, `data-delete-url="/alerts?project_id=project-1"`) {
		t.Fatal("expected delete-all alerts action to provide delete URL via dataset")
	}
	if !strings.Contains(html, `data-delete-url="/alerts/alert-1?project_id=project-1"`) {
		t.Fatal("expected per-alert delete action to provide delete URL via dataset")
	}
	if !strings.Contains(html, `onclick="return deleteAlertsFromDataset(this)"`) {
		t.Fatal("expected delete-all action to call dataset-based delete helper")
	}
	if strings.Contains(html, `Delete all alerts? This action cannot be undone.`) {
		t.Fatal("alerts delete-all should not include confirmation copy")
	}
	if strings.Contains(html, `Delete this alert?`) {
		t.Fatal("per-alert delete should not include confirmation copy")
	}
	if strings.Contains(html, `function confirmAndDeleteAlerts(`) {
		t.Fatal("alerts template should not define confirmation-based delete helper")
	}
	if !strings.Contains(html, `function deleteAlerts(url, target)`) {
		t.Fatal("expected direct delete helper in alerts template")
	}
	for _, want := range []string{
		`data-alert-scroll-anchor`,
		`data-alert-delete`,
		`aria-label="Delete alert Disk full"`,
		`htmx:beforeSwap`,
		`htmx:afterSettle`,
		`focus({preventScroll: true})`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("expected single-alert delete flow to preserve viewport and focus with %q", want)
		}
	}
}

func TestAlertsContent_TaskLinkedCardsAreKeyboardAccessible(t *testing.T) {
	taskID := "task-direct"
	sourceTaskID := "task-source"
	alerts := []models.AlertSummary{
		{ID: "alert-direct", ProjectID: "project-1", TaskID: &taskID, Title: "Build failed", Type: models.AlertTaskFailed},
		{ID: "alert-page", ProjectID: "project-1", TaskID: &taskID, PageInstanceID: "page-1", Title: "Page mention", Type: models.AlertCustom},
		{ID: "alert-source-only", ProjectID: "project-1", SourceTaskID: &sourceTaskID, Title: "Review requested", Type: models.AlertCustom},
	}

	var buf bytes.Buffer
	if err := AlertsContent(alerts, "project-1", 1).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render alerts content: %v", err)
	}
	html := buf.String()

	for _, required := range []string{
		`role="link"`,
		`tabindex="0"`,
		`aria-label="Open task for alert Build failed"`,
		`data-task-id="task-direct"`,
		`focus:outline-none focus-visible:ring-1 focus-visible:ring-base-content/50 focus-visible:ring-inset`,
		`onkeydown="if (event.target !== this || event.repeat || (event.key !== 'Enter' && event.key !== ' ')) return; event.preventDefault(); openAlertTaskDialog(this.dataset.taskId, this)"`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("task-linked alert markup missing %q", required)
		}
	}

	rowOpeningTag := func(id string) string {
		marker := strings.Index(html, `id="`+id+`"`)
		if marker < 0 {
			t.Fatalf("alert row %q missing", id)
		}
		start := strings.LastIndex(html[:marker], "<div")
		end := strings.IndexByte(html[marker:], '>')
		if start < 0 || end < 0 {
			t.Fatalf("alert row %q opening tag missing", id)
		}
		return html[start : marker+end+1]
	}
	pageRow := rowOpeningTag("alert-page")
	for _, attr := range []string{`aria-label="Open page chat for alert Page mention"`, `data-page-instance-id="page-1"`, `data-project-id="project-1"`, `onkeydown=`, `onclick=`} {
		if !strings.Contains(pageRow, attr) {
			t.Fatalf("page mention missing %s", attr)
		}
	}
	if sourceRow := rowOpeningTag("alert-source-only"); strings.Contains(sourceRow, `role="link"`) || strings.Contains(sourceRow, `tabindex="0"`) || strings.Contains(sourceRow, `data-task-id=`) {
		t.Fatalf("source-only alert gained a direct task navigation target: %s", sourceRow)
	}
}

func TestAlertsContent_ListOmitsBodyAndMetadataAndLazyLoadsDetail(t *testing.T) {
	createdAt := time.Date(2026, time.August, 4, 9, 8, 7, 0, time.UTC)
	largeBody := strings.Repeat("Compiler diagnostics line with secret payload ", 200)
	alerts := []models.AlertSummary{
		{
			ID: "operational-1", ProjectID: "proj-1", Type: models.AlertTaskFailed,
			Severity: models.SeverityError, Title: "Build failed", Message: "Compiler exited",
			Source: "task-runner", DecisionState: models.AlertDecisionNotRequired,
			ProcessingState: models.AlertProcessingNotApplicable, CreatedAt: createdAt, UpdatedAt: createdAt,
		},
		{
			ID: "notification-1", ProjectID: "proj-1", Type: models.AlertCustom,
			Severity: models.SeverityWarning, Title: "Review change", Message: "Approval requested",
			Source: "review-agent", DecisionState: models.AlertDecisionPending,
			ProcessingState: models.AlertProcessingUnclaimed, CreatedAt: createdAt, UpdatedAt: createdAt,
		},
	}

	var buf bytes.Buffer
	if err := AlertsContent(alerts, "proj-1", 1).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render alerts content: %v", err)
	}
	html := buf.String()

	// The list fragment must lazily reference the per-alert detail endpoint and
	// must never embed the full body or metadata in the DOM.
	for _, required := range []string{
		`<summary class="cursor-pointer text-sm font-medium">Inspect alert</summary>`,
		`<summary class="cursor-pointer text-sm font-medium">Inspect notification</summary>`,
		`data-alert-detail-url="/alerts/operational-1/details?project_id=proj-1"`,
		`data-alert-detail-url="/alerts/notification-1/details?project_id=proj-1"`,
		`ontoggle="loadAlertDetail(this)"`,
		`data-alert-detail-container`,
		`function loadAlertDetail(details)`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("lazy list markup missing %q", required)
		}
	}
	for _, forbidden := range []string{
		largeBody,
		"secret payload",
		base64.StdEncoding.EncodeToString([]byte(largeBody)),
	} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("list fragment unexpectedly embedded detail content %q", forbidden)
		}
	}
}

func decodedAlertCopyBody(t *testing.T, detailHTML string) string {
	t.Helper()
	const prefix = `data-alert-copy-base64="`
	start := strings.Index(detailHTML, prefix)
	if start < 0 {
		t.Fatal("encoded copy payload missing")
	}
	start += len(prefix)
	end := strings.IndexByte(detailHTML[start:], '"')
	if end < 0 {
		t.Fatal("encoded copy payload is unterminated")
	}
	decoded, err := base64.StdEncoding.DecodeString(detailHTML[start : start+end])
	if err != nil {
		t.Fatalf("decode copy payload: %v", err)
	}
	return string(decoded)
}

func TestAlertDetail_IncludesBodyAndMetadataForSelectedAlert(t *testing.T) {
	createdAt := time.Date(2026, time.August, 4, 9, 8, 7, 0, time.UTC)
	alert := models.Alert{
		ID: "operational-1", ProjectID: "proj-1", IdempotencyKey: "hidden-idempotency-key",
		Type: models.AlertTaskFailed, Severity: models.SeverityError, Title: "Build failed",
		Message: "Compiler exited", Body: "Compiler diagnostics\nline 2", Source: "task-runner",
		Metadata:      map[string]any{"attempt": float64(2)},
		DecisionState: models.AlertDecisionNotRequired, ProcessingState: models.AlertProcessingNotApplicable,
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}

	var buf bytes.Buffer
	if err := alertDetailForTest(alert).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render alert detail: %v", err)
	}
	html := buf.String()

	for _, required := range []string{
		`data-alert-detail-loaded`,
		`Compiler diagnostics`,
		`attempt`,
		`data-alert-copy`,
		`aria-label="Copy inspected alert body"`,
		`onclick="copyAlertDetails(this)"`,
		`data-alert-copy-text`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("alert detail fragment missing %q", required)
		}
	}

	payload := decodedAlertCopyBody(t, html)
	if payload != alert.Body {
		t.Fatalf("body-only copy payload changed: got %q, want %q", payload, alert.Body)
	}
}

func TestAlertDetail_UsesSharedMarkdownSurfaceWithoutChangingCopySource(t *testing.T) {
	body := "# Heading\r\n\r\n**emphasis**\r\n\r\n- first\r\n- second\r\n\r\n[link](https://example.test)\r\n\r\n```go\r\nline 1\r\nline 2\r\n```\r\n\r\n<img src=x onerror=alert(1)>"
	alert := models.Alert{
		ID: "markdown-detail-1", ProjectID: "project-1", Title: "Markdown detail", Body: body,
		Metadata:      map[string]any{"attempt": float64(2)},
		DecisionState: models.AlertDecisionNotRequired, ProcessingState: models.AlertProcessingNotApplicable,
	}

	var detail bytes.Buffer
	if err := alertDetailForTest(alert).Render(context.Background(), &detail); err != nil {
		t.Fatalf("render alert detail: %v", err)
	}
	detailHTML := detail.String()
	for _, required := range []string{
		`data-alert-detail-loaded`,
		`class="chat-markdown"`,
		`data-alert-markdown`,
		`data-raw-content=`,
		`data-alert-copy-text`,
		`attempt`,
	} {
		if !strings.Contains(detailHTML, required) {
			t.Fatalf("Markdown detail fragment missing %q", required)
		}
	}
	if strings.Contains(detailHTML, `class="whitespace-pre-wrap break-words text-sm"`) {
		t.Fatal("detail body must not be emitted as a second plain-text rendering")
	}

	if got := decodedAlertCopyBody(t, detailHTML); got != body {
		t.Fatalf("copy source changed the raw body: got %q, want %q", got, body)
	}

	var content bytes.Buffer
	if err := AlertsContent(nil, "project-1", 0).Render(context.Background(), &content); err != nil {
		t.Fatalf("render Alerts content: %v", err)
	}
	contentHTML := content.String()
	for _, required := range []string{
		`function hydrateAlertMarkdown(container)`,
		`window.renderChatMarkdown(raw)`,
		`window.addCodeCopyButtons(markdown)`,
		`hydrateAlertMarkdown(container)`,
		`function decodeAlertCopyText(copyText)`,
		`new TextDecoder('utf-8', {fatal: true}).decode(bytes)`,
	} {
		if !strings.Contains(contentHTML, required) {
			t.Fatalf("Alerts detail hydration missing shared renderer contract %q", required)
		}
	}
	if strings.Contains(contentHTML, `marked.parse(`) || strings.Contains(contentHTML, `sanitizeChatHTML`) {
		t.Fatal("Alerts detail must delegate Markdown parsing and sanitization to the shared pipeline")
	}
}

func TestAlertDetail_EmptyAlertOmitsCopyControl(t *testing.T) {
	alert := models.Alert{ID: "empty-body-1", Title: "No body", Message: "Summary only"}
	var buf bytes.Buffer
	if err := alertDetailForTest(alert).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render alert detail: %v", err)
	}
	html := buf.String()
	if strings.Contains(html, `data-alert-copy`) {
		t.Fatal("alert without a body must not render a copy control")
	}
	if !strings.Contains(html, "No additional detail.") {
		t.Fatal("empty detail should render a placeholder")
	}
}

func TestAlertsToolbar_DoesNotDuplicateImplementationTaskFilter(t *testing.T) {
	config := collectionToolbarConfig("alerts", "project-1", "")
	var processing, implementationTask *CardListFilter
	for i := range config.Filters {
		switch config.Filters[i].Key {
		case "processing_state":
			processing = &config.Filters[i]
		case "implementation_task_linked":
			implementationTask = &config.Filters[i]
		}
	}
	if processing == nil || implementationTask == nil {
		t.Fatal("Alerts toolbar must expose processing state and implementation task filters")
	}
	for _, option := range processing.Options {
		if option.Value == "implementation_task_linked" {
			t.Fatal("processing state must not duplicate the dedicated implementation task filter")
		}
	}
	if len(implementationTask.Options) != 2 || implementationTask.Options[0].Value != "true" || implementationTask.Options[1].Value != "false" {
		t.Fatalf("unexpected implementation task options: %#v", implementationTask.Options)
	}
}

func TestAlertsContent_DecisionFilterRendersSelectedStateAndSearchState(t *testing.T) {
	var filtered bytes.Buffer
	if err := AlertsContentPageWithFiltersAndSearch(nil, "project-1", 4, false, models.AlertDecisionPending, models.AlertProcessingFailed, "needle").Render(context.Background(), &filtered); err != nil {
		t.Fatalf("render filtered alerts content: %v", err)
	}
	filteredHTML := filtered.String()
	for _, required := range []string{
		`data-card-list-toolbar="alerts"`,
		`method="get"`,
		`name="search"`,
		`value="needle"`,
		`data-card-search-initial="needle"`,
		`data-card-filters-button`,
		`data-card-filter-group="decision_state"`,
		`name="decision_state"`,
		`data-card-filter-chip="decision_state"`,
		`data-card-filter-group="processing_state"`,
		`name="processing_state"`,
		`data-card-filter-chip="processing_state"`,
		`Filters (2)`,
		`data-card-pagination-preserve-params="read,severity,decision_state,processing_state,implementation_task_linked,type,source,sort,search"`,
		`value="failed" selected`,
		`data-card-pagination-url="/alerts?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`hx-get="/alerts?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`hx-target="#alerts-live-results"`,
		`hx-select="#alerts-live-results"`,
		`hx-select-oob="#alerts-page-header"`,
		`id="alerts-page-header"`,
		`id="alerts-live-results" data-card-pagination-has-more="false"`,
		`value="pending" selected`,
		`No alerts match the selected filters.`,
	} {
		if !strings.Contains(filteredHTML, required) {
			t.Fatalf("filtered Alerts markup missing %q", required)
		}
	}
	if strings.Contains(filteredHTML, "No alerts. You're all clear!") {
		t.Fatal("filtered empty Alerts result should not claim the project has no alerts")
	}

	var searchOnly bytes.Buffer
	if err := AlertsContentPageWithFiltersAndSearch(nil, "project-1", 0, false, "", "", "missing").Render(context.Background(), &searchOnly); err != nil {
		t.Fatalf("render search-only alerts content: %v", err)
	}
	searchOnlyHTML := searchOnly.String()
	for _, required := range []string{
		`value="missing"`,
		`data-card-search-initial="missing"`,
		`data-card-pagination-url="/alerts?project_id=project-1&amp;search=missing"`,
		`No alerts match the selected filters.`,
	} {
		if !strings.Contains(searchOnlyHTML, required) {
			t.Fatalf("search-only Alerts markup missing %q", required)
		}
	}
	if strings.Contains(searchOnlyHTML, "No alerts. You're all clear!") {
		t.Fatal("search-only empty Alerts result should not claim the project has no alerts")
	}

	var unfiltered bytes.Buffer
	if err := AlertsContentPageWithFilters(nil, "project-1", 0, false, "", "").Render(context.Background(), &unfiltered); err != nil {
		t.Fatalf("render unfiltered alerts content: %v", err)
	}
	if !strings.Contains(unfiltered.String(), "No alerts. You're all clear!") {
		t.Fatal("unfiltered empty Alerts result should retain the existing empty message")
	}
}

func TestAlertsContent_ActiveFilterURLsReachRowMutations(t *testing.T) {
	alert := models.AlertSummary{
		ID:              "alert-1",
		ProjectID:       "project-1",
		Title:           "Pending alert",
		DecisionState:   models.AlertDecisionPending,
		ProcessingState: models.AlertProcessingFailed,
	}
	var buf bytes.Buffer
	if err := AlertsContentPageWithFiltersAndSearch([]models.AlertSummary{alert}, "project-1", 1, false, models.AlertDecisionPending, models.AlertProcessingFailed, "needle").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render active Alerts content: %v", err)
	}
	html := buf.String()
	for _, required := range []string{
		`hx-post="/alerts/read-all?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`data-delete-url="/alerts?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`hx-post="/alerts/alert-1/approve?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`hx-post="/alerts/alert-1/reject?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`hx-post="/alerts/alert-1/read?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
		`data-delete-url="/alerts/alert-1?decision_state=pending&amp;processing_state=failed&amp;project_id=project-1&amp;search=needle"`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("active Alerts markup missing mutation URL %q", required)
		}
	}
}

func TestAlertsContent_CardsConformToNarrowViewport(t *testing.T) {
	longText := strings.Repeat("SuperLongUnbrokenAlertToken", 8)
	alerts := []models.AlertSummary{{ID: "alert-1", Title: longText, Message: longText, ProjectID: "project-1"}}
	var buf bytes.Buffer
	err := AlertsContent(alerts, "project-1", 1).Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("render alerts content: %v", err)
	}

	html := buf.String()
	for _, want := range []string{
		`id="alerts-container" class="max-w-full min-w-0"`,
		`class="grid grid-cols-1 gap-4 max-w-full min-w-0"`,
		`transition-all w-full min-w-0 max-w-full`,
		`card-body max-w-full min-w-0 p-4 sm:p-6`,
		`class="flex items-start gap-3 max-w-full min-w-0"`,
		`class="mt-0.5 flex-shrink-0"`,
		`class="flex-1 min-w-0 max-w-full"`,
		`font-semibold break-words [overflow-wrap:anywhere]`,
		`class="text-sm opacity-60 mt-1 break-words [overflow-wrap:anywhere]"`,
		`class="flex flex-shrink-0 items-center gap-1 self-start"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("expected alerts markup to include responsive class %q", want)
		}
	}
	if strings.Contains(html, `absolute top-4 right-4`) {
		t.Fatal("alert card controls should stay in normal top-row flow so long titles cannot render underneath them")
	}
	if strings.Contains(html, `pr-14`) || strings.Contains(html, `pr-20`) {
		t.Fatal("alert titles should not rely on fixed right padding to avoid top-right action overlap")
	}
	if strings.Contains(html, "overflow-wrap-anywhere") {
		t.Fatal("alerts should use Tailwind arbitrary overflow-wrap utility, not a non-existent class")
	}
}

func TestPublicationReviewRetryAfterInvalidation(t *testing.T) {
	now := time.Now()
	attempt := models.PublicationAttempt{ID: "send", Finished: &now, Error: "Channel unavailable", Retryable: true}
	a := models.Alert{ID: "draft", DecisionState: models.AlertDecisionApproved, ProcessingState: models.AlertProcessingFailed, Claimant: attempt.ID, ProcessingError: attempt.Error, Publication: &models.AlertPublication{Attempts: []models.PublicationAttempt{attempt}}}
	render := func() string {
		var buf bytes.Buffer
		if err := publicationReview(a, *a.Publication, CardListState{}, models.PublicationReviewOptions{CanRecover: a.CanRetryPublication()}).Render(context.Background(), &buf); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if html := render(); !strings.Contains(html, `value="retry"`) || strings.Count(html, attempt.Error) != 1 {
		t.Fatalf("unexpected retryable failure: %s", html)
	}
	a.Claimant = ""
	a.ProcessingError = "Review invalidated. Create a new proposal."
	html := render()
	if strings.Contains(html, `value="retry"`) || !strings.Contains(html, a.ProcessingError) || !strings.Contains(html, attempt.Error) {
		t.Fatalf("unexpected invalidated review: %s", html)
	}
}

func TestPublicationReviewInvalidContentRequiresEdit(t *testing.T) {
	problem := "X posts are limited to 280 weighted characters."
	for _, failed := range []bool{false, true} {
		a := models.Alert{ID: "post", DecisionState: models.AlertDecisionPending, ProcessingState: models.AlertProcessingUnclaimed, Publication: &models.AlertPublication{}}
		if failed {
			a.DecisionState = models.AlertDecisionApproved
			a.ProcessingState = models.AlertProcessingFailed
			a.ProcessingError = "Nothing was sent."
		}
		var buf bytes.Buffer
		if err := AlertDetailWithState(a, CardListState{}, models.PublicationReviewOptions{CanRecover: failed, ContentError: problem}).Render(t.Context(), &buf); err != nil {
			t.Fatal(err)
		}
		html := buf.String()
		if !strings.Contains(html, problem) || !strings.Contains(html, `value="edit"`) || strings.Contains(html, `value="retry"`) || strings.Contains(html, `value="approve"`) {
			t.Fatalf("unexpected review controls for oversized post (failed=%v)", failed)
		}
	}
}

func TestOrganizationAlertCard(t *testing.T) {
	for _, role := range []string{"admin", "owner", "member"} {
		t.Run(role, func(t *testing.T) {
			p := models.Principal{UserID: "user", OrgID: "default", Role: role}
			a := models.AlertSummary{ID: "org-failure", Scope: models.AlertScopeOrganization, Source: "channel_auth", IdempotencyKey: "channel_auth:support", Title: "Support bot", DecisionState: models.AlertDecisionNotRequired, ProcessingState: models.AlertProcessingNotApplicable}
			var buf bytes.Buffer
			if err := alertRow(a, models.AllProjectsID, CardListState{}).Render(models.WithPrincipal(t.Context(), p), &buf); err != nil {
				t.Fatal(err)
			}
			html := buf.String()
			if !strings.Contains(html, ">Organization<") || !strings.Contains(html, "Mark as read") || strings.Contains(html, "Project scoped") || strings.Contains(html, "data-alert-delete") || !strings.Contains(html, `data-card-select-eligible="false"`) || strings.Contains(html, "/channels#connection-support") != p.IsOrgAdmin() {
				t.Fatal(html)
			}
		})
	}
}

func TestPublicationReviewMultipartProgress(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		state         models.AlertProcessingState
		delivered     int
		finished      *time.Time
		problem, want string
	}{
		{models.AlertProcessingClaimed, 1, nil, "", "1 of 3 parts delivered. Queued to resume automatically."},
		{models.AlertProcessingCompleted, 3, &now, "", "3 of 3 parts delivered."},
		{models.AlertProcessingFailed, 2, &now, "2 of 3 parts delivered. Approval expired.", "2 of 3 parts delivered. Approval expired."},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			attempt := models.PublicationAttempt{DeliveredParts: tc.delivered, TotalParts: 3, Finished: tc.finished, Error: tc.problem}
			a := models.Alert{DecisionState: models.AlertDecisionApproved, ProcessingState: tc.state, ProcessingError: tc.problem, Publication: &models.AlertPublication{Attempts: []models.PublicationAttempt{attempt}}}
			var buf bytes.Buffer
			if err := alertDetailForTest(a).Render(t.Context(), &buf); err != nil {
				t.Fatal(err)
			}
			html := buf.String()
			if strings.Count(html, tc.want) != 1 || strings.Contains(html, "never be resent") || strings.Contains(html, "Retry on next inbox run") || (tc.finished != nil && strings.Contains(html, "Queued to resume")) {
				t.Fatalf("unexpected multipart status: %s", html)
			}
		})
	}
}
