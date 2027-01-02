package models

import "time"

type ThreadInputMode string

const (
	ThreadInputModeQueued   ThreadInputMode = "queued"
	ThreadInputModeSteering ThreadInputMode = "steering"
)

type ThreadInputStatus string

const (
	ThreadInputPending   ThreadInputStatus = "pending"
	ThreadInputApplied   ThreadInputStatus = "applied"
	ThreadInputCancelled ThreadInputStatus = "cancelled"
)

type ThreadInputScope string

const (
	ThreadInputScopeChat ThreadInputScope = "chat"
	ThreadInputScopeTask ThreadInputScope = "task_thread"
)

// ActorUserID preserves the original author when a queued message is applied.
func (i ThreadInput) ActorUserID() string {
	if i.Source == TaskOriginSystemAgent || i.OriginAgent != "" {
		return ""
	}
	return i.AuthorUserID
}

type ThreadInput struct {
	// Viewer-specific hint for pending lists and queue conversions. The owning
	// server resolves the author because a remote user may have a different ID.
	IsAuthor bool `json:"is_author,omitempty"`
	// Server-derived, insert-only context for steers that may become follow-ups.
	SteeringAutomation *AutomationContext `json:"-"`
	// Transient. Only the human approval handler sets this in-process.
	ApprovedAlertID string `json:"-"`
	ConnectionID    string `json:"connection_id,omitempty"`
	// BindActiveTurn is an insert-only option for new messages. Explicitly
	// guarded inputs (such as steering retries) retain their original turn.
	BindActiveTurn         bool              `json:"bind_active_turn,omitempty"`
	GoalID                 string            `json:"goal_id,omitempty"`
	AuthorUserID           string            `json:"author_user_id,omitempty"`
	AuthorName             string            `json:"author_name,omitempty"`
	ReasoningEffort        string            `json:"reasoning_effort,omitempty"`
	ScheduleTimezone       string            `json:"schedule_timezone,omitempty"`
	ServiceTier            string            `json:"service_tier,omitempty"`
	ID                     string            `json:"id"`
	Scope                  ThreadInputScope  `json:"scope"`
	ProjectID              string            `json:"project_id"`
	TaskID                 string            `json:"task_id"`
	RunExecutionID         string            `json:"run_execution_id"`
	AgentConfigID          string            `json:"agent_config_id"`
	InputMode              ThreadInputMode   `json:"input_mode"`
	InputStatus            ThreadInputStatus `json:"input_status"`
	TurnID                 string            `json:"turn_id"`
	ExpectedTurnID         string            `json:"expected_turn_id"`
	Content                string            `json:"content"`
	AttachmentSessionID    string            `json:"attachment_session_id"`
	QueuePosition          int64             `json:"queue_position"`
	ChatMode               ChatMode          `json:"chat_mode"`
	Source                 string            `json:"source"`
	OriginAgent            string            `json:"origin_agent"`
	RetrySourceExecutionID string            `json:"retry_source_execution_id"`
	TelegramUserID         int64             `json:"telegram_user_id"`
	TelegramChatID         int64             `json:"telegram_chat_id"`
	SlackTeamID            string            `json:"slack_team_id"`
	SlackChannelID         string            `json:"slack_channel_id"`
	SlackThreadTS          string            `json:"slack_thread_ts"`
	SlackUserID            string            `json:"slack_user_id"`
	EmailFrom              string            `json:"email_from"`
	EmailMessageID         string            `json:"email_message_id"`
	EmailReferences        string            `json:"email_references"`
	EmailSubject           string            `json:"email_subject"`
	EmailSessionKey        string            `json:"email_session_key"`
	DiscordChannelID       string            `json:"discord_channel_id"`
	DiscordThreadID        string            `json:"discord_thread_id"`
	DiscordMessageID       string            `json:"discord_message_id"`
	DiscordUserID          string            `json:"discord_user_id"`
	XAccountID             string            `json:"x_account_id"`
	XConversationID        string            `json:"x_conversation_id"`
	XReplyToTweetID        string            `json:"x_reply_to_tweet_id"`
	XUserID                string            `json:"x_user_id"`
	XUsername              string            `json:"x_username"`
	CreatedAt              time.Time         `json:"created_at"`
	UpdatedAt              time.Time         `json:"updated_at"`
	AppliedAt              *time.Time        `json:"applied_at"`
	ProviderSteeringState  string            `json:"provider_steering_state,omitempty"`
}
