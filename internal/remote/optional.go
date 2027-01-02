package remote

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
)

// Optional store methods reached through type assertions. Remote calls name the
// optional method so the owning server uses the same fast path.

type displayStore interface {
	ListDisplayExecutions(context.Context, string, string, string, int, int) ([]models.Execution, bool, error)
	ReadProjectDisplayTail(context.Context, string, string, int64, int) (models.DisplayTail, error)
	ReadProjectDisplayTailRevision(context.Context, string, string, int64, int, string) (models.DisplayTail, error)
	GetDisplayExecutionTail(context.Context, string) (*models.Execution, error)
	GetDisplayExecution(context.Context, string) (*models.Execution, error)
}

type replayStore interface {
	ReplayRowsByExecutionIDs(context.Context, []string) (map[string][]models.ExecutionReplayMessage, error)
	ReplayContinuationRowsByExecutionIDs(context.Context, []string) (map[string][]models.ExecutionReplayMessage, error)
	AppendEncodedReplayChanges(context.Context, models.ConversationOwner, []models.ConversationChange) ([]models.ConversationChange, error)
}

func init() {
	paramNames["Executions"]["ReadPromptNavigation"] = []string{"projectID", "taskID", "anchorID", "mode"}
	paramNames["Executions"]["AppendEncodedReplayChanges"] = []string{"owner", "changes"}
	paramNames["Lifecycle"]["AppendExecutionEvent"] = []string{"event"}
	paramNames["Executions"]["StartStructuredOutput"] = []string{"id"}
	paramNames["Executions"]["SealStructuredOutput"] = []string{"id", "digest", "total"}
	paramNames["Executions"]["AppendStructuredOutput"] = []string{"id", "changes"}
	// This cursor is an execution reference; unlike numeric display-tail offsets,
	// it must participate in routing and have its remote prefix stripped.
	paramNames["Executions"]["ListDisplayExecutions"] = []string{"projectID", "taskID", "beforeExecID", "limit", "budget"}
	paramNames["Executions"]["ReadProjectDisplayTail"] = []string{"projectID", "id", "before", "budget"}
	paramNames["Executions"]["ReadProjectDisplayTailRevision"] = []string{"projectID", "id", "before", "budget", "revision"}
	paramNames["Executions"]["GetDisplayExecutionTail"] = []string{"id"}
	paramNames["Executions"]["GetDisplayExecution"] = []string{"id"}
	paramNames["Executions"]["ReplayRowsByExecutionIDs"] = []string{"ids"}
	paramNames["Executions"]["ReplayContinuationRowsByExecutionIDs"] = []string{"ids"}
	paramNames["Executions"]["GetChatCompactionCheckpointIfChanged"] = []string{"scopeType", "scopeID", "previous"}
}

func (s *ExecutionStore) ListDisplayExecutions(ctx context.Context, projectID, taskID, beforeExecID string, limit, budget int) (r0 []models.Execution, r1 bool, r2 error) {
	d := s.local.(displayStore)
	if s.r.Remote(ctx, "Executions", "ListDisplayExecutions", []any{projectID, taskID, beforeExecID, limit, budget}, func() []any {
		r0, r1, r2 = d.ListDisplayExecutions(ctx, projectID, taskID, beforeExecID, limit, budget)
		return []any{r0, r1, r2}
	}, &r0, &r1, &r2) {
		return
	}
	return d.ListDisplayExecutions(ctx, projectID, taskID, beforeExecID, limit, budget)
}

func (s *ExecutionStore) ReadProjectDisplayTail(ctx context.Context, projectID, id string, before int64, budget int) (r0 models.DisplayTail, r1 error) {
	d := s.local.(displayStore)
	if s.r.Remote(ctx, "Executions", "ReadProjectDisplayTail", []any{projectID, id, before, budget}, nil, &r0, &r1) {
		return
	}
	return d.ReadProjectDisplayTail(ctx, projectID, id, before, budget)
}

func (s *ExecutionStore) ReadProjectDisplayTailRevision(ctx context.Context, projectID, id string, before int64, budget int, revision string) (r0 models.DisplayTail, r1 error) {
	d := s.local.(displayStore)
	if s.r.Remote(ctx, "Executions", "ReadProjectDisplayTailRevision", []any{projectID, id, before, budget, revision}, nil, &r0, &r1) {
		return
	}
	return d.ReadProjectDisplayTailRevision(ctx, projectID, id, before, budget, revision)
}

