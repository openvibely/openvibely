package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type AlertService struct {
	channelRouter *ChannelMessageRouter
	alertRepo     persistence.AlertStore
	broadcaster   *events.Broadcaster
}

func NewAlertService(alertRepo persistence.AlertStore, broadcaster *events.Broadcaster) *AlertService {
	return &AlertService{alertRepo: alertRepo, broadcaster: broadcaster}
}

func (s *AlertService) publish(a *models.Alert) {
	if s.broadcaster == nil || a == nil {
		return
	}
	s.broadcaster.Publish(events.TaskEvent{Type: events.AlertCreated, ProjectID: a.ProjectID, AlertID: a.ID})
}

func (s *AlertService) publishProjectAlert(projectID, alertID string) {
	s.publish(&models.Alert{ProjectID: projectID, ID: alertID})
}

func (s *AlertService) Create(ctx context.Context, a *models.Alert) error {
	if err := s.alertRepo.Create(ctx, a); err != nil {
		return fmt.Errorf("creating alert: %w", err)
	}
	if a.ID == "" { // No eligible followers.
		return nil
	}
	applog.Infof("[alert-svc] created alert id=%s project=%s type=%s", a.ID, a.ProjectID, a.Type)
	s.publish(a)
	return nil
}

func (s *AlertService) CreateActionable(ctx context.Context, a *models.Alert) (*models.Alert, error) {
	if a == nil {
		return nil, fmt.Errorf("alert is required")
	}
	a.Scope = models.AlertScopeProject
	a.DecisionState = models.AlertDecisionPending
	a.ProcessingState = models.AlertProcessingUnclaimed
	if strings.TrimSpace(a.Source) == "" {
		a.Source = "agent"
	}
	if automationContext, ok := AutomationContextFromContext(ctx); ok && automationContext.ProjectID == a.ProjectID {
		a.AutomationContext = &automationContext
		if _, executionID, executionOK := AutomationExecutionFromContext(ctx); executionOK {
			a.ExecutionID = &executionID
		}
	}
	created, err := s.alertRepo.CreateIdempotent(ctx, a)
	if err != nil {
		return nil, err
	}
	*a = *created
	s.publish(created)
	return created, nil
}

func (s *AlertService) GetByID(ctx context.Context, projectID, id string) (*models.Alert, error) {
	return s.alertRepo.GetByIDForProject(ctx, projectID, id)
}

// GetByIDAdmin is explicit unscoped administrative visibility. Runtime and HTTP paths must not call it.
func (s *AlertService) GetByIDAdmin(ctx context.Context, id string) (*models.Alert, error) {
	return s.alertRepo.GetByIDAdmin(ctx, id)
}

func (s *AlertService) CreateTaskFailedAlert(ctx context.Context, projectID, taskID, executionID, taskTitle, errMsg string) error {
	a := &models.Alert{ProjectID: projectID, TaskID: &taskID, ExecutionID: &executionID, SourceTaskID: &taskID,
		Type: models.AlertTaskFailed, Severity: models.SeverityError, Title: fmt.Sprintf("Task failed: %s", taskTitle),
		Message: errMsg, Body: errMsg, Source: "task_execution", IdempotencyKey: "task-event:failed:" + executionID}
	return s.Create(ctx, a)
}

func (s *AlertService) CreateTaskNeedsFollowupAlert(ctx context.Context, projectID, taskID, executionID, taskTitle, reason string) error {
	a := &models.Alert{ProjectID: projectID, TaskID: &taskID, ExecutionID: &executionID, SourceTaskID: &taskID,
		Type: models.AlertTaskNeedsFollowup, Severity: models.SeverityWarning, Title: fmt.Sprintf("Follow-up needed: %s", taskTitle),
		Message: reason, Body: reason, Source: "task_execution", IdempotencyKey: "task-event:needs-followup:" + executionID}
	return s.Create(ctx, a)
}

func (s *AlertService) ListByProject(ctx context.Context, projectID string, limit int) ([]models.Alert, error) {
	return s.alertRepo.ListByProject(ctx, projectID, limit)
}

func (s *AlertService) ListSummariesByProject(ctx context.Context, projectID string, limit int) ([]models.AlertSummary, error) {
	return s.alertRepo.ListSummariesByProject(ctx, projectID, limit)
}

