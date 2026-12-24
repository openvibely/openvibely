package models

import "time"

type AlertType string

const (
	AlertTaskFailed        AlertType = "task_failed"
	AlertTaskNeedsFollowup AlertType = "task_needs_followup"
	AlertCustom            AlertType = "custom"
)

type AlertScope string

const AlertScopeProject AlertScope = "project"

// AlertAutomationProvenanceMetadataKey identifies server-owned Automation routing metadata.
// Runtime creation overwrites any model-supplied value at this key.
const AlertAutomationProvenanceMetadataKey = "openvibely_automation_provenance"

// AlertManualResponseKey is written by the server when no saved reply target matches.
const AlertManualResponseKey = "openvibely_manual_response"

func (a Alert) ManualResponse() bool {
	return a.Publication == nil && a.Metadata[AlertManualResponseKey] == true && a.ProcessingState == AlertProcessingNotApplicable
}

type AlertDecisionState string

const (
	AlertDecisionNotRequired AlertDecisionState = "not_required"
	AlertDecisionPending     AlertDecisionState = "pending"
	AlertDecisionApproved    AlertDecisionState = "approved"
	AlertDecisionRejected    AlertDecisionState = "rejected"
	AlertDecisionDismissed   AlertDecisionState = "dismissed"
)

type AlertProcessingState string

const (
	AlertProcessingNotApplicable            AlertProcessingState = "not_applicable"
	AlertProcessingUnclaimed                AlertProcessingState = "unclaimed"
	AlertProcessingClaimed                  AlertProcessingState = "claimed"
	AlertProcessingImplementationTaskLinked AlertProcessingState = "implementation_task_linked"
	AlertProcessingCompleted                AlertProcessingState = "completed"
	AlertProcessingFailed                   AlertProcessingState = "failed"
)

type AlertSeverity string

const (
	SeverityInfo    AlertSeverity = "info"
	SeverityWarning AlertSeverity = "warning"
	SeverityError   AlertSeverity = "error"
)

type Alert struct {
	Publication          *AlertPublication    `json:"publication,omitempty"`
	ID                   string               `json:"id"`
	ProjectID            string               `json:"project_id"`
	Scope                AlertScope           `json:"scope"`
	TaskID               *string              `json:"task_id,omitempty"`
	ExecutionID          *string              `json:"execution_id,omitempty"`
	SourceTaskID         *string              `json:"source_task_id,omitempty"`
	Type                 AlertType            `json:"type"`
	Severity             AlertSeverity        `json:"severity"`
	Title                string               `json:"title"`
	Message              string               `json:"message"`
	Body                 string               `json:"body"`
	Source               string               `json:"source"`
	Metadata             map[string]any       `json:"metadata"`
	IdempotencyKey       string               `json:"idempotency_key,omitempty"`
	DecisionState        AlertDecisionState   `json:"decision_state"`
	DecidedAt            *time.Time           `json:"decided_at,omitempty"`
	ProcessingState      AlertProcessingState `json:"processing_state"`
	Claimant             string               `json:"claimant,omitempty"`
	ClaimedAt            *time.Time           `json:"claimed_at,omitempty"`
	ClaimExpiresAt       *time.Time           `json:"claim_expires_at,omitempty"`
	ImplementationTaskID *string              `json:"implementation_task_id,omitempty"`
	ProcessingError      string               `json:"processing_error,omitempty"`
	IsRead               bool                 `json:"is_read"`
	CreatedAt            time.Time            `json:"created_at"`
	UpdatedAt            time.Time            `json:"updated_at"`
	AutomationContext    *AutomationContext   `json:"-"`
}