func (s *ExecutionStore) GetDisplayExecutionTail(ctx context.Context, id string) (r0 *models.Execution, r1 error) {
	if s.r.Remote(ctx, "Executions", "GetDisplayExecutionTail", []any{id}, nil, &r0, &r1) {
		return
	}
	return s.local.(displayStore).GetDisplayExecutionTail(ctx, id)
}

func (s *ExecutionStore) GetDisplayExecution(ctx context.Context, id string) (r0 *models.Execution, r1 error) {
	if s.r.Remote(ctx, "Executions", "GetDisplayExecution", []any{id}, nil, &r0, &r1) {
		return
	}
	return s.local.(displayStore).GetDisplayExecution(ctx, id)
}

func (s *ExecutionStore) AppendEncodedReplayChanges(ctx context.Context, owner models.ConversationOwner, changes []models.ConversationChange) ([]models.ConversationChange, error) {
	if s.r.Refuse(ctx, "Executions", "AppendEncodedReplayChanges", []any{owner}) {
		return nil, ErrUnsupported
	}
	return s.local.(replayStore).AppendEncodedReplayChanges(ctx, owner, changes)
}

func (s *TelegramAuthStore) ResolveApplicationUser(ctx context.Context, id int64) (string, error) {
	return s.local.(interface {
		ResolveApplicationUser(context.Context, int64) (string, error)
	}).ResolveApplicationUser(ctx, id)
}

func (s *ExecutionStore) GetChatCompactionCheckpointIfChanged(ctx context.Context, scopeType, scopeID, previous string) (r0 *models.ChatCompactionCheckpoint, r1 string, r2 error) {
	if s.r.Remote(ctx, "Executions", "GetChatCompactionCheckpointIfChanged", []any{scopeType, scopeID, previous}, nil, &r0, &r1, &r2) {
		return
	}
	return s.local.(interface {
		GetChatCompactionCheckpointIfChanged(context.Context, string, string, string) (*models.ChatCompactionCheckpoint, string, error)
	}).GetChatCompactionCheckpointIfChanged(ctx, scopeType, scopeID, previous)
}

func (s *LifecycleStore) AppendExecutionEvent(ctx context.Context, event *models.LifecycleExecutionEvent) error {
	if s.r.Refuse(ctx, "Lifecycle", "AppendExecutionEvent", []any{event}) {
		return ErrUnsupported
	}
	return s.local.(interface {
		AppendExecutionEvent(context.Context, *models.LifecycleExecutionEvent) error
	}).AppendExecutionEvent(ctx, event)
}

func (s *EmailAuthStore) IsAuthorizedAnywhere(ctx context.Context, email string) (bool, error) {
	return s.local.(interface {
		IsAuthorizedAnywhere(context.Context, string) (bool, error)
	}).IsAuthorizedAnywhere(ctx, email)
}

type senderBinder interface {
	BindSender(ctx context.Context, id, user, team string) error
}

func (s *TelegramAuthStore) BindSender(ctx context.Context, id, user, team string) error {
	return s.local.(senderBinder).BindSender(ctx, id, user, team)
}

func (s *SlackAuthStore) BindSender(ctx context.Context, id, user, team string) error {
	return s.local.(senderBinder).BindSender(ctx, id, user, team)
}

func (s *DiscordAuthStore) BindSender(ctx context.Context, id, user, team string) error {
	return s.local.(senderBinder).BindSender(ctx, id, user, team)
}

func (s *EmailAuthStore) BindSender(ctx context.Context, id, user, team string) error {
	return s.local.(senderBinder).BindSender(ctx, id, user, team)
}

type structuredOutputStore interface {
	StartStructuredOutput(context.Context, string) (int64, error)
	SealStructuredOutput(context.Context, string, []byte, int) error
	AppendStructuredOutput(context.Context, string, []models.ConversationChange) ([]models.ConversationChange, error)
}

