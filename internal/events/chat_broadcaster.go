package events

import "encoding/json"

// ChatEventType represents the type of chat event
type ChatEventType string

const (
	ChatHistoryCleared ChatEventType = "chat_history_cleared"
	// ChatNewMessage is sent when a new chat message arrives (from Telegram, web, or API)
	ChatNewMessage ChatEventType = "chat_new_message"
	// ChatResponseDone is sent when the AI response is complete
	ChatResponseDone ChatEventType = "chat_response_done"
	// ChatTurnSteered is sent when a steering message is saved for the active turn.
	ChatTurnSteered ChatEventType = "chat_turn_steered"
	// ChatThreadInputApplied is sent when a queued/steering row is consumed by a running turn.
	ChatThreadInputApplied ChatEventType = "chat_thread_input_applied"
	// ChatThreadInputEdited updates a pending queued or steering message.
	ChatThreadInputEdited ChatEventType = "chat_thread_input_edited"
	// ChatThreadInputCancelled is sent when a pending queued/steering row is cancelled.
	ChatThreadInputCancelled ChatEventType = "chat_thread_input_cancelled"
	// ChatUserInputRequested is sent when a runtime tool call is waiting for a Chat-page answer.
	ChatUserInputRequested ChatEventType = "chat_user_input_requested"
	// ChatUserInputResolved is sent when a Chat-page answer resolves a runtime tool call.
	ChatUserInputResolved ChatEventType = "chat_user_input_resolved"
)

// ChatEvent represents a chat event for real-time updates
type ChatEvent struct {
	AudienceOrgID   string                 `json:"-"`
	ActorUserID     string                 `json:"actor_user_id,omitempty" remote:"raw"` // verified actor on the originating server
	AudienceUserID  string                 `json:"-"`
	RemoteUserID    string                 `json:"-"` // local owner of the remote socket that delivered the event
	Type            ChatEventType          `json:"type"`
	ProjectID       string                 `json:"project_id"`
	ExecID          string                 `json:"exec_id"`
	TaskID          string                 `json:"task_id,omitempty"`
	Message         string                 `json:"message,omitempty"`
	AuthorName      string                 `json:"author_name,omitempty"`
	Source          string                 `json:"source,omitempty"` // "telegram", "web", "api"
	AgentName       string                 `json:"agent_name,omitempty"`
	CompletedOutput string                 `json:"completed_output,omitempty"` // Final assistant output for ChatResponseDone; enables plan-completion prompt without DOM scan
	Status          string                 `json:"status,omitempty"`           // Authoritative terminal execution status for ChatResponseDone
	Queued          bool                   `json:"queued,omitempty"`
	Steering        bool                   `json:"steering,omitempty"`
	HasAttachments  bool                   `json:"has_attachments,omitempty"`
	PendingInputID  string                 `json:"pending_input_id,omitempty"`
	IsTaskFollowup  bool                   `json:"is_task_followup,omitempty"`
	InputRequest    *ChatInputRequestEvent `json:"input_request,omitempty"`
}

type ChatInputRequestEvent struct {
	ProjectID    string                     `json:"project_id,omitempty"`
	Installation json.RawMessage            `json:"installation,omitempty"`
	ID           string                     `json:"id"`
	ExecID       string                     `json:"exec_id,omitempty"`
	ExpiresAt    string                     `json:"expires_at,omitempty"`
	Questions    []ChatInputRequestQuestion `json:"questions"`
	Answers      []ChatInputRequestAnswer   `json:"answers,omitempty"`
	Completed    bool                       `json:"completed"`
}

type ChatInputRequestAnswer struct {
	ProjectIDs []string `json:"project_ids,omitempty"`
	QuestionID string   `json:"question_id"`
	Label      string   `json:"label"`
}

type ChatInputProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ChatInputRequestQuestion struct {
	Kind     string                   `json:"kind,omitempty"`
	Projects []ChatInputProject       `json:"projects,omitempty"`
	ID       string                   `json:"id"`
	Question string                   `json:"question"`
	Options  []ChatInputRequestOption `json:"options"`
}

type ChatInputRequestOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// ToSSE converts a ChatEvent to SSE format
func (e ChatEvent) ToSSE() string {
	data, _ := json.Marshal(e)
	return "data: " + string(data) + "\n\n"
}

// ChatSubscriber is a channel that receives chat events
type ChatSubscriber chan ChatEvent

// ChatBroadcaster manages chat event subscribers and publishes events to them
type ChatBroadcaster struct {
	core broadcaster[ChatEvent, ChatSubscriber]
}

// NewChatBroadcaster creates a new chat event broadcaster
func NewChatBroadcaster() *ChatBroadcaster {
	return NewChatBroadcasterWithLimit(0)
}

// NewChatBroadcasterWithLimit sets the subscriber budget. Nonpositive values use the default.
func NewChatBroadcasterWithLimit(limit int) *ChatBroadcaster {
	b := &ChatBroadcaster{core: newBroadcaster[ChatEvent, ChatSubscriber](100)}
	if limit > 0 {
		b.core.maxSubscribers = limit
	}
	return b
}

// Subscribe adds a new subscriber and returns a channel for receiving events.
// Returns ErrMaxSubscribers if the subscriber limit has been reached.
func (b *ChatBroadcaster) Subscribe() (ChatSubscriber, error) {
	return b.core.Subscribe()
}

// SubscribeProject adds a subscriber that receives events for one project.
// Returns ErrMaxSubscribers if the subscriber limit has been reached.
func (b *ChatBroadcaster) SubscribeProject(projectID string) (ChatSubscriber, error) {
	return b.core.SubscribeScoped(projectID)
}

// Unsubscribe removes a subscriber and closes its channel.
func (b *ChatBroadcaster) Unsubscribe(sub ChatSubscriber) {
	b.core.Unsubscribe(sub)
}

// Publish sends an event to global subscribers and subscribers for the event project.
func (b *ChatBroadcaster) Publish(event ChatEvent) {
	b.core.PublishScoped(event.ProjectID, event)
}

// DeliveryAttempts returns the total number of subscriber delivery attempts.
func (b *ChatBroadcaster) DeliveryAttempts() uint64 {
	return b.core.DeliveryAttempts()
}

// SubscriberCount returns the current number of subscribers.
func (b *ChatBroadcaster) SubscriberCount() int {
	return b.core.SubscriberCount()
}

// Missed signals that this subscriber lost one or more events.
func (b *ChatBroadcaster) Missed(sub ChatSubscriber) <-chan struct{} { return b.core.Missed(sub) }

func (b *ChatBroadcaster) SubscribeExecutionChanges() (ChatSubscriber, error) {
	return b.core.subscribeFiltered("", func(ev ChatEvent) bool {
		return ev.ChangesExecutions()
	})
}

func (ev ChatEvent) ChangesExecutions() bool {
	return ev.Type == ChatNewMessage || ev.Type == ChatResponseDone || ev.Type == ChatHistoryCleared || ev.Type == ChatThreadInputApplied
}
