package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

func (s *AlertService) SetChannelMessageRouter(router *ChannelMessageRouter) {
	s.channelRouter = router
}

func (s *AlertService) publications() (persistence.PublicationStore, error) {
	store, ok := s.alertRepo.(persistence.PublicationStore)
	if !ok {
		return nil, errors.New("publication storage unavailable")
	}
	return store, nil
}

func (s *AlertService) PublicationReviewOptions(ctx context.Context, a *models.Alert) models.PublicationReviewOptions {
	var options models.PublicationReviewOptions
	if a == nil || a.Publication == nil {
		return options
	}
	unclaimed := a.ProcessingState == models.AlertProcessingUnclaimed
	if !unclaimed && !a.CanRetryPublication() {
		return options
	}
	var active, editable, current bool
	if store, err := s.publications(); err == nil {
		active, editable, current = store.PublicationReviewAvailability(ctx, a)
	}
	options.SourceInactive = !active
	options.TargetUnavailable = !editable
	options.ReviewStale = !current
	options.CanRecover = !unclaimed && current
	if options.CanRecover || unclaimed {
		options.ContentError = outboundContentError(a.Publication.Target.Platform, a.Publication.Target.TargetKind, a.Body)
	}
	return options
}

func (s *AlertService) ReviewPublication(ctx context.Context, project, id, revision, op, body, subject string) error {
	return s.reviewPublication(ctx, project, id, revision, op, body, subject, nil)
}

func (s *AlertService) reviewPublication(ctx context.Context, project, id, revision, op, body, subject string, reservation *persistence.ActiveLaneTaskAdmission) error {
	if _, bound := AutomationContextFromContext(ctx); bound {
		return authz.ErrDenied
	}
	store, err := s.publications()
	if err != nil {
		return err
	}
	var recipient string
	if op == "approve" || op == "retry" {
		// The write transaction checks this same revision, including the body and target.
		a, err := s.GetByID(ctx, project, id)
		if err != nil {
			return err
		}
		if a == nil || a.Publication == nil || a.Publication.Revision != revision {
			return errors.New("publication changed or unavailable")
		}
		if problem := outboundContentError(a.Publication.Target.Platform, a.Publication.Target.TargetKind, a.Body); problem != "" {
			return errors.New(problem)
		}
		t := a.Publication.Target
		if t.Platform == "discord" && t.TargetKind == "channel" && t.ThreadID == "" && t.ConnectionID != "" && !strings.HasPrefix(t.ConnectionID, "legacy:") {
			r := s.channelRouter
			if r == nil || r.manager == nil || r.connections == nil || r.requireProject(ctx, project, authz.Edit) != nil {
				return authz.ErrDenied
			}
			o, err := r.connections.Resolve(ctx, project, t.Platform, t.ConnectionID)
			if err != nil || o.Assignment == 0 {
				return channel.ErrUnavailable
			}
			actor, _ := models.PrincipalFromContext(ctx)
			o.Principal = actor.UserID
			recipient, err = r.manager.DiscordDMRecipient(ctx, o, t.TargetID)
			if err != nil {
				return err
			}
		}
	}
	if err = store.ReviewPublication(ctx, project, id, revision, op, body, subject, recipient, reservation); err == nil {
		s.publishProjectAlert(project, id)
	}
	return err
}

// RegeneratePublication reruns an ordinary source task. The queued execution
// survives a restart even if the worker never receives the post-commit offer.
func (s *TaskService) RegeneratePublication(ctx context.Context, alerts *AlertService, alert *models.Alert, revision string) error {
	if s.workerSvc == nil || alert == nil || alert.SourceTaskID == nil {
		return errors.New("source task unavailable")
	}
	id := *alert.SourceTaskID
	unlock := persistence.LockTaskLifecycle(id)
	defer unlock()
	if s.workerSvc.IsTaskStopping(id) {
		return ErrTaskStillStopping
	}
	if err := s.requireBoardTask(ctx, id); err != nil {
		return err
	}
	reservation := persistence.ActiveLaneTaskAdmission{Task: models.Task{ID: id}}
	if err := alerts.reviewPublication(ctx, alert.ProjectID, alert.ID, revision, "regenerate", "", "", &reservation); err != nil {
		return err
	}
	if alerts.broadcaster != nil {
		task := reservation.Task
		alerts.broadcaster.Publish(events.TaskEvent{Type: events.TaskBoardUpdated, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Category: string(task.Category), Status: string(task.Status)})
	}
	s.workerSvc.ClearCancellationRequested(id)
	s.resumeGoalStoppedByUser(context.WithoutCancel(ctx), id, "user")
	s.workerSvc.SubmitReserved(reservation.Task, reservation.ExecutionID)
	return nil
}