func (s *ExecutionStore) StartStructuredOutput(ctx context.Context, id string) (int64, error) {
	if s.r.Refuse(ctx, "Executions", "StartStructuredOutput", []any{id}) {
		return 0, ErrUnsupported
	}
	return s.local.(structuredOutputStore).StartStructuredOutput(ctx, id)
}

func (s *ExecutionStore) SealStructuredOutput(ctx context.Context, id string, digest []byte, total int) error {
	if s.r.Refuse(ctx, "Executions", "SealStructuredOutput", []any{id}) {
		return ErrUnsupported
	}
	return s.local.(structuredOutputStore).SealStructuredOutput(ctx, id, digest, total)
}

func (s *ExecutionStore) AppendStructuredOutput(ctx context.Context, id string, changes []models.ConversationChange) ([]models.ConversationChange, error) {
	if s.r.Refuse(ctx, "Executions", "AppendStructuredOutput", []any{id}) {
		return nil, ErrUnsupported
	}
	return s.local.(structuredOutputStore).AppendStructuredOutput(ctx, id, changes)
}

// Repository subscriptions observe this server's store; remote changes arrive over the hub.
func (s *ProjectStore) SubscribeRepositoryChanges() (<-chan struct{}, func()) {
	if source, ok := s.local.(interface {
		SubscribeRepositoryChanges() (<-chan struct{}, func())
	}); ok {
		return source.SubscribeRepositoryChanges()
	}
	return nil, func() {}
}

func (s *ExecutionStore) ReadPromptNavigation(ctx context.Context, projectID, taskID, anchorID, mode string) (page models.PromptNavigationPage, err error) {
	if s.r.Remote(ctx, "Executions", "ReadPromptNavigation", []any{projectID, taskID, anchorID, mode}, nil, &page, &err) {
		return
	}
	return s.local.(interface {
		ReadPromptNavigation(context.Context, string, string, string, string) (models.PromptNavigationPage, error)
	}).ReadPromptNavigation(ctx, projectID, taskID, anchorID, mode)
}

// Managed workspace metadata belongs to the local account connection. Never
// forward its credential-conditional write to a selected remote server.
func (s *LLMConfigStore) SaveManagedWorkspace(ctx context.Context, configID, connectionID, token, state string) error {
	return s.local.(interface {
		SaveManagedWorkspace(context.Context, string, string, string, string) error
	}).SaveManagedWorkspace(ctx, configID, connectionID, token, state)
}

var _ persistence.PublicationStore = (*AlertStore)(nil)

// Publication review and delivery stay on the project owner. Keep these
// methods out of paramNames so the RPC executor cannot invoke them.
func (s *AlertStore) localPublications(ctx context.Context, ids ...any) (persistence.PublicationStore, bool) {
	if server, mixed := argServer(ids); mixed || server != "" || (len(ids) == 0 && contextServer(ctx) != "") {
		return nil, false
	}
	store, ok := s.local.(persistence.PublicationStore)
	return store, ok
}

func (s *AlertStore) ReviewPublication(ctx context.Context, project, id, revision, op, body, subject, recipient string, reservation *persistence.ActiveLaneTaskAdmission) error {
	store, ok := s.localPublications(ctx, project, id)
	if !ok {
		return ErrUnsupported
	}
	return store.ReviewPublication(ctx, project, id, revision, op, body, subject, recipient, reservation)
}

func (s *AlertStore) ReconcileExpiredPublications(ctx context.Context, now time.Time) ([]*models.Alert, error) {
	store, ok := s.localPublications(ctx)
	if !ok {
		return nil, ErrUnsupported
	}
	return store.ReconcileExpiredPublications(ctx, now)
}

func (s *AlertStore) ReadyPublications(ctx context.Context, project string, b models.AutomationBinding) ([]string, error) {
	store, ok := s.localPublications(ctx, project)
	if !ok {
		return nil, ErrUnsupported
	}
	return store.ReadyPublications(ctx, project, b)
}

func (s *AlertStore) BeginPublication(ctx context.Context, project, id string, b models.AutomationBinding) (*models.Alert, error) {
	store, ok := s.localPublications(ctx, project, id)
	if !ok {
		return nil, ErrUnsupported
	}
	return store.BeginPublication(ctx, project, id, b)
}