// ListSummariesPage returns one bounded, project-scoped notification page.
func (s *AlertService) ListSummariesPage(ctx context.Context, projectID string, filter models.AlertListFilter) ([]models.AlertSummary, error) {
	return s.alertRepo.ListFilteredSummaries(ctx, projectID, filter)
}

func (s *AlertService) ListFiltered(ctx context.Context, projectID string, filter models.AlertListFilter) ([]models.Alert, error) {
	return s.alertRepo.ListFiltered(ctx, projectID, filter)
}

func (s *AlertService) ListFilteredSummariesForRuntime(ctx context.Context, projectID string, filter models.AlertListFilter) ([]models.AlertSummary, error) {
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound {
		return s.alertRepo.ListFilteredSummaries(ctx, projectID, filter)
	}
	if automationContext.ProjectID != projectID {
		return nil, fmt.Errorf("alert Automation project mismatch")
	}
	bindings, err := s.alertRepo.NativeInboxBindings(ctx, automationContext)
	if err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		items, err := s.alertRepo.ListFilteredSummaries(ctx, projectID, filter)
		// Project reporting receives only published copy and delivery references.
		for i, item := range items {
			if !item.IsPublication {
				continue
			}
			items[i].Message = ""
			if item.ProcessingState != models.AlertProcessingCompleted {
				continue
			}
			a, e := s.GetByID(ctx, projectID, item.ID)
			if e != nil {
				return nil, e
			}
			if a == nil || a.Publication == nil || len(a.Publication.Attempts) == 0 {
				continue
			}
			p := a.Publication
			last := p.Attempts[len(p.Attempts)-1]
			items[i].Message = fmt.Sprintf("%s %s • %v • %s • %.2000s", p.Target.Platform, last.MessageID, last.Finished, p.Subject, a.Body)
		}
		return items, err
	}
	filter.AutomationInboxBindings = bindings
	filter.ImplementationInboxOnly = true
	return s.alertRepo.ListFilteredSummaries(ctx, projectID, filter)
}

func (s *AlertService) ListExistingAutomationNotificationSummariesForRuntime(ctx context.Context, projectID string, filter models.AlertListFilter) ([]models.AlertSummary, error) {
	if s == nil || s.alertRepo == nil {
		return nil, fmt.Errorf("alert service not available")
	}
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound {
		return nil, fmt.Errorf("Automation context is required to list existing Automation notifications")
	}
	if automationContext.ProjectID != projectID {
		return nil, fmt.Errorf("alert Automation project mismatch")
	}
	seen := map[string]bool{}
	bindings := make([]models.AutomationBinding, 0, len(automationContext.Bindings))
	for _, binding := range automationContext.Bindings {
		automationID := strings.TrimSpace(binding.AutomationID)
		if automationID == "" || seen[automationID] {
			continue
		}
		seen[automationID] = true
		binding.AutomationID = automationID
		bindings = append(bindings, binding)
	}
	if len(bindings) == 0 {
		return []models.AlertSummary{}, nil
	}
	filter.AutomationInboxBindings = bindings
	return s.alertRepo.ListFilteredSummaries(ctx, projectID, filter)
}

func (s *AlertService) RequireAutomationNotificationOwnership(ctx context.Context, projectID, alertID string) error {
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound {
		return nil
	}
	if automationContext.ProjectID != projectID {
		return fmt.Errorf("alert Automation project mismatch")
	}
	owned, err := s.alertRepo.AlertOwnedByAutomation(ctx, projectID, alertID, automationContext.Bindings)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("notification is not owned by this Automation")
	}
	return nil
}

func (s *AlertService) RequireAutomationInboxOwnership(ctx context.Context, projectID, alertID string) error {
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound {
		return nil
	}
	if automationContext.ProjectID != projectID {
		return fmt.Errorf("alert Automation project mismatch")
	}
	bindings, err := s.alertRepo.NativeInboxBindings(ctx, automationContext)
	if err != nil {
		return err
	}
	owned, err := s.alertRepo.AlertOwnedByAutomation(ctx, projectID, alertID, bindings)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("notification is not owned by this Automation inbox")
	}
	if err := s.alertRepo.RebindAlertToAutomationInbox(ctx, projectID, alertID, bindings); err != nil {
		return fmt.Errorf("projecting notification onto the current Automation graph: %w", err)
	}
	return nil
}