// Use the versioned graph for both capacity planning and execution. A task's
// prompt or model assignment cannot opt it out of model capacity limits.
func (w *WorkerService) publishingInbox(ctx context.Context, project string, ac models.AutomationContext) (bool, error) {
	if ac.ProjectID != project || w.automationRepo == nil {
		return false, nil
	}
	for _, b := range ac.Bindings {
		node, err := w.automationRepo.GetConnectedNodeByRole(ctx, project, b.AutomationID, b.VersionID, b.NodeID, "publish_to_channel", true)
		if err != nil {
			return false, err
		}
		if node != nil {
			if len(ac.Bindings) != 1 {
				return false, errors.New("publishing requires an Approved Inbox dispatch")
			}
			return true, nil
		}
	}
	return false, nil
}

// Called after the existing worker's dispatch claim and run-as checks, before
// any agent lifecycle hooks. CompleteDispatch terminalizes the scheduled task.
func (w *WorkerService) runNativeSchedule(ctx context.Context, task models.Task) (bool, error) {
	ac, ok := AutomationContextFromContext(ctx)
	if !ok {
		return false, nil
	}
	native, err := w.publishingInbox(ctx, task.ProjectID, ac)
	if err != nil {
		return true, err
	}
	if !native {
		return false, nil
	}
	if preparedAutomationExecutionID(ctx) == "" || w.llmSvc == nil || w.llmSvc.alertSvc == nil {
		return true, errors.New("publishing requires an Approved Inbox dispatch")
	}
	return true, w.llmSvc.alertSvc.deliverPublications(ctx, w.llmSvc.channelMessageRouter, task.ProjectID, ac.Bindings[0])
}

func (s *AlertService) reconcileExpiredPublications(ctx context.Context, now time.Time) error {
	store, err := s.publications()
	if err != nil {
		return err
	}
	recovered, err := store.ReconcileExpiredPublications(ctx, now)
	for _, alert := range recovered {
		s.publish(alert)
	}
	return err
}

func (s *AlertService) deliverPublications(ctx context.Context, router *ChannelMessageRouter, project string, b models.AutomationBinding) error {
	store, err := s.publications()
	if err != nil {
		return err
	}
	ids, err := store.ReadyPublications(ctx, project, b)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		a, err := store.BeginPublication(ctx, project, id, b)
		if err != nil {
			return err
		}
		s.publishProjectAlert(project, id)
		if a == nil {
			continue
		}
		p := a.Publication
		t := p.Target
		problem := ""
		retryable := false
		result := SendMessageResult{}
		reviewCtx := withChannelActor(ctx, p.ApprovedBy)
		// A queued approval may predate content validation at review time.
		switch validation := outboundContentError(t.Platform, t.TargetKind, a.Body); {
		case validation != "":
			problem, retryable = validation, true
		case ctx.Err() != nil || router == nil:
			problem = "Delivery did not start. Check Channels and retry."
			retryable = true
		case router.requireProject(reviewCtx, project, authz.Edit) != nil || router.requireProject(ctx, project, authz.Edit) != nil:
			problem = "Delivery blocked by current project permissions."
			retryable = true
		case !store.PublicationStillCurrent(ctx, a):
			problem = "Delivery stopped before sending. The approved version, account or destination could not be verified. Review a fresh proposal."
		default:
			target := ChannelTarget{
				ConnectionID: t.ConnectionID, ProjectID: project, Platform: t.Platform, TargetKind: t.TargetKind,
				TargetID: t.TargetID, ThreadID: t.ThreadID,
			}
			result = router.WithAuditContext("automation", p.ApprovedBy).SendDirectTarget(persistence.WithPublication(ctx, a), project, target, SendMessageRequest{Message: a.Body, Subject: p.Subject})
			if result.Queued {
				// The queued attempt now includes the confirmed part count.
				s.publishProjectAlert(project, id)
				continue
			}
			if !result.OK {
				if result.deliveryReport {
					problem = result.Error
					retryable = result.SafeToRetry && result.MessageID == ""
				} else if result.SafeToRetry && result.MessageID == "" {
					problem = "Nothing was sent. Check channel configuration and message requirements before retrying. Changes to the message or account require a fresh review."
					retryable = true
				} else {
					problem = "Delivery unconfirmed. Inspect the provider before taking further action. Automatic retry is blocked."
				}
			}
		}
		if err := store.FinishPublication(context.WithoutCancel(ctx), project, id, a.Claimant, result.MessageID, problem, retryable); err != nil {
			return fmt.Errorf("recording publication result: %w", err)
		}
		s.publishProjectAlert(project, id)
	}
	return nil
}