func (s *AlertStore) PublicationReviewAvailability(ctx context.Context, a *models.Alert) (sourceActive, editable, current bool) {
	if a == nil {
		return false, false, false
	}
	store, ok := s.localPublications(ctx, a.ProjectID, a.ID)
	if !ok {
		return false, false, false
	}
	return store.PublicationReviewAvailability(ctx, a)
}

func (s *AlertStore) PublicationStillCurrent(ctx context.Context, a *models.Alert) bool {
	if a == nil {
		return false
	}
	store, ok := s.localPublications(ctx, a.ProjectID, a.ID)
	return ok && store.PublicationStillCurrent(ctx, a)
}

func (s *AlertStore) FinishPublication(ctx context.Context, project, id, claim, messageID, problem string, retryable bool) error {
	store, ok := s.localPublications(ctx, project, id)
	if !ok {
		return ErrUnsupported
	}
	return store.FinishPublication(ctx, project, id, claim, messageID, problem, retryable)
}

// Remote task changes go through the conversation action. User preferences
// belong to this server and must never be forwarded in a store call.
func (s *TaskStore) SaveTaskModel(ctx context.Context, taskID string, agent *models.LLMConfig, effort, tier, choice string, prefs map[string]string, previous *models.TaskModelSnapshot) error {
	if _, remote := remoteid.ServerOf(taskID); remote {
		return ErrUnsupported
	}
	store, ok := s.local.(persistence.TaskModelSaver)
	if !ok {
		return ErrUnsupported
	}
	return store.SaveTaskModel(ctx, taskID, agent, effort, tier, choice, prefs, previous)
}

// Steering policy and runtime settings belong to the executing server.
type steeringReplySetter interface {
	SetSteeringReplies(func(channel.Origin) (bool, bool))
}

func (s *TaskStore) SetSteeringReplies(f func(channel.Origin) (bool, bool)) {
	if local, ok := s.local.(steeringReplySetter); ok {
		local.SetSteeringReplies(f)
	}
}

func (s *ThreadInputStore) SetSteeringReplies(f func(channel.Origin) (bool, bool)) {
	if local, ok := s.local.(steeringReplySetter); ok {
		local.SetSteeringReplies(f)
	}
}

func (s *ThreadInputStore) CheckSteeringAccess(ctx context.Context, executionID string) error {
	local, ok := s.local.(interface {
		CheckSteeringAccess(context.Context, string) error
	})
	if _, remote := remoteid.ServerOf(executionID); remote || !ok {
		return persistence.ErrProjectDenied
	}

	return local.CheckSteeringAccess(ctx, executionID)
}

func (s *ThreadInputStore) CheckQueuedSteeringAccess(ctx context.Context, executionID, inputID string) error {
	local, ok := s.local.(interface {
		CheckQueuedSteeringAccess(context.Context, string, string) error
	})
	if _, remote := remoteid.ServerOf(executionID); remote || !ok {
		return persistence.ErrProjectDenied
	}
	if _, remote := remoteid.ServerOf(inputID); remote {
		return persistence.ErrProjectDenied
	}
	return local.CheckQueuedSteeringAccess(ctx, executionID, inputID)
}

func (s *ThreadInputStore) CheckSteeringParticipants(ctx context.Context, executionID string) error {
	local, ok := s.local.(interface {
		CheckSteeringParticipants(context.Context, string) error
	})
	if _, remote := remoteid.ServerOf(executionID); remote || !ok {
		return persistence.ErrProjectDenied
	}

	return local.CheckSteeringParticipants(ctx, executionID)
}

// Remote sends use the peer task action. Only the executing server can
// consume its mailbox or subscribe to its in-process events.
func (s *TaskStore) TaskMailbox() persistence.TaskMailbox {
	return persistence.MailboxFor(s.local)
}

func (s *TaskStore) CloseExecutionOnAccessError(ctx context.Context, task, execution string, expected models.ExecutionStatus, cause error) (bool, error) {
	store, ok := s.local.(persistence.ExecutionAdmissionFinalizer)
	if _, remote := remoteid.ServerOf(task); remote || !ok {
		return false, ErrUnsupported
	}
	if _, remote := remoteid.ServerOf(execution); remote {
		return false, ErrUnsupported
	}
	return store.CloseExecutionOnAccessError(ctx, task, execution, expected, cause)
}