func (s *AlertService) CountPending(ctx context.Context, projectID string) (int, error) {
	return s.alertRepo.CountPending(ctx, projectID)
}

func (s *AlertService) CountUnread(ctx context.Context, projectID string) (int, error) {
	return s.alertRepo.CountUnread(ctx, projectID)
}

func (s *AlertService) notifyOrganizationReceipt(ctx context.Context) {
	if p, ok := models.PrincipalFromContext(ctx); ok && s.broadcaster != nil && p.UserID != "" {
		s.broadcaster.PublishOrganizationAlertsChanged(p.OrgID, p.UserID)
	}
}

func (s *AlertService) MarkRead(ctx context.Context, projectID, id string) error {
	if strings.HasPrefix(id, "org-") {
		if err := s.alertRepo.MarkRead(ctx, projectID, id); err != nil {
			return err
		}
		s.notifyOrganizationReceipt(ctx)
		return nil
	}
	owners, err := s.alertChangeOwners(ctx, projectID, []string{id})
	if err != nil {
		return err
	}

	if err := s.alertRepo.MarkRead(ctx, projectID, id); err != nil {
		return err
	}
	for _, owner := range owners {
		s.publishProjectAlert(owner, id)
	}
	return nil
}

func (s *AlertService) MarkReadBulk(ctx context.Context, projectID string, ids []string) error {
	owners, err := s.alertChangeOwners(ctx, projectID, ids)
	if err != nil {
		return err
	}

	if err := s.alertRepo.MarkReadBulk(ctx, projectID, ids); err != nil {
		return err
	}
	for _, owner := range owners {
		s.publishProjectAlert(owner, "")
	}
	return nil
}

func (s *AlertService) MarkAllRead(ctx context.Context, projectID string) error {
	owners, err := s.alertChangeOwners(ctx, projectID, nil)
	if err != nil {
		return err
	}

	if err := s.alertRepo.MarkAllRead(ctx, projectID); err != nil {
		return err
	}
	s.notifyOrganizationReceipt(ctx)
	for _, owner := range owners {
		s.publishProjectAlert(owner, "")
	}
	return nil
}

func (s *AlertService) Delete(ctx context.Context, projectID, id string) error {
	owners, err := s.alertChangeOwners(ctx, projectID, []string{id})
	if err != nil {
		return err
	}

	if err := s.alertRepo.Delete(ctx, projectID, id); err != nil {
		return err
	}
	for _, owner := range owners {
		s.publishProjectAlert(owner, id)
	}
	return nil
}

func (s *AlertService) DeleteBulk(ctx context.Context, projectID string, ids []string) error {
	owners, err := s.alertChangeOwners(ctx, projectID, ids)
	if err != nil {
		return err
	}

	if err := s.alertRepo.DeleteBulk(ctx, projectID, ids); err != nil {
		return err
	}
	for _, owner := range owners {
		s.publishProjectAlert(owner, "")
	}
	return nil
}

func (s *AlertService) DeleteAll(ctx context.Context, projectID string) error {
	owners, err := s.alertChangeOwners(ctx, projectID, nil)
	if err != nil {
		return err
	}

	if err := s.alertRepo.DeleteAll(ctx, projectID); err != nil {
		return fmt.Errorf("deleting all alerts: %w", err)
	}
	if s.broadcaster != nil {
		for _, owner := range owners {
			s.publishProjectAlert(owner, "")
		}
	}
	return nil
}

func (s *AlertService) SetDecision(ctx context.Context, projectID, id string, state models.AlertDecisionState) error {
	a, err := s.GetByID(ctx, projectID, id)
	if err != nil {
		return err
	}
	if a != nil && a.Source == "project_computer" {
		return errors.New("review this request in the task computer panel")
	}
	owners, err := s.alertChangeOwners(ctx, projectID, []string{id})
	if err != nil {
		return err
	}

	if err := s.alertRepo.SetDecision(ctx, projectID, id, state); err != nil {
		return err
	}
	for _, owner := range owners {
		s.publishProjectAlert(owner, id)
	}
	return nil
}