// Restrict registry actions at the final merged executor too. Tool definitions
// alone are not an authorization boundary for untrusted research results.
func (s *LLMService) publicationTask(ctx context.Context, task *models.Task) bool {
	ac, ok := AutomationContextFromContext(ctx)
	if !ok || ac.ProjectID != task.ProjectID || s.automationRepo == nil {
		return false
	}
	for _, b := range ac.Bindings {
		if !strings.HasPrefix(task.CreatedVia, "automation:"+b.AutomationID+":") {
			continue
		}
		metadata, err := s.automationRepo.GetAutomationGraphMetadata(ctx, task.ProjectID, b.AutomationID, b.VersionID)
		if err != nil {
			return true
		}
		if metadata == nil || metadata.CandidateJSON == "" {
			continue
		}
		var candidate models.AutomationDraftCandidate
		if json.Unmarshal([]byte(metadata.CandidateJSON), &candidate) != nil {
			return true
		}
		key := strings.TrimPrefix(task.CreatedVia, "automation:"+b.AutomationID+":")
		source, found := findDraftNode(candidate, key)
		if !found {
			continue
		}
		if source.Role == "native_inbox" {
			return automationTargetByRole(candidate, key, "publish_to_channel") != nil
		}
		publisher := publicationTargetForTask(candidate, key)
		if publisher == nil {
			continue
		}
		if router := s.channelMessageRouter; publisher.Config["destination_mode"] != "matching" && router != nil && router.targets != nil {
			targets, err := router.targets.ListByProject(ctx, task.ProjectID)
			if err == nil {
				for _, target := range targets {
					if target.ID == publisher.Config["destination"] && target.ProjectID == task.ProjectID {
						task.Prompt += "\nDestination platform for this draft: " + target.Platform
						break
					}
				}
			}
		}
		return true
	}
	return false
}

func publicationTargetForTask(candidate models.AutomationDraftCandidate, key string) *models.AutomationDraftNode {
	var next *models.AutomationDraftNode
	for _, role := range []string{"create_notification", "native_approval", "native_inbox", "publish_to_channel"} {
		next = automationTargetByRole(candidate, key, role)
		if next == nil {
			return nil
		}
		key = next.Key
	}
	return next
}

func restrictPublicationTools(tools *llmcontracts.RuntimeTools) {
	if tools == nil {
		return
	}
	allowed := func(name string) bool {
		name = strings.ToLower(strings.TrimSpace(name))
		switch name {
		case "create_alert", "create_notification", "list_alerts", "get_alert", "list_existing_automation_notifications", "list_tasks", "view_task_thread", "view_pulse", "github_get_issue", "list_capabilities":
			return true
		}
		return chatcontrol.Get(name) == nil
	}
	defs := tools.Definitions[:0]
	for _, d := range tools.Definitions {
		if allowed(d.Name) {
			defs = append(defs, d)
		}
	}
	tools.Definitions = defs
	base := tools.Executor
	tools.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		if !allowed(name) || base == nil {
			return "", true, false, authz.ErrDenied
		}
		return base(ctx, name, input)
	}
}