// AlertSummary is the bounded runtime/list projection for notification triage.
// Full body text and structured metadata are intentionally available only from
// Alert detail lookups.
type AlertSummary struct {
	IsPublication        bool                 `json:"is_publication,omitempty"`
	ID                   string               `json:"id"`
	ProjectID            string               `json:"project_id"`
	Scope                AlertScope           `json:"scope"`
	TaskID               *string              `json:"task_id,omitempty"`
	ExecutionID          *string              `json:"execution_id,omitempty"`
	SourceTaskID         *string              `json:"source_task_id,omitempty"`
	Type                 AlertType            `json:"type"`
	Severity             AlertSeverity        `json:"severity"`
	Title                string               `json:"title"`
	Message              string               `json:"message"`
	Source               string               `json:"source"`
	IdempotencyKey       string               `json:"idempotency_key,omitempty"`
	DecisionState        AlertDecisionState   `json:"decision_state"`
	DecidedAt            *time.Time           `json:"decided_at,omitempty"`
	ProcessingState      AlertProcessingState `json:"processing_state"`
	Claimant             string               `json:"claimant,omitempty"`
	ClaimedAt            *time.Time           `json:"claimed_at,omitempty"`
	ClaimExpiresAt       *time.Time           `json:"claim_expires_at,omitempty"`
	ImplementationTaskID *string              `json:"implementation_task_id,omitempty"`
	ProcessingError      string               `json:"processing_error,omitempty"`
	IsRead               bool                 `json:"is_read"`
	CreatedAt            time.Time            `json:"created_at"`
	UpdatedAt            time.Time            `json:"updated_at"`
}

type AlertListFilter struct {
	DecisionState            AlertDecisionState
	ProcessingState          AlertProcessingState
	Type                     AlertType
	Severity                 AlertSeverity
	Source                   string
	Read                     *bool
	Sort                     string
	ImplementationTaskLinked *bool
	AutomationInboxBindings  []AutomationBinding
	ImplementationInboxOnly  bool
	Search                   string
	Limit                    int
	Offset                   int
}

type AlertImplementationTaskInput struct {
	Title    string  `json:"title"`
	Prompt   string  `json:"prompt"`
	Goal     string  `json:"goal"`
	Priority int     `json:"priority"`
	Tag      TaskTag `json:"tag"`
	AgentID  string  `json:"agent_id,omitempty"`
}

// AlertPublication is server-owned. No tool-supplied metadata selects an action or destination.
type AlertPublication struct {
	DiscordRecipient string               `json:"discord_recipient,omitempty"`
	ScheduledSource  bool                 `json:"scheduled_source,omitempty"`
	AutomationID     string               `json:"automation_id"`
	AutomationName   string               `json:"automation_name"`
	VersionID        string               `json:"version_id"`
	InboxID          string               `json:"inbox_id"`
	NodeID           string               `json:"node_id"`
	Target           ChannelTarget        `json:"target"`
	Account          string               `json:"account"`
	Subject          string               `json:"subject"`
	Revision         string               `json:"revision"`
	ApprovedBy       string               `json:"approved_by,omitempty"`
	Attempts         []PublicationAttempt `json:"attempts,omitempty"`
}

type PublicationAttempt struct {
	InvocationID string     `json:"invocation_id,omitempty"`
	ID           string     `json:"id"`
	Started      time.Time  `json:"started"`
	Finished     *time.Time `json:"finished,omitempty"`
	MessageID    string     `json:"message_id,omitempty"`
	Error        string     `json:"error,omitempty"`
	Retryable    bool       `json:"retryable,omitempty"`
}

// CanRetryPublication requires the current failure to belong to the last send.
// Requeueing clears the claim, so a later invalid review cannot reuse it.
func (a Alert) CanRetryPublication() bool {
	if a.Publication == nil || a.DecisionState != AlertDecisionApproved || a.ProcessingState != AlertProcessingFailed || a.Claimant == "" || len(a.Publication.Attempts) == 0 {
		return false
	}
	attempts := a.Publication.Attempts
	last := attempts[len(attempts)-1]
	return last.ID == a.Claimant && last.Finished != nil && last.Retryable && last.MessageID == "" && last.Error != "" && last.Error == a.ProcessingError
}

// PublicationReviewOptions describes the actions available when rendering a draft.
type PublicationReviewOptions struct {
	SourceInactive    bool
	TargetUnavailable bool
	ReviewStale       bool
	CanRecover        bool
	ContentError      string
}