func (s *AlertService) ClaimApproved(ctx context.Context, projectID, id, claimant string, lease time.Duration) (*models.Alert, error) {
	a, err := s.alertRepo.ClaimApproved(ctx, projectID, id, claimant, lease)
	if err != nil {
		return nil, err
	}
	s.publish(a)
	return a, nil
}

func (s *AlertService) ReleaseClaim(ctx context.Context, projectID, id, claimant string) error {
	if err := s.alertRepo.ReleaseClaim(ctx, projectID, id, claimant); err != nil {
		return err
	}
	s.publishProjectAlert(projectID, id)
	return nil
}

func (s *AlertService) LinkImplementationTask(ctx context.Context, projectID, id, claimant, taskID string) error {
	if err := s.alertRepo.LinkImplementationTask(ctx, projectID, id, claimant, taskID); err != nil {
		return err
	}
	s.publishProjectAlert(projectID, id)
	return nil
}

func (s *AlertService) CreateImplementationTask(ctx context.Context, projectID, id, claimant string, input models.AlertImplementationTaskInput) (*models.Task, error) {
	task, err := s.alertRepo.CreateImplementationTask(ctx, projectID, id, claimant, input)
	if err != nil {
		return nil, err
	}
	s.publishProjectAlert(projectID, id)
	return task, nil
}

func (s *AlertService) MarkProcessing(ctx context.Context, projectID, id, claimant string, state models.AlertProcessingState, message string) error {
	if err := s.alertRepo.MarkProcessing(ctx, projectID, id, claimant, state, message); err != nil {
		return err
	}
	s.publishProjectAlert(projectID, id)
	return nil
}

// CreateAccountUsageAlert emits an operational notification once, including on
// retries after a monitor restart. Monitoring serializes writers with its lease.
func (s *AlertService) CreateAccountUsageAlert(ctx context.Context, a *models.Alert, link string) error {
	return s.createOperationalAlert(ctx, a, "account_usage", link)
}

func (s *AlertService) createOperationalAlert(ctx context.Context, a *models.Alert, source, link string) error {
	existing, err := s.alertRepo.GetByIdempotencyKey(ctx, a.ProjectID, a.IdempotencyKey)
	if err != nil && !errors.Is(err, persistence.ErrAlertNotFound) {
		return err
	}
	if existing != nil {
		return nil
	}
	if err := s.alertRepo.Create(ctx, a); err != nil {
		return err
	}
	if s.broadcaster != nil {
		s.broadcaster.Publish(events.TaskEvent{Type: events.AlertCreated, ProjectID: a.ProjectID, AlertID: a.ID, AlertSource: source, AlertTitle: a.Title, AlertSeverity: string(a.Severity), AlertURL: link})
	}
	return nil
}

func (s *AlertService) clearOperationalAlert(ctx context.Context, project, key, source string) error {
	a, err := s.alertRepo.GetByIdempotencyKey(ctx, project, key)
	if errors.Is(err, persistence.ErrAlertNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if a == nil || a.Source != source {
		return nil
	}
	return s.Delete(ctx, project, a.ID)
}

// Capture owners before deletion so individual project subscribers also refresh.
func (s *AlertService) alertChangeOwners(ctx context.Context, projectID string, ids []string) ([]string, error) {
	if !models.IsAggregateProject(projectID) || s.broadcaster == nil {
		return []string{projectID}, nil
	}
	return s.alertRepo.ListOwnerProjectIDs(ctx, projectID, ids)
}

func (s *AlertService) FirstUnavailableMention(ctx context.Context, projectID string, people []models.MentionPerson) (string, error) {
	return s.alertRepo.FirstUnavailableMention(ctx, projectID, people)
}

func (s *AlertService) ListMentionPeople(ctx context.Context, projectID, search string) ([]models.MentionPerson, error) {
	return s.alertRepo.ListMentionPeople(ctx, projectID, search)
}

func (s *AlertService) TaskSubscribed(ctx context.Context, taskID string) (bool, error) {
	return s.alertRepo.TaskSubscribed(ctx, taskID)
}
func (s *AlertService) SetTaskSubscribed(ctx context.Context, taskID string, subscribed bool) error {
	return s.alertRepo.SetTaskSubscribed(ctx, taskID, subscribed)
}