// Recovery happens on the owning server. Never forward a local scope lookup
// over RPC or trust a remote resource to supply a local organization ID.
func (s *ProjectAccessStore) RunScope(ctx context.Context, kind, id string) (string, string, error) {
	resolver, ok := s.local.(interface {
		RunScope(context.Context, string, string) (string, string, error)
	})
	if _, remote := remoteid.ServerOf(id); remote || !ok {
		return "", "", persistence.ErrProjectDenied
	}
	return resolver.RunScope(ctx, kind, id)
}

// Local recovery capabilities are deliberately excluded from the RPC registry.
type localRunStore interface {
	RunScope(context.Context, string, string) (string, string, error)
	RequireGitTask(context.Context, string, string) error
	FinishRevoked(context.Context, string, string, bool, string) error
}

func (s *RunIdentityStore) recovery(ids ...string) (localRunStore, error) {
	for _, id := range ids {
		if _, remote := remoteid.ServerOf(id); remote {
			return nil, persistence.ErrProjectDenied
		}
	}
	store, ok := s.local.(localRunStore)
	if !ok {
		return nil, persistence.ErrProjectDenied
	}
	return store, nil
}
func (s *RunIdentityStore) RunScope(ctx context.Context, kind, id string) (string, string, error) {
	store, err := s.recovery(id)
	if err != nil {
		return "", "", err
	}
	return store.RunScope(ctx, kind, id)
}
func (s *RunIdentityStore) RequireGitTask(ctx context.Context, task, execution string) error {
	store, err := s.recovery(task, execution)
	if err != nil {
		return err
	}
	return store.RequireGitTask(ctx, task, execution)
}
func (s *RunIdentityStore) FinishRevoked(ctx context.Context, task, execution string, success bool, message string) error {
	store, err := s.recovery(task, execution)
	if err != nil {
		return err
	}
	return store.FinishRevoked(ctx, task, execution, success, message)
}
func (s *LLMConfigStore) OAuthOrganizations(ctx context.Context) ([]string, error) {
	inventory, ok := s.local.(interface {
		OAuthOrganizations(context.Context) ([]string, error)
	})
	if !ok {
		return nil, persistence.ErrProjectDenied
	}
	return inventory.OAuthOrganizations(ctx)
}

func (s *LLMConfigStore) ModelWorkerLimits(ctx context.Context, id string) (int, int, error) {
	reader, ok := s.local.(persistence.ModelWorkerLimitsReader)
	if _, remote := remoteid.ServerOf(id); !ok || remote {
		return 0, 0, persistence.ErrProjectDenied
	}
	return reader.ModelWorkerLimits(ctx, id)
}

func (s *ProjectStore) ProjectWorkerLimit(ctx context.Context, id string) (int, error) {
	reader, ok := s.local.(persistence.ProjectWorkerLimitReader)
	if _, remote := remoteid.ServerOf(id); !ok || remote {
		return 0, persistence.ErrProjectDenied
	}
	return reader.ProjectWorkerLimit(ctx, id)
}

func (s *AgentStore) DeleteLegacySystemAgent(ctx context.Context, currentID, legacyID string) error {
	cleaner, ok := s.local.(persistence.SystemAgentCleaner)
	_, remoteCurrent := remoteid.ServerOf(currentID)
	_, remoteLegacy := remoteid.ServerOf(legacyID)
	if !ok || remoteCurrent || remoteLegacy {
		return persistence.ErrOrgDenied
	}
	return cleaner.DeleteLegacySystemAgent(ctx, currentID, legacyID)
}

// Desktop discovery is always local, never an RPC to a connected server.
func (s *OrganizationStore) ManagedRemoteOrganizations(ctx context.Context) ([]string, error) {
	inventory, ok := s.local.(interface {
		ManagedRemoteOrganizations(context.Context) ([]string, error)
	})
	if !ok {
		return nil, persistence.ErrOrgDenied
	}
	return inventory.ManagedRemoteOrganizations(ctx)
}

func (s *ProjectStore) WorktreeRepositories(ctx context.Context) (map[string][]string, error) {
	local, ok := s.local.(persistence.WorktreeInventory)
	if !ok {
		return nil, persistence.ErrOrgDenied
	}
	return local.WorktreeRepositories(ctx)
}
