package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type CreateSwarmTaskRequest struct {
	ProjectID               string
	Title                   string
	Prompt                  string
	Goal                    string
	Category                models.TaskCategory
	Priority                int
	AgentID                 *string
	AgentDefinitionID       *string
	Tag                     models.TaskTag
	MaxWorkers              int
	WorkerIsolation         string
	ReviewerEnabled         bool
	MergerEnabled           bool
	GitAutoAction           string  `json:"git_auto_action,omitempty"`
	GitAutoTrigger          string  `json:"git_auto_trigger,omitempty"`
	AutoPRTargetURL         *string `json:"-"`
	AutoMerge               bool
	AutoMergeOnGoalAchieved bool
	MergeTargetBranch       string
}

type PlannerOutput struct {
	Workers                []PlannerWorker `json:"workers"`
	ReviewerPrompt         string          `json:"reviewer_prompt"`
	MergerPrompt           string          `json:"merger_prompt"`
	LegacyIntegratorPrompt string          `json:"integrator_prompt,omitempty"`
	Notes                  string          `json:"notes"`
}

func (o *PlannerOutput) NormalizeMergerFields() {
	if o == nil {
		return
	}
	if strings.TrimSpace(o.MergerPrompt) == "" {
		o.MergerPrompt = o.LegacyIntegratorPrompt
	}
	// Keep the legacy input-only field out of downstream comparisons/logging.
	o.LegacyIntegratorPrompt = ""
}

type PlannerWorker struct {
	TaskID       string   `json:"task_id,omitempty"`
	Title        string   `json:"title"`
	Prompt       string   `json:"prompt"`
	WorkerKind   string   `json:"worker_kind"`
	Ownership    []string `json:"ownership"`
	Isolation    string   `json:"isolation"`
	WriteScope   []string `json:"write_scope"`
	ReadScope    []string `json:"read_scope"`
	Required     bool     `json:"required"`
	ReadOnly     bool     `json:"read_only"`
	AllowOverlap bool     `json:"allow_overlap"`
}

var ErrSwarmRoleActive = errors.New("swarm role already has an active execution")

type SwarmService struct {
	gitService         *WorktreeService
	taskSvc            *TaskService
	taskRepo           persistence.TaskStore
	execRepo           persistence.ExecutionStore
	workerSvc          *WorkerService
	llmConfigRepo      persistence.LLMConfigStore
	projectRepo        persistence.ProjectStore
	orchestration      sync.Mutex
	promoteQueuedInput func(string)
	progress           chan struct{}
}

func NewSwarmService(taskSvc *TaskService, taskRepo persistence.TaskStore, execRepo persistence.ExecutionStore, workerSvc *WorkerService) *SwarmService {
	return &SwarmService{taskSvc: taskSvc, taskRepo: taskRepo, execRepo: execRepo, workerSvc: workerSvc}
}

func (s *SwarmService) SetQueuedTaskThreadPromoter(promote func(string)) {
	s.promoteQueuedInput = promote
}

func (s *SwarmService) SetModelSelectionRepos(llmConfigRepo persistence.LLMConfigStore, projectRepo persistence.ProjectStore) {
	if s == nil {
		return
	}
	s.llmConfigRepo = llmConfigRepo
	s.projectRepo = projectRepo
}

func (s *SwarmService) resolveAssignedAgentID(ctx context.Context, projectID string, requested *string) *string {
	if requested != nil {
		trimmed := strings.TrimSpace(*requested)
		if trimmed != "" && trimmed != "auto" && trimmed != "default" {
			return &trimmed
		}
	}
	if s == nil || s.llmConfigRepo == nil {
		return requested
	}
	if strings.TrimSpace(projectID) != "" && s.projectRepo != nil {
		projectDefaultID, err := s.projectRepo.GetDefaultAgentConfigID(ctx, projectID)
		if err == nil && projectDefaultID != nil && strings.TrimSpace(*projectDefaultID) != "" {
			id := strings.TrimSpace(*projectDefaultID)
			if exists, agentErr := s.llmConfigRepo.ExistsByID(ctx, id); agentErr == nil && exists {
				return &id
			}
		}
	}
	if id, err := s.llmConfigRepo.GetDefaultID(ctx); err == nil && id != nil && strings.TrimSpace(*id) != "" {
		trimmed := strings.TrimSpace(*id)
		return &trimmed
	}
	return requested
}

func (s *SwarmService) CreateSwarmTask(ctx context.Context, req CreateSwarmTaskRequest) (*models.Task, error) {
	if s == nil || s.taskSvc == nil || s.taskRepo == nil {
		return nil, errors.New("swarm service unavailable")
	}
	if strings.TrimSpace(req.ProjectID) == "" || strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("project_id, title, and prompt are required")
	}
	if req.Category == "" {
		req.Category = models.CategoryActive
	}
	if req.Priority == 0 {
		req.Priority = 2
	}
	parent := &models.Task{
		ProjectID:               req.ProjectID,
		Title:                   req.Title,
		Prompt:                  req.Prompt,
		Category:                req.Category,
		Priority:                req.Priority,
		Status:                  models.StatusBlocked,
		AgentID:                 req.AgentID,
		AgentDefinitionID:       req.AgentDefinitionID,
		Tag:                     req.Tag,
		GitAutoAction:           req.GitAutoAction,
		GitAutoTrigger:          req.GitAutoTrigger,
		AutoPRTargetURL:         req.AutoPRTargetURL,
		AutoMerge:               req.AutoMerge,
		AutoMergeOnGoalAchieved: req.AutoMergeOnGoalAchieved,
		MergeTargetBranch:       req.MergeTargetBranch,
	}
	opts := models.SwarmCreateOptions{MaxWorkers: req.MaxWorkers, WorkerIsolation: req.WorkerIsolation, ReviewerEnabled: req.ReviewerEnabled, MergerEnabled: req.MergerEnabled}
	return s.CreateSwarmParent(ctx, parent, req.Goal, opts, nil)
}

// CreateSwarmParent commits the parent's origin, goal and channel metadata before starting a planner.
func (s *SwarmService) CreateSwarmParent(ctx context.Context, parent *models.Task, goal string, opts models.SwarmCreateOptions, callback func(persistence.Tx) error) (*models.Task, error) {
	if s == nil || s.taskSvc == nil || s.taskRepo == nil {
		return nil, errors.New("swarm service unavailable")
	}
	if !opts.MergerEnabled && parent.HasGitAutomation() {
		return nil, models.ErrGitRequiresMerger
	}
	if opts.WorkerIsolation == "" {
		opts.WorkerIsolation = "worktree"
	}
	if err := models.ValidateWorkerIsolation(opts.WorkerIsolation); err != nil {
		return nil, err
	}
	if parent.ModelSelection == models.TaskModelAuto && s.llmConfigRepo != nil {
		// Swarm children share a single model, selected from the original task prompt.
		id, err := AutoModelID(ctx, s.llmConfigRepo, parent.Prompt, false)
		if err != nil {
			return nil, err
		}
		parent.AgentID, parent.ModelSelection = &id, models.TaskModelExplicit
	} else {
		parent.AgentID = s.resolveAssignedAgentID(ctx, parent.ProjectID, parent.AgentID)
	}
	if opts.MaxWorkers <= 0 {
		opts.MaxWorkers = 3
	}
	if opts.MaxWorkers > 8 {
		opts.MaxWorkers = 8
	}
	cfg := models.SwarmConfig{
		Mode:                             "autonomous",
		DefaultWorkerIsolation:           opts.WorkerIsolation,
		MaxWorkers:                       opts.MaxWorkers,
		ReviewerEnabled:                  opts.ReviewerEnabled,
		MergerEnabled:                    opts.MergerEnabled,
		RerunReviewerAfterWorkerFollowup: true,
		RerunMergerAfterReviewer:         true,
		Generation:                       1,
		MergeStrategy:                    "patch_apply",
	}
	cfgJSON, err := cfg.JSON()
	if err != nil {
		return nil, err
	}
	parent.SwarmRole = models.SwarmRoleParent
	parent.Status = models.StatusBlocked
	parent.SwarmStatus = "planning"
	parent.SwarmConfig = cfgJSON
	if err := s.taskSvc.CreateWithGoalAndCallback(ctx, parent, goal, callback); err != nil {
		return nil, err
	}
	err = s.ensureIntegrationWorktreeMetadata(ctx, parent)
	if err == nil && parent.Category == models.CategoryActive {
		err = s.StartPlanner(ctx, parent.ID)
	}
	if err != nil {
		if parent.CreatedVia != models.TaskOriginWebhook {
			return nil, err
		}
		s.taskSvc.failWebhookStartup(ctx, parent, err)
	}
	return parent, nil
}

// Webhook-origin tasks require Manage permission for each execution, including child runs.
func swarmChildOrigin(parent *models.Task) string {
	if parent.CreatedVia == models.TaskOriginWebhook {
		return parent.CreatedVia
	}
	return ""
}

func (s *SwarmService) StartPlanner(ctx context.Context, parentTaskID string) error {
	return s.startPlanner(ctx, parentTaskID, false)
}

// StartPlannerForScheduledRun transfers a live calendar admission to a durable
// planner execution. The persisted admission owns the context setting.
func (s *SwarmService) StartPlannerForScheduledRun(ctx context.Context, parentTaskID string, _ bool) error {
	unlock := persistence.LockTaskLifecycle(parentTaskID)
	defer unlock()
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	admission, err := s.taskRepo.ReserveCalendarPlanner(ctx, parentTaskID, func(parent *models.Task) (*models.Task, error) {
		cfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
		plannerCfg := models.SwarmConfig{Isolation: "read_only", RerunGeneration: max(1, cfg.Generation), Required: true}
		config, err := plannerCfg.JSON()
		if err != nil {
			return nil, err
		}
		return &models.Task{ProjectID: parent.ProjectID, Title: parent.Title + " · Planner", Prompt: plannerPrompt(parent.Prompt, maxWorkers(parent)),
			Category: models.CategoryActive, Status: models.StatusPending, Priority: parent.Priority, CreatedVia: swarmChildOrigin(parent), AgentID: parent.AgentID,
			AgentDefinitionID: parent.AgentDefinitionID, ParentTaskID: &parent.ID, SwarmRole: models.SwarmRolePlanner,
			SwarmStatus: "planning", SwarmConfig: config}, nil
	})
	if err != nil || admission == nil {
		return err
	}
	if s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(parentTaskID)
		s.workerSvc.ClearCancellationRequested(admission.Task.ID)
		s.workerSvc.SubmitReserved(admission.Task, admission.ExecutionID)
	}
	return nil
}

func (s *SwarmService) startPlanner(ctx context.Context, parentTaskID string, startsNewContext bool) error {
	return s.startPlannerWithFollowup(ctx, parentTaskID, startsNewContext, "", nil)
}

type SwarmFollowupModelSelection struct {
	ModelID         string
	ReasoningEffort *string
	ServiceTier     *string
}

func setPlannerFollowupEffort(cfg *models.SwarmConfig, selection *SwarmFollowupModelSelection) {
	cfg.FollowupEffortModelID = ""
	cfg.FollowupEffortGeneration = 0
	cfg.FollowupReasoningEffort = nil
	cfg.FollowupServiceTier = nil
	if selection != nil && selection.ModelID != "" && selection.ServiceTier != nil {
		tier := *selection.ServiceTier
		cfg.FollowupEffortModelID = selection.ModelID
		cfg.FollowupEffortGeneration = cfg.RerunGeneration
		cfg.FollowupServiceTier = &tier
	}
	if selection != nil && selection.ModelID != "" && selection.ReasoningEffort != nil {
		effort := *selection.ReasoningEffort
		cfg.FollowupEffortModelID = selection.ModelID
		cfg.FollowupEffortGeneration = cfg.RerunGeneration
		cfg.FollowupReasoningEffort = &effort
	}
}

func (s *SwarmService) startPlannerWithFollowup(ctx context.Context, parentTaskID string, startsNewContext bool, followup string, selection *SwarmFollowupModelSelection) error {
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	parent, err := s.taskRepo.GetByID(ctx, parentTaskID)
	if err != nil || parent == nil {
		return fmt.Errorf("loading swarm parent: %w", err)
	}
	if parent != nil && parent.SwarmStatus == models.DynamicSwarm {
		return fmt.Errorf("dynamic swarms use ordinary task execution")
	}
	if s.workerSvc != nil {
		ctx, err = s.workerSvc.runPrincipalContext(ctx, *parent)
		if err != nil {
			return err
		}
	}
	existing, err := s.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRolePlanner)
	if err != nil {
		return err
	}
	if existing != nil {
		if ctx, err = s.swarmChildRunContext(ctx, parent, existing); err != nil {
			return err
		}
	}
	atomicCreation := existing == nil
	if atomicCreation {
		ctx = persistence.WithPlannerCreationParent(ctx, *parent)
		if actor, ok := models.PrincipalFromContext(ctx); ok && s.workerSvc != nil && s.workerSvc.runIdentities != nil {
			ctx = persistence.WithSwarmWriteIdentities(ctx, []persistence.SwarmWriteIdentity{{TaskID: parent.ID, ProjectID: parent.ProjectID, UserID: actor.UserID, AllowLegacyOwner: s.workerSvc.runAuthOff}})
		}
	}
	if _, guarded := persistence.ActiveLaneExpectedState(ctx, parentTaskID); guarded && !atomicCreation {
		if err := s.taskRepo.PrepareSwarmParentForActiveLane(ctx, parentTaskID); err != nil {
			return err
		}
		parent, err = s.taskRepo.GetByID(ctx, parentTaskID)
		if err != nil || parent == nil {
			return fmt.Errorf("reloading guarded swarm parent: %w", err)
		}
	}
	if selection != nil && selection.ModelID != "" {
		parent.AgentID = &selection.ModelID
	}
	if s.workerSvc != nil && !atomicCreation {
		s.workerSvc.ClearCancellationRequested(parent.ID)
	}
	if !atomicCreation && parent.Category != models.CategoryActive {
		if err := s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryActive); err != nil {
			return err
		}
		parent.Category = models.CategoryActive
	}
	if !atomicCreation && parent.Status != models.StatusBlocked {
		if err := s.taskRepo.UpdateStatus(ctx, parent.ID, models.StatusBlocked); err != nil {
			return err
		}
		parent.Status = models.StatusBlocked
	}
	if existing != nil {
		existing.StartsNewContext = startsNewContext
		return s.submitIfRunnable(ctx, existing)
	}
	child := s.firstPlannerTask(parent, startsNewContext, followup, selection)
	if err := s.createSwarmChild(ctx, parent, child); err != nil {
		return err
	}
	if atomicCreation && s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(parent.ID)
	}
	return nil
}

// startFirstPlannerForFollowup advances the parent generation in the same
// transaction that creates its first planner.
func (s *SwarmService) startFirstPlannerForFollowup(ctx context.Context, observed *models.Task, parentConfig, followup string, selection *SwarmFollowupModelSelection) error {
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	existing, err := s.taskRepo.FindSwarmChildByRole(ctx, observed.ID, models.SwarmRolePlanner)
	if err != nil {
		return err
	}
	if existing != nil {
		return persistence.ErrProjectDenied
	}
	ctx = persistence.WithPlannerCreationFollowup(ctx, *observed, "needs_coordination", parentConfig)
	if actor, ok := models.PrincipalFromContext(ctx); ok && s.workerSvc != nil && s.workerSvc.runIdentities != nil {
		ctx = persistence.WithSwarmWriteIdentities(ctx, []persistence.SwarmWriteIdentity{{TaskID: observed.ID, ProjectID: observed.ProjectID, UserID: actor.UserID, AllowLegacyOwner: s.workerSvc.runAuthOff}})
	}
	parent := *observed
	parent.SwarmConfig = parentConfig
	if selection != nil && selection.ModelID != "" {
		parent.AgentID = &selection.ModelID
	}
	if err := s.createSwarmChild(ctx, &parent, s.firstPlannerTask(&parent, false, followup, selection)); err != nil {
		return err
	}
	if s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(parent.ID)
	}
	return nil
}

func (s *SwarmService) firstPlannerTask(parent *models.Task, startsNewContext bool, followup string, selection *SwarmFollowupModelSelection) *models.Task {
	goal := parent.Prompt
	if followup != "" {
		goal += "\n\nFollow-up request:\n" + followup
	}
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	plannerCfg := models.SwarmConfig{Isolation: "read_only", RerunGeneration: max(1, parentCfg.Generation), Required: true}
	setPlannerFollowupEffort(&plannerCfg, selection)
	plannerConfigJSON, _ := plannerCfg.JSON()
	return &models.Task{
		ProjectID:         parent.ProjectID,
		Title:             parent.Title + " · Planner",
		Prompt:            plannerPrompt(goal, maxWorkers(parent)),
		Category:          models.CategoryActive,
		Priority:          parent.Priority,
		Status:            models.StatusPending,
		CreatedVia:        swarmChildOrigin(parent),
		AgentID:           parent.AgentID,
		AgentDefinitionID: parent.AgentDefinitionID,
		ParentTaskID:      &parent.ID,
		SwarmRole:         models.SwarmRolePlanner,
		SwarmStatus:       "planning",
		SwarmConfig:       plannerConfigJSON,
		SwarmSequence:     0,
		StartsNewContext:  startsNewContext,
	}
}

func swarmChildTitle(baseTitle, parentID string, sequence, attempt int) string {
	if len(parentID) > 8 {
		parentID = parentID[:8]
	}
	switch attempt {
	case 0:
		return baseTitle
	case 1:
		return fmt.Sprintf("%s · %s-%d", baseTitle, parentID, sequence)
	default:
		return fmt.Sprintf("%s · %s-%d-%d", baseTitle, parentID, sequence, attempt)
	}
}

func (s *SwarmService) createSwarmChild(ctx context.Context, parent *models.Task, child *models.Task) error {
	baseTitle := child.Title
	for attempt := 0; ; attempt++ {
		child.Title = swarmChildTitle(baseTitle, parent.ID, child.SwarmSequence, attempt)
		if err := s.taskSvc.Create(ctx, child); err != nil {
			if !errors.Is(err, ErrDuplicateTask) {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			continue
		}
		return nil
	}
}

func (s *SwarmService) ApplyPlannerOutput(ctx context.Context, plannerTaskID string, output PlannerOutput) error {
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	output.NormalizeMergerFields()
	planner, err := s.taskRepo.GetByID(ctx, plannerTaskID)
	if err != nil || planner == nil {
		return fmt.Errorf("loading planner task: %w", err)
	}
	if planner.ParentTaskID == nil {
		return errors.New("planner has no swarm parent")
	}
	parent, err := s.taskRepo.GetByID(ctx, *planner.ParentTaskID)
	if err != nil || parent == nil {
		return fmt.Errorf("loading swarm parent: %w", err)
	}
	if parent.Status == models.StatusCancelled {
		return nil
	}
	// Plan children run as the planner's saved identity, never the caller's.
	ctx, err = s.swarmChildRunContext(ctx, parent, planner)
	if err != nil {
		return err
	}
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	if err := validatePlannerOutput(output, parentCfg); err != nil {
		if commitErr := s.commitPlannerFailure(ctx, parent, planner, "invalid_plan", models.StatusFailed, "blocked", err.Error()); commitErr != nil {
			return errors.Join(err, commitErr)
		}
		return err
	}
	existing, err := s.taskRepo.ListSwarmChildren(ctx, parent.ID)
	if err != nil {
		return err
	}
	if isFollowupPlannerApplication(planner, parent) {
		return s.applyFollowupPlannerOutput(ctx, parent, planner, output, existing, parentCfg)
	}
	if planner.SwarmStatus == "planned" {
		return s.recomputeParentStatusLocked(ctx, parent.ID)
	}
	parentCfg.ReviewerPrompt = output.ReviewerPrompt
	parentCfg.MergerPrompt = output.MergerPrompt
	parentCfg.PlannerNotes = output.Notes
	parentCfg.LastError = ""
	parentCfgJSON, _ := parentCfg.JSON()
	commit := s.planCommit(parent, planner, "swarm.plan_applied")
	commit.Writes = append(commit.Writes, persistence.SwarmTaskWrite{ID: parent.ID, SwarmStatus: "workers_running", SwarmConfig: parentCfgJSON})
	for i, worker := range output.Workers {
		sequence := 10 + i
		if findWorkerBySequence(existing, sequence) != nil {
			continue
		}
		commit.Creates = append(commit.Creates, planWorkerTask(parent, worker, parentCfg, sequence))
	}
	if parentCfg.ReviewerEnabled && findChild(existing, models.SwarmRoleReviewer) == nil {
		cfg := models.SwarmConfig{Isolation: "read_only", DependsOnRoles: []string{"worker"}, RerunGeneration: parentCfg.Generation, Required: true}
		cfgJSON, _ := cfg.JSON()
		commit.Creates = append(commit.Creates, &models.Task{ProjectID: parent.ProjectID, Title: parent.Title + " · Reviewer", Prompt: reviewerPrompt(parent.Prompt, output.ReviewerPrompt), Category: models.CategoryActive, Priority: parent.Priority, Status: models.StatusBlocked, CreatedVia: swarmChildOrigin(parent), AgentID: parent.AgentID, AgentDefinitionID: parent.AgentDefinitionID, ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleReviewer, SwarmStatus: "pending", SwarmConfig: cfgJSON, SwarmSequence: 900})
	}
	if parentCfg.MergerEnabled && findMergerChild(existing) == nil {
		cfg := models.SwarmConfig{Isolation: "worktree", DependsOnRoles: []string{"reviewer"}, RerunGeneration: parentCfg.Generation, Required: true}
		cfgJSON, _ := cfg.JSON()
		commit.Creates = append(commit.Creates, &models.Task{ProjectID: parent.ProjectID, Title: parent.Title + " · Merger", Prompt: mergerPrompt(parent.Prompt, output.MergerPrompt, parent.WorktreePath), Category: models.CategoryActive, Priority: parent.Priority, Status: models.StatusBlocked, CreatedVia: swarmChildOrigin(parent), AgentID: parent.AgentID, AgentDefinitionID: parent.AgentDefinitionID, ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleMerger, SwarmStatus: "pending", SwarmConfig: cfgJSON, SwarmSequence: 1000, WorktreePath: parent.WorktreePath, WorktreeBranch: parent.WorktreeBranch})
	}
	commit.Writes = append(commit.Writes, plannedWrite(planner))
	if err := s.taskRepo.ApplySwarmPlan(ctx, commit); err != nil {
		return err
	}
	return s.StartReadyWorkers(ctx, parent.ID)
}

func (s *SwarmService) planCommit(parent, planner *models.Task, action string) persistence.SwarmPlanCommit {
	return persistence.SwarmPlanCommit{
		Parent:  *parent,
		Planner: *planner,
		Action:  action,
		Title: func(sequence int, base string, attempt int) string {
			return swarmChildTitle(base, parent.ID, sequence, attempt)
		},
		Worktree: func(child *models.Task) (string, string) {
			if child.SwarmRole != models.SwarmRoleWorker {
				return child.WorktreePath, child.WorktreeBranch
			}
			cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
			branch := swarmBranch(parent.Title, cfg.WorkerKind, child.ID)
			return filepath.Join(".worktrees", branch), branch
		},
	}
}

// commitPlannerFailure records a rejected plan on the planner and parent together.
func (s *SwarmService) commitPlannerFailure(ctx context.Context, parent, planner *models.Task, plannerStatus string, plannerTaskStatus models.TaskStatus, parentStatus, message string) error {
	plannerCfg, _ := models.ParseSwarmConfig(planner.SwarmConfig)
	plannerCfg.LastError = message
	plannerJSON, _ := plannerCfg.JSON()
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	parentCfg.LastError = message
	parentJSON, _ := parentCfg.JSON()
	commit := s.planCommit(parent, planner, "swarm.plan_failed")
	commit.Writes = []persistence.SwarmTaskWrite{
		{ID: planner.ID, SwarmStatus: plannerStatus, SwarmConfig: plannerJSON, Status: plannerTaskStatus},
		{ID: parent.ID, SwarmStatus: parentStatus, SwarmConfig: parentJSON, Status: models.StatusBlocked},
	}
	if err := s.taskRepo.ApplySwarmPlan(ctx, commit); err != nil {
		return err
	}
	planner.SwarmStatus, planner.SwarmConfig = plannerStatus, plannerJSON
	return nil
}

func plannedWrite(planner *models.Task) persistence.SwarmTaskWrite {
	cfg, _ := models.ParseSwarmConfig(planner.SwarmConfig)
	cfg.LastError = ""
	cfgJSON, _ := cfg.JSON()
	return persistence.SwarmTaskWrite{ID: planner.ID, SwarmStatus: "planned", SwarmConfig: cfgJSON, Status: models.StatusCompleted}
}

func planWorkerTask(parent *models.Task, worker PlannerWorker, parentCfg models.SwarmConfig, sequence int) *models.Task {
	cfg := models.SwarmConfig{WorkerKind: worker.WorkerKind, Ownership: worker.Ownership, Isolation: workerIsolation(worker, parentCfg), DependsOnRoles: []string{"planner"}, RerunGeneration: parentCfg.Generation, Required: worker.Required || !worker.ReadOnly, WriteScope: worker.WriteScope, ReadScope: worker.ReadScope}
	cfgJSON, _ := cfg.JSON()
	child := &models.Task{ProjectID: parent.ProjectID, Title: strings.TrimSpace(worker.Title), Prompt: workerPrompt(parent.Prompt, worker, ""), Category: models.CategoryActive, Priority: parent.Priority, Status: models.StatusPending, CreatedVia: swarmChildOrigin(parent), AgentID: parent.AgentID, AgentDefinitionID: parent.AgentDefinitionID, ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: "running", SwarmConfig: cfgJSON, SwarmSequence: sequence}
	if cfg.Isolation == "worktree" {
		child.WorktreeBranch = swarmBranch(parent.Title, worker.WorkerKind, "pending")
		child.WorktreePath = filepath.Join(".worktrees", child.WorktreeBranch)
	}
	return child
}

func (s *SwarmService) applyFollowupPlannerOutput(ctx context.Context, parent *models.Task, planner *models.Task, output PlannerOutput, existing []models.Task, parentCfg models.SwarmConfig) error {
	if err := validateFollowupPlannerOutput(output, existing, parentCfg); err != nil {
		return err
	}
	parentCfg.ReviewerPrompt = output.ReviewerPrompt
	parentCfg.MergerPrompt = output.MergerPrompt
	parentCfg.PlannerNotes = output.Notes
	parentCfg.LastError = ""
	parentCfg.ReviewedGeneration = 0
	parentCfg.MergedGeneration = 0
	parentJSON, _ := parentCfg.JSON()
	commit := s.planCommit(parent, planner, "swarm.followup_plan_applied")
	commit.Writes = append(commit.Writes, persistence.SwarmTaskWrite{ID: parent.ID, SwarmStatus: "workers_running", SwarmConfig: parentJSON})
	workersByID := map[string]models.Task{}
	affected := map[string]bool{}
	maxSeq := 9
	for _, child := range existing {
		if child.SwarmRole == models.SwarmRoleWorker {
			workersByID[child.ID] = child
			if child.SwarmSequence > maxSeq {
				maxSeq = child.SwarmSequence
			}
		}
	}
	createdWorkers := followupCreatedWorkers(output, existing, parentCfg.Generation)
	newWorkerIndex := 0
	for _, worker := range output.Workers {
		if strings.TrimSpace(worker.TaskID) == "" {
			if newWorkerIndex < len(createdWorkers) {
				affected[createdWorkers[newWorkerIndex].ID] = true
				newWorkerIndex++
				continue
			}
			maxSeq++
			commit.Creates = append(commit.Creates, planWorkerTask(parent, worker, parentCfg, maxSeq))
			newWorkerIndex++
			continue
		}
		child, ok := workersByID[worker.TaskID]
		if !ok {
			return fmt.Errorf("coordinator referenced unknown worker task %s", worker.TaskID)
		}
		cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
		cfg.WorkerKind = worker.WorkerKind
		cfg.Ownership = worker.Ownership
		cfg.Isolation = workerIsolation(worker, parentCfg)
		cfg.RerunGeneration = parentCfg.Generation
		cfg.Required = worker.Required || !worker.ReadOnly
		cfg.WriteScope = worker.WriteScope
		cfg.ReadScope = worker.ReadScope
		cfgJSON, _ := cfg.JSON()
		commit.Writes = append(commit.Writes, persistence.SwarmTaskWrite{ID: child.ID, SwarmStatus: "rerun_pending", SwarmConfig: cfgJSON, Status: models.StatusPending, Category: models.CategoryActive, Title: strings.TrimSpace(worker.Title), Prompt: workerPrompt(parent.Prompt, worker, child.WorktreePath)})
		affected[child.ID] = true
	}
	for _, child := range existing {
		if child.SwarmRole != models.SwarmRoleWorker || affected[child.ID] || child.Status != models.StatusCompleted {
			continue
		}
		cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
		if cfg.CompletedGeneration < parentCfg.Generation {
			cfg.CompletedGeneration = parentCfg.Generation
			cfgJSON, _ := cfg.JSON()
			commit.Writes = append(commit.Writes, persistence.SwarmTaskWrite{ID: child.ID, SwarmStatus: child.SwarmStatus, SwarmConfig: cfgJSON})
		}
	}
	for _, child := range existing {
		switch child.SwarmRole {
		case models.SwarmRoleReviewer, models.SwarmRoleMerger, models.SwarmRoleLegacyIntegrator:
			cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
			cfg.RerunGeneration = parentCfg.Generation
			cfgJSON, _ := cfg.JSON()
			commit.Writes = append(commit.Writes, persistence.SwarmTaskWrite{ID: child.ID, SwarmStatus: "pending", SwarmConfig: cfgJSON, Status: models.StatusBlocked})
		}
	}
	commit.Writes = append(commit.Writes, plannedWrite(planner))
	if err := s.taskRepo.ApplySwarmPlan(ctx, commit); err != nil {
		return err
	}
	return s.StartReadyWorkers(ctx, parent.ID)
}

func isFollowupPlannerApplication(planner, parent *models.Task) bool {
	if planner == nil || parent == nil {
		return false
	}
	plannerCfg, _ := models.ParseSwarmConfig(planner.SwarmConfig)
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	if plannerCfg.RerunGeneration <= 1 || plannerCfg.RerunGeneration != parentCfg.Generation {
		return false
	}
	return planner.SwarmStatus == "coordinating" || planner.SwarmStatus == "plan_apply_failed"
}

func findWorkerBySequence(children []models.Task, sequence int) *models.Task {
	for i := range children {
		if children[i].SwarmRole == models.SwarmRoleWorker && children[i].SwarmSequence == sequence {
			return &children[i]
		}
	}
	return nil
}

func hasExecutionChildren(children []models.Task) bool {
	for _, child := range children {
		if child.SwarmRole == models.SwarmRoleWorker || child.SwarmRole == models.SwarmRoleReviewer || isMergerRole(child.SwarmRole) {
			return true
		}
	}
	return false
}

func (s *SwarmService) StartReadyWorkers(ctx context.Context, parentTaskID string) error {
	parent, err := s.taskRepo.GetByID(ctx, parentTaskID)
	if err != nil {
		return err
	}
	if parent != nil && parent.SwarmStatus == models.DynamicSwarm {
		return fmt.Errorf("dynamic swarms use ordinary task execution")
	}
	children, err := s.taskRepo.ListSwarmChildren(ctx, parentTaskID)
	if err != nil {
		return err
	}
	for i := range children {
		if children[i].SwarmRole == models.SwarmRoleWorker && children[i].Status == models.StatusPending && s.workerSvc != nil {
			if _, err := s.swarmChildRunContext(ctx, parent, &children[i]); err != nil {
				return err
			}
			s.workerSvc.Submit(children[i])
		}
	}
	return nil
}

// FollowupProgress lets executions waiting for prerequisites retry without
// occupying a worker slot. Subscribe before checking readiness to avoid a lost wakeup.
func (s *SwarmService) FollowupProgress() <-chan struct{} {
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	if s.progress == nil {
		s.progress = make(chan struct{})
	}
	return s.progress
}

func (s *SwarmService) signalProgressLocked() {
	if s.progress != nil {
		close(s.progress)
		s.progress = nil
	}
}

func (s *SwarmService) OnChildCompleted(ctx context.Context, childTaskID string) error {
	child, err := s.taskRepo.GetByID(ctx, childTaskID)
	if err != nil || child == nil || child.ParentTaskID == nil || !models.IsSwarmChildRole(child.SwarmRole) {
		return err
	}
	if child.SharedWorker() {
		switch child.Status {
		case models.StatusCompleted, models.StatusFailed, models.StatusCancelled:
			return s.finalizeIdleLead(ctx, child)
		}
		return nil
	}
	if child.SwarmRole == models.SwarmRolePlanner && child.Status == models.StatusCompleted {
		return s.applyCompletedPlannerExecution(ctx, child)
	}
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	defer s.signalProgressLocked()
	return s.onChildCompletedLocked(ctx, childTaskID)
}

func (s *SwarmService) onChildCompletedLocked(ctx context.Context, childTaskID string) error {
	child, err := s.taskRepo.GetByID(ctx, childTaskID)
	if err != nil || child == nil || child.ParentTaskID == nil {
		return err
	}
	if child.SharedWorker() {
		return nil
	}
	parent, err := s.taskRepo.GetByID(ctx, *child.ParentTaskID)
	if err != nil || parent == nil {
		return err
	}
	if parent.Status == models.StatusCancelled {
		return nil
	}
	children, err := s.taskRepo.ListSwarmChildren(ctx, parent.ID)
	if err != nil {
		return err
	}
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	var replaceReview, replaceMerge bool
	if child.Status == models.StatusFailed {
		failedStatus := "failed"
		if child.SwarmStatus == "followup_pending" || child.SwarmStatus == "followup_failed" {
			failedStatus = "followup_failed"
		}
		if child.SwarmStatus != failedStatus {
			if err := s.taskRepo.UpdateSwarmFields(ctx, child.ID, child.SwarmRole, failedStatus, child.SwarmConfig, child.SwarmSequence); err != nil {
				return err
			}
		}
		// A superseded run may fail after its replacement's prerequisites finish.
		// Let this callback schedule the replacement in that case.
		cfg, err := models.ParseSwarmConfig(child.SwarmConfig)
		stale := err == nil && persistence.SwarmRoleNeedsFreshRun(child.Status, cfg.RerunGeneration, parentCfg.Generation)
		replaceReview = stale && child.SwarmRole == models.SwarmRoleReviewer
		replaceMerge = stale && isMergerRole(child.SwarmRole)
		if !replaceReview && !replaceMerge {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
	}
	if child.Status == models.StatusCancelled {
		return s.handleChildCancelled(ctx, parent, child, parentCfg)
	}
	// A delayed callback can arrive after a new execution has been admitted.
	for _, snapshot := range children {
		if snapshot.ID != child.ID || child.Status != models.StatusCompleted {
			continue
		}
		if snapshot.Status != models.StatusCompleted || snapshot.SwarmExecutionActive || snapshot.SwarmConfig != child.SwarmConfig {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
	}
	if child.SwarmRole == models.SwarmRoleWorker && child.Status == models.StatusCompleted {
		cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
		targetGeneration := cfg.RerunGeneration
		if targetGeneration <= 0 {
			targetGeneration = cfg.CompletedGeneration
		}
		if targetGeneration <= 0 || targetGeneration > parentCfg.Generation {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
		if cfg.CompletedGeneration < targetGeneration || child.SwarmStatus != "completed" {
			cfg.CompletedGeneration = targetGeneration
			child.SwarmConfig, _ = cfg.JSON()
			if err := s.taskRepo.UpdateSwarmFields(ctx, child.ID, child.SwarmRole, "completed", child.SwarmConfig, child.SwarmSequence); err != nil {
				return err
			}
			child.SwarmStatus = "completed"
		}
		children, err = s.taskRepo.ListSwarmChildren(ctx, parent.ID)
		if err != nil {
			return err
		}
	}
	workersReady := persistence.SwarmWorkersReady(children, parentCfg.Generation)
	if (child.Status == models.StatusCompleted || replaceReview) && parentCfg.ReviewerEnabled && workersReady {
		if reviewer := nextSwarmReview(children, parentCfg.Generation); reviewer != nil {
			if source := reviewSource(child, children, parentCfg.Generation); source != nil {
				if err := s.dispatchCompletedChildSuccessor(ctx, parent, source, reviewer); err != nil {
					return err
				}
				return s.recomputeParentStatusLocked(ctx, parent.ID)
			}
		}
		if child.SwarmRole == models.SwarmRoleWorker && s.retryQueuedFollowup(findChild(children, models.SwarmRoleReviewer)) {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
	}
	if child.SwarmRole == models.SwarmRoleReviewer && child.Status == models.StatusCompleted {
		cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
		targetGeneration := cfg.RerunGeneration
		if targetGeneration <= 0 {
			targetGeneration = cfg.ReviewedGeneration
		}
		if targetGeneration != parentCfg.Generation || !workersReady {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
		if cfg.ReviewedGeneration < targetGeneration || child.SwarmStatus != "reviewed" {
			cfg.ReviewedGeneration = targetGeneration
			child.SwarmConfig, _ = cfg.JSON()
			if err := s.taskRepo.UpdateSwarmFields(ctx, child.ID, child.SwarmRole, "reviewed", child.SwarmConfig, child.SwarmSequence); err != nil {
				return err
			}
			child.SwarmStatus = "reviewed"
		}
	}
	children, err = s.taskRepo.ListSwarmChildren(ctx, parent.ID)
	if err != nil {
		return err
	}
	readyToMerge := persistence.SwarmWorkersReady(children, parentCfg.Generation) && persistence.SwarmReviewReady(children, parentCfg)
	if parentCfg.MergerEnabled && parentCfg.Generation > parentCfg.MergedGeneration && readyToMerge && (child.Status == models.StatusCompleted || replaceMerge) {
		if merger := nextSwarmMerger(children, parentCfg.Generation, isMergerRole(child.SwarmRole)); merger != nil {
			source := child
			if isMergerRole(child.SwarmRole) {
				// A new review can finish before the previous merger exits.
				source = findChild(children, models.SwarmRoleReviewer)
				if !parentCfg.ReviewerEnabled {
					source = currentSwarmWorker(children, parentCfg.Generation)
				}
			}
			if source != nil {
				if err := s.dispatchCompletedChildSuccessor(ctx, parent, source, merger); err != nil {
					return err
				}
				return s.recomputeParentStatusLocked(ctx, parent.ID)
			}
		}
		if !isMergerRole(child.SwarmRole) && s.retryQueuedFollowup(findMergerChild(children)) {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
	}
	if isMergerRole(child.SwarmRole) && child.Status == models.StatusCompleted {
		cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
		targetGeneration := cfg.RerunGeneration
		if targetGeneration <= 0 {
			targetGeneration = cfg.MergedGeneration
		}
		if targetGeneration <= parentCfg.MergedGeneration || targetGeneration != parentCfg.Generation || !readyToMerge || hasActiveSwarmWorkBeforeIntegration(children) {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
		cfg.MergedGeneration = targetGeneration
		child.SwarmConfig, _ = cfg.JSON()
		if err := s.taskRepo.UpdateSwarmFields(ctx, child.ID, child.SwarmRole, "integrated", child.SwarmConfig, child.SwarmSequence); err != nil {
			return err
		}
		child.SwarmStatus = "integrated"
		if err := s.persistMergerResultToParent(ctx, parent.ID, child.ID); err != nil {
			return err
		}
		parentCfg.MergedGeneration = targetGeneration
		parent.SwarmConfig, _ = parentCfg.JSON()
		_ = s.taskRepo.UpdateSwarmFields(ctx, parent.ID, parent.SwarmRole, "current", parent.SwarmConfig, parent.SwarmSequence)
		if s.gitService != nil && s.execRepo != nil {
			result, err := s.execRepo.GetLatestCompletedByTask(ctx, parent.ID)
			if err != nil {
				return err
			}
			if result == nil {
				return fmt.Errorf("missing integrated parent execution")
			}
			if err = s.gitService.FinalizeGit(ctx, parent.ID, result, nil); err != nil {
				_ = s.taskRepo.UpdateStatus(ctx, parent.ID, models.StatusFailed)
				return err
			}
			if err = s.taskRepo.CompleteManagedGitRun(ctx, parent.ID, result.ID); err != nil {
				return err
			}
		} else if err := s.taskRepo.UpdateStatus(ctx, parent.ID, models.StatusCompleted); err != nil {
			return err
		}
		_ = s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryCompleted)
		if s.gitService != nil {
			s.gitService.ReconcilePendingGit(ctx, parent.ID)
		}
	}
	return s.recomputeParentStatusLocked(ctx, parent.ID)
}

// Retry deferred messages only after checking for a required role run.
// Promotion can reenter orchestration.
func (s *SwarmService) retryQueuedFollowup(task *models.Task) bool {
	if s.promoteQueuedInput == nil || task == nil || !task.SwarmInputPending || task.SwarmExecutionActive {
		return false
	}
	if task.Status != models.StatusCompleted && task.Status != models.StatusFailed {
		return false
	}
	go s.promoteQueuedInput(task.ID)
	return true
}

func nextSwarmReview(children []models.Task, generation int) *models.Task {
	reviewer := findChild(children, models.SwarmRoleReviewer)
	if reviewer == nil || reviewer.SwarmExecutionActive {
		return nil
	}
	cfg, err := models.ParseSwarmConfig(reviewer.SwarmConfig)
	if err != nil || cfg.ReviewedGeneration >= generation {
		return nil
	}
	stale := persistence.SwarmRoleNeedsFreshRun(reviewer.Status, cfg.RerunGeneration, generation)
	if reviewer.Status != models.StatusBlocked && !stale {
		return nil
	}
	cfg.RerunGeneration = generation
	reviewer.SwarmConfig, _ = cfg.JSON()
	return reviewer
}

func nextSwarmMerger(children []models.Task, generation int, mergerCallback bool) *models.Task {
	merger := findMergerChild(children)
	if merger == nil || merger.SwarmExecutionActive {
		return nil
	}
	cfg, err := models.ParseSwarmConfig(merger.SwarmConfig)
	if err != nil {
		return nil
	}
	// A previously integrated merger can be requested again by a manual review.
	rerun := persistence.SwarmRoleNeedsFreshRun(merger.Status, cfg.RerunGeneration, generation) ||
		(merger.Status == models.StatusCompleted && !mergerCallback && cfg.MergedGeneration >= generation)
	if merger.Status != models.StatusBlocked && !rerun {
		return nil
	}
	cfg.RerunGeneration = generation
	merger.SwarmConfig, _ = cfg.JSON()
	return merger
}

// If the last worker finished during an older review, that review's completion
// triggers the next dispatch. Authorize it against the latest worker assignment.
func reviewSource(child *models.Task, children []models.Task, generation int) *models.Task {
	if child.SwarmRole == models.SwarmRoleWorker {
		return child
	}
	if child.SwarmRole == models.SwarmRoleReviewer {
		return currentSwarmWorker(children, generation)
	}
	return nil
}

func currentSwarmWorker(children []models.Task, generation int) *models.Task {
	for i := range children {
		worker := &children[i]
		if worker.SwarmRole != models.SwarmRoleWorker || worker.Status != models.StatusCompleted {
			continue
		}
		cfg, err := models.ParseSwarmConfig(worker.SwarmConfig)
		if err == nil && cfg.RerunGeneration == generation {
			return worker
		}
	}
	return nil
}

// Completion may record an outcome after revocation, but authorizing the next
// task requires current source, parent and destination identities.
func (s *SwarmService) dispatchCompletedChildSuccessor(ctx context.Context, parent, source, target *models.Task) error {
	sourceCtx, err := s.swarmChildRunContext(ctx, parent, source)
	if err != nil {
		return err
	}
	targetCtx, err := s.swarmChildRunContext(ctx, parent, target)
	if err != nil {
		return err
	}
	identities := persistence.SwarmWriteIdentities(sourceCtx)
	identities = append(identities, persistence.SwarmWriteIdentities(targetCtx)...)
	guarded := persistence.WithSwarmWriteIdentities(targetCtx, identities)
	if err := s.taskRepo.PrepareSwarmSuccessor(guarded, parent.ID, source.ID, target); err != nil {
		if errors.Is(err, persistence.ErrSwarmNotReady) {
			return nil
		}
		return err
	}
	target.Category = models.CategoryActive
	target.Status = models.StatusPending
	if s.workerSvc != nil {
		if _, err := s.swarmChildRunContext(guarded, parent, source); err != nil {
			return err
		}
		if _, err := s.swarmChildRunContext(guarded, parent, target); err != nil {
			return err
		}
		s.workerSvc.Submit(*target)
	}
	return nil
}

func hasActiveSwarmWorkBeforeIntegration(children []models.Task) bool {
	for _, child := range children {
		if isMergerRole(child.SwarmRole) && (child.SwarmInputPending || child.SwarmExecutionActive) {
			return true
		}
		switch child.Status {
		case models.StatusPending, models.StatusQueued, models.StatusRunning:
			return true
		}
	}
	return false
}

func (s *SwarmService) handleChildCancelled(ctx context.Context, parent *models.Task, child *models.Task, parentCfg models.SwarmConfig) error {
	if parent == nil || child == nil {
		return nil
	}
	swarmStatus := "blocked"
	parentStatus := models.StatusBlocked
	switch child.SwarmRole {
	case models.SwarmRoleWorker:
		swarmStatus = "needs_coordination"
		parentCfg.LastError = fmt.Sprintf("worker %s was cancelled; coordinator must decide whether it is still required", child.ID)
	case models.SwarmRoleReviewer:
		swarmStatus = "needs_review"
		parentCfg.ReviewedGeneration = 0
		parentCfg.LastError = fmt.Sprintf("reviewer %s was cancelled; review must be rerun", child.ID)
	default:
		if !isMergerRole(child.SwarmRole) {
			return s.recomputeParentStatusLocked(ctx, parent.ID)
		}
		swarmStatus = "needs_integration"
		parentCfg.MergedGeneration = 0
		parentCfg.LastError = fmt.Sprintf("merger %s was cancelled; merge must be rerun", child.ID)
	}
	parent.SwarmConfig, _ = parentCfg.JSON()
	if err := s.taskRepo.UpdateSwarmFields(ctx, parent.ID, parent.SwarmRole, swarmStatus, parent.SwarmConfig, parent.SwarmSequence); err != nil {
		return err
	}
	if err := s.taskRepo.UpdateStatus(ctx, parent.ID, parentStatus); err != nil {
		return err
	}
	if parent.Category == models.CategoryCompleted {
		return s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryActive)
	}
	return nil
}

func (s *SwarmService) HandleParentFollowup(ctx context.Context, parentTaskID string, message string, modelSelection ...SwarmFollowupModelSelection) error {
	var selection *SwarmFollowupModelSelection
	if len(modelSelection) > 0 {
		selection = &modelSelection[0]
	}
	unlock := persistence.LockTaskLifecycle(parentTaskID)
	defer unlock()
	parent, err := s.taskRepo.GetByID(ctx, parentTaskID)
	if err != nil || parent == nil {
		return err
	}
	if parent != nil && parent.SwarmStatus == models.DynamicSwarm {
		return fmt.Errorf("dynamic swarms use ordinary task execution")
	}
	if s.workerSvc != nil {
		ctx, err = s.workerSvc.runPrincipalContext(ctx, *parent)
		if err != nil {
			return err
		}
	}
	beforeParent := *parent
	cfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	cfg.Generation++
	cfg.StopRevision++
	if cfg.Generation == 0 {
		cfg.Generation = 1
	}
	cfg.MergedGeneration = 0
	parent.SwarmConfig, _ = cfg.JSON()

	planner, err := s.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRolePlanner)
	if err != nil {
		return err
	}
	if planner == nil {
		return s.startFirstPlannerForFollowup(ctx, &beforeParent, parent.SwarmConfig, message, selection)
	}
	planner, err = s.taskRepo.GetByID(ctx, planner.ID)
	if err != nil {
		return err
	}
	if planner == nil {
		return fmt.Errorf("loading planner task for parent %s: task not found", parent.ID)
	}
	ctx, err = s.swarmChildRunContext(ctx, &beforeParent, planner)
	if err != nil {
		return err
	}
	beforePlanner := *planner
	planner.AgentID = parent.AgentID
	if selection != nil && selection.ModelID != "" {
		planner.AgentID = &selection.ModelID
	}
	planner.Prompt = coordinatorFollowupPrompt(parent.Prompt, message, cfg.Generation)
	planner.Status = models.StatusPending
	planner.Category = models.CategoryActive
	planner.SwarmStatus = "coordinating"
	plannerCfg, _ := models.ParseSwarmConfig(planner.SwarmConfig)
	plannerCfg.RerunGeneration = cfg.Generation
	setPlannerFollowupEffort(&plannerCfg, selection)
	planner.SwarmConfig, _ = plannerCfg.JSON()
	if err := s.taskRepo.PreparePlannerFollowup(ctx, &beforeParent, &beforePlanner, planner, parent.SwarmConfig); err != nil {
		return err
	}
	if s.workerSvc != nil {
		if _, err := s.swarmChildRunContext(ctx, parent, planner); err != nil {
			return err
		}
		s.workerSvc.ClearCancellationRequested(parent.ID)
		s.workerSvc.ClearCancellationRequested(planner.ID)
		s.workerSvc.Submit(*planner)
	}
	return nil
}

func (s *SwarmService) HandleChildFollowup(ctx context.Context, childTaskID string, message string) error {
	initialChild, err := s.taskRepo.GetByID(ctx, childTaskID)
	if err != nil || initialChild == nil || initialChild.SharedWorker() || initialChild.ParentTaskID == nil {
		return err
	}
	unlock := persistence.LockTaskLifecycle(*initialChild.ParentTaskID)
	defer unlock()
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	child, err := s.taskRepo.GetByID(ctx, childTaskID)
	if err != nil || child == nil || child.ParentTaskID == nil || !models.IsSwarmChildRole(child.SwarmRole) {
		return err
	}
	if child.SharedWorker() {
		return nil
	}
	parent, err := s.taskRepo.GetByID(ctx, *child.ParentTaskID)
	if err != nil || parent == nil {
		return err
	}
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	parentCfg.StopRevision++
	childCfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
	repairingFailure := child.Status == models.StatusFailed || child.SwarmStatus == "failed" || child.SwarmStatus == "followup_failed"
	swarmStatus := ""
	switch child.SwarmRole {
	case models.SwarmRoleWorker:
		if repairingFailure {
			if parentCfg.Generation <= 0 {
				parentCfg.Generation = 1
			}
		} else {
			parentCfg.Generation++
			if parentCfg.Generation == 0 {
				parentCfg.Generation = 1
			}
		}
		parentCfg.ReviewedGeneration = min(parentCfg.ReviewedGeneration, parentCfg.Generation-1)
		parentCfg.MergedGeneration = min(parentCfg.MergedGeneration, parentCfg.Generation-1)
		childCfg.RerunGeneration = parentCfg.Generation
		childCfg.CompletedGeneration = min(childCfg.CompletedGeneration, parentCfg.Generation-1)
		swarmStatus = "needs_review"
	case models.SwarmRoleReviewer:
		if parentCfg.Generation <= 0 {
			parentCfg.Generation = 1
		}
		parentCfg.MergedGeneration = min(parentCfg.MergedGeneration, parentCfg.Generation-1)
		childCfg.RerunGeneration = max(childCfg.RerunGeneration, parentCfg.Generation)
		childCfg.ReviewedGeneration = min(childCfg.ReviewedGeneration, parentCfg.Generation-1)
		swarmStatus = "needs_review"
	default:
		if !isMergerRole(child.SwarmRole) {
			return nil
		}
		if parentCfg.Generation <= 0 {
			parentCfg.Generation = 1
		}
		parentCfg.MergedGeneration = min(parentCfg.MergedGeneration, parentCfg.Generation-1)
		childCfg.RerunGeneration = max(childCfg.RerunGeneration, max(parentCfg.ReviewedGeneration, parentCfg.Generation))
		childCfg.MergedGeneration = min(childCfg.MergedGeneration, parentCfg.Generation-1)
		swarmStatus = "needs_integration"
	}
	if parentCfg.ReviewedGeneration < 0 {
		parentCfg.ReviewedGeneration = 0
	}
	if parentCfg.MergedGeneration < 0 {
		parentCfg.MergedGeneration = 0
	}
	if childCfg.CompletedGeneration < 0 {
		childCfg.CompletedGeneration = 0
	}
	if childCfg.ReviewedGeneration < 0 {
		childCfg.ReviewedGeneration = 0
	}
	if childCfg.MergedGeneration < 0 {
		childCfg.MergedGeneration = 0
	}
	parent.SwarmConfig, _ = parentCfg.JSON()
	if err := s.taskRepo.UpdateSwarmFields(ctx, parent.ID, parent.SwarmRole, swarmStatus, parent.SwarmConfig, parent.SwarmSequence); err != nil {
		return err
	}
	if err := s.taskRepo.UpdateStatus(ctx, parent.ID, models.StatusRunning); err != nil {
		return err
	}
	if err := s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryActive); err != nil {
		return err
	}
	child.SwarmConfig, _ = childCfg.JSON()
	child.SwarmStatus = "followup_pending"
	if s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(parent.ID)
		s.workerSvc.ClearCancellationRequested(child.ID)
	}
	return s.taskRepo.UpdateSwarmFields(ctx, child.ID, child.SwarmRole, child.SwarmStatus, child.SwarmConfig, child.SwarmSequence)
}

func (s *SwarmService) ReactivateParentForChildFollowupRetry(ctx context.Context, childTaskID string) error {
	initialChild, err := s.taskRepo.GetByID(ctx, childTaskID)
	if err != nil || initialChild == nil || initialChild.SharedWorker() || initialChild.ParentTaskID == nil {
		return err
	}
	unlock := persistence.LockTaskLifecycle(*initialChild.ParentTaskID)
	defer unlock()
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	child, err := s.taskRepo.GetByID(ctx, childTaskID)
	if err != nil || child == nil || child.ParentTaskID == nil || !models.IsSwarmChildRole(child.SwarmRole) || (child.SwarmStatus != "followup_pending" && child.SwarmStatus != "followup_failed") {
		return err
	}
	if child.SharedWorker() {
		return nil
	}
	parent, err := s.taskRepo.GetByID(ctx, *child.ParentTaskID)
	if err != nil || parent == nil {
		return err
	}
	parentCfg, err := models.ParseSwarmConfig(parent.SwarmConfig)
	if err != nil {
		return err
	}
	parentCfg.StopRevision++
	parent.SwarmConfig, err = parentCfg.JSON()
	if err != nil {
		return err
	}
	if err := s.taskRepo.UpdateSwarmFields(ctx, parent.ID, parent.SwarmRole, parent.SwarmStatus, parent.SwarmConfig, parent.SwarmSequence); err != nil {
		return err
	}
	if err := s.taskRepo.UpdateStatus(ctx, parent.ID, models.StatusRunning); err != nil {
		return err
	}
	if err := s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryActive); err != nil {
		return err
	}
	if s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(parent.ID)
		s.workerSvc.ClearCancellationRequested(child.ID)
	}
	if child.SwarmStatus == "followup_failed" {
		return s.taskRepo.UpdateSwarmFields(ctx, child.ID, child.SwarmRole, "followup_pending", child.SwarmConfig, child.SwarmSequence)
	}
	return nil
}

func (s *SwarmService) RerunRole(ctx context.Context, parentTaskID string, role models.SwarmRole) (*models.Task, error) {
	unlock := persistence.LockTaskLifecycle(parentTaskID)
	defer unlock()
	if role != models.SwarmRoleReviewer && !isMergerRole(role) {
		return nil, fmt.Errorf("unsupported swarm rerun role %q", role)
	}
	mergerRerun := isMergerRole(role)
	if mergerRerun {
		role = models.SwarmRoleMerger
	}
	parent, err := s.taskRepo.GetByID(ctx, parentTaskID)
	if err != nil || parent == nil {
		return nil, err
	}
	child, err := s.taskRepo.FindSwarmChildByRole(ctx, parentTaskID, role)
	if err == nil && child == nil && mergerRerun {
		child, err = s.taskRepo.FindSwarmChildByRole(ctx, parentTaskID, models.SwarmRoleLegacyIntegrator)
	}
	if err != nil || child == nil {
		return child, err
	}
	ctx, err = s.swarmChildRunContext(ctx, parent, child)
	if err != nil {
		return nil, err
	}
	if child.Status == models.StatusRunning || child.Status == models.StatusQueued || child.Status == models.StatusPending {
		return nil, ErrSwarmRoleActive
	}
	if s.execRepo != nil {
		active, err := s.execRepo.HasActiveTaskExecution(ctx, child.ID, "")
		if err != nil {
			return nil, err
		}
		if active {
			return nil, ErrSwarmRoleActive
		}
	}
	beforeParent, beforeChild := *parent, *child
	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	parentCfg.StopRevision++
	childCfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
	childCfg.RerunGeneration = max(childCfg.RerunGeneration, parentCfg.Generation)
	swarmStatus := "pending"
	if role == models.SwarmRoleReviewer {
		if parentCfg.MergedGeneration >= parentCfg.Generation {
			parentCfg.MergedGeneration = parentCfg.Generation - 1
			if parentCfg.MergedGeneration < 0 {
				parentCfg.MergedGeneration = 0
			}
		}
		parent.SwarmConfig, _ = parentCfg.JSON()
		parent.SwarmStatus = "needs_review"
		swarmStatus = "rerun_review"
	} else {
		if parentCfg.ReviewedGeneration > 0 && childCfg.RerunGeneration < parentCfg.ReviewedGeneration {
			childCfg.RerunGeneration = parentCfg.ReviewedGeneration
		}
		if parentCfg.MergedGeneration >= childCfg.RerunGeneration {
			parentCfg.MergedGeneration = childCfg.RerunGeneration - 1
			if parentCfg.MergedGeneration < 0 {
				parentCfg.MergedGeneration = 0
			}
		}
		parent.SwarmConfig, _ = parentCfg.JSON()
		parent.SwarmStatus = "needs_integration"
		swarmStatus = "rerun_integration"
	}

	child.SwarmStatus = swarmStatus
	child.SwarmConfig, _ = childCfg.JSON()
	if err := s.taskRepo.PrepareSwarmRerun(ctx, &beforeParent, &beforeChild, parent.SwarmConfig, child.SwarmConfig); err != nil {
		return nil, err
	}
	child.Category = models.CategoryActive
	child.Status = models.StatusPending
	if s.workerSvc != nil {
		if _, err := s.swarmChildRunContext(ctx, parent, child); err != nil {
			return nil, err
		}
		s.workerSvc.ClearCancellationRequested(parent.ID)
		s.workerSvc.ClearCancellationRequested(child.ID)
		s.workerSvc.Submit(*child)
	}
	return child, nil
}

func (s *SwarmService) RecomputeParentStatus(ctx context.Context, parentTaskID string) error {
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	defer s.signalProgressLocked()

	children, err := s.taskRepo.ListSwarmChildren(ctx, parentTaskID)
	if err != nil {
		return err
	}
	for _, role := range []models.SwarmRole{models.SwarmRoleWorker, models.SwarmRoleReviewer, models.SwarmRoleMerger, models.SwarmRoleLegacyIntegrator} {
		for i := range children {
			child := &children[i]
			if child.SwarmRole != role {
				continue
			}
			switch child.Status {
			case models.StatusCompleted, models.StatusFailed, models.StatusCancelled:
				if err := s.onChildCompletedLocked(ctx, child.ID); err != nil {
					return err
				}
			}
		}
	}
	return s.recomputeParentStatusLocked(ctx, parentTaskID)
}

func (s *SwarmService) recomputeParentStatusLocked(ctx context.Context, parentTaskID string) error {
	parent, err := s.taskRepo.GetByID(ctx, parentTaskID)
	if err != nil || parent == nil || !parent.LegacySwarmParent() {
		return err
	}
	if parent.Status == models.StatusCancelled {
		return nil
	}
	children, err := s.taskRepo.ListSwarmChildren(ctx, parent.ID)
	if err != nil {
		return err
	}
	if len(children) == 0 {
		return nil
	}

	parentCfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	status := models.StatusBlocked
	anyRunnable := false
	anyFailed := false
	anyCancelled := false
	anyBlocked := false
	for _, child := range children {
		switch child.Status {
		case models.StatusCancelled:
			anyCancelled = true
		case models.StatusFailed:
			anyFailed = true
		case models.StatusBlocked:
			anyBlocked = true
		}
	}
	for _, child := range children {
		if child.Status == models.StatusRunning {
			anyRunnable = true
			break
		}
		if !child.SwarmExecutionActive && !child.SwarmInputPending && child.Status != models.StatusPending && child.Status != models.StatusQueued {
			continue
		}
		// Downstream queues cannot run past a failed or cancelled prerequisite.
		// A repair queued on the prerequisite itself can still run.
		if (anyFailed || anyCancelled) && (child.SwarmRole == models.SwarmRoleReviewer || isMergerRole(child.SwarmRole)) {
			// Messages preserved by Stop wait for an explicit role rerun.
			if child.Status == models.StatusCancelled || !persistence.SwarmWorkersReady(children, parentCfg.Generation) ||
				(isMergerRole(child.SwarmRole) && !persistence.SwarmReviewReady(children, parentCfg)) {
				continue
			}
		}
		anyRunnable = true
		break
	}
	switch {
	case anyRunnable:
		status = models.StatusRunning
	case anyFailed:
		status = models.StatusFailed
	case anyBlocked:
		status = models.StatusBlocked
	case parentCfg.Generation > 0 && parentCfg.MergerEnabled && parentCfg.MergedGeneration >= parentCfg.Generation:
		if parent.Status == models.StatusFailed && parent.GitAutoError != "" {
			return nil
		}
		if merger := findMergerChild(children); merger != nil && merger.Status == models.StatusCompleted {
			status = models.StatusCompleted
		}
	case swarmCompleteWithoutMerger(children, parentCfg):
		status = models.StatusCompleted
		if parentCfg.MergedGeneration < parentCfg.Generation {
			parentCfg.MergedGeneration = parentCfg.Generation
			parent.SwarmConfig, _ = parentCfg.JSON()
			if err := s.taskRepo.UpdateSwarmFields(ctx, parent.ID, parent.SwarmRole, "current", parent.SwarmConfig, parent.SwarmSequence); err != nil {
				return err
			}
			parent.SwarmStatus = "current"
		}
	}
	if parent.Status != status {
		if err := s.taskRepo.UpdateStatus(ctx, parent.ID, status); err != nil {
			return err
		}
	}
	if status == models.StatusCompleted && parent.Category != models.CategoryCompleted {
		return s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryCompleted)
	}
	if status == models.StatusBlocked && !anyRunnable && parent.Category == models.CategoryActive {
		return s.taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryBacklog)
	}
	return nil
}

func swarmCompleteWithoutMerger(children []models.Task, parentCfg models.SwarmConfig) bool {
	if parentCfg.Generation <= 0 || parentCfg.MergerEnabled || !persistence.SwarmWorkersReady(children, parentCfg.Generation) {
		return false
	}
	return persistence.SwarmReviewReady(children, parentCfg)
}

func (s *SwarmService) CancelSwarm(ctx context.Context, parentTaskID string) error {
	unlock := persistence.LockTaskLifecycle(parentTaskID)
	defer unlock()
	return s.cancelSwarmLocked(ctx, parentTaskID)
}

// CancelSwarmObservedWithPending refuses to cascade an old Stop into a newer
// parent follow-up generation. The pending-input sweep shares this guard.
func (s *SwarmService) CancelSwarmObservedWithPending(ctx context.Context, observed *models.Task, cancelPending func() error) error {
	if observed == nil {
		return fmt.Errorf("swarm parent not found")
	}
	unlock := persistence.LockTaskLifecycle(observed.ID)
	defer unlock()
	current, err := s.taskRepo.GetByID(ctx, observed.ID)
	if err != nil {
		return err
	}
	if current == nil {
		return fmt.Errorf("swarm parent not found: %s", observed.ID)
	}
	return s.cancelSwarmObservedLocked(ctx, observed, current, cancelPending)
}

// Both cancellation paths hold the parent lifecycle lock through the cascade.
func (s *SwarmService) cancelSwarmObservedLocked(ctx context.Context, observed, current *models.Task, cancelPending func() error) error {
	observedCfg, err := models.ParseSwarmConfig(observed.SwarmConfig)
	if err != nil {
		return err
	}
	currentCfg, err := models.ParseSwarmConfig(current.SwarmConfig)
	if err != nil {
		return err
	}
	if current.Status != observed.Status || current.Category != observed.Category || currentCfg.Generation != observedCfg.Generation || currentCfg.StopRevision != observedCfg.StopRevision {
		return ErrTaskCancellationSuperseded
	}
	if cancelPending != nil {
		if err := cancelPending(); err != nil {
			applog.Infof("[swarm-svc] error cancelling pending thread inputs parent=%s: %v", observed.ID, err)
		}
	}
	if current.SwarmStatus == models.DynamicSwarm && s.taskSvc != nil {
		s.taskSvc.pauseGoalOnStop(context.WithoutCancel(ctx), current.ID)
	}
	if err := s.cancelSwarmLocked(ctx, observed.ID); err != nil {
		return err
	}
	// A pending lead has no execution callback to return it to Backlog.
	if current.SwarmStatus == models.DynamicSwarm && current.Category == models.CategoryActive {
		_, err = s.taskRepo.MoveCancelledToBacklogIfStillCancelled(context.WithoutCancel(ctx), current.ID)
		return err
	}
	return nil
}

// cancelSwarmLocked requires the parent lifecycle lock. The orchestration lock
// serializes the stop with child completion and stage promotion.
func (s *SwarmService) cancelSwarmLocked(ctx context.Context, parentTaskID string) error {
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	return s.cancelSwarmUnderOrchestrationLock(ctx, parentTaskID)
}

// cancelSwarmUnderOrchestrationLock requires both the parent lifecycle lock and
// the orchestration lock. Category moves hold both across the board write.
func (s *SwarmService) cancelSwarmUnderOrchestrationLock(ctx context.Context, parentTaskID string) error {
	ctx = context.WithoutCancel(ctx)
	if s.workerSvc != nil {
		s.workerSvc.MarkCancellationRequested(parentTaskID)
	}
	if err := s.taskRepo.UpdateStatus(ctx, parentTaskID, models.StatusCancelled); err != nil {
		return err
	}
	if s.workerSvc != nil {
		s.workerSvc.CancelRunningTask(parentTaskID)
	}
	// Promotion requires a running lead. Read the final membership after closing admission.
	children, err := s.taskRepo.ListSwarmChildren(ctx, parentTaskID)
	if err != nil {
		return err
	}
	var stopErrors []error
	if s.workerSvc != nil && s.workerSvc.llmSvc != nil && s.workerSvc.llmSvc.threadInputRepo != nil {
		for _, child := range children {
			if child.SharedWorker() {
				if err := s.workerSvc.llmSvc.threadInputRepo.CancelPendingForTask(ctx, child.ID); err != nil {
					stopErrors = append(stopErrors, err)
				}
			}
		}
	}
	// Mark every child before purging queues: a purge can dispatch other work.
	for _, child := range children {
		if child.Status != models.StatusPending && child.Status != models.StatusQueued && child.Status != models.StatusRunning && child.Status != models.StatusBlocked {
			continue
		}
		if s.workerSvc != nil {
			s.workerSvc.MarkCancellationRequested(child.ID)
		}
		if err := s.taskRepo.UpdateStatus(ctx, child.ID, models.StatusCancelled); err != nil {
			stopErrors = append(stopErrors, err)
		}
	}
	for _, child := range children {
		if child.Status != models.StatusPending && child.Status != models.StatusQueued && child.Status != models.StatusRunning && child.Status != models.StatusBlocked {
			continue
		}
		if s.workerSvc != nil {
			s.workerSvc.CancelRunningTask(child.ID)
			if err := s.workerSvc.CancelQueuedTask(ctx, child.ID, "Swarm was stopped by the user"); err != nil {
				stopErrors = append(stopErrors, err)
			}
		}
	}
	return errors.Join(stopErrors...)
}

func (s *SwarmService) applyCompletedPlannerExecution(ctx context.Context, planner *models.Task) (retErr error) {
	defer func() {
		if retErr != nil && planner != nil && planner.SwarmStatus != "planned" && planner.SwarmStatus != "invalid_plan" {
			s.recordPlannerApplicationError(ctx, planner, retErr)
		}
	}()
	parent, err := s.taskRepo.GetByID(ctx, *planner.ParentTaskID)
	if err != nil || parent == nil {
		return err
	}
	if parent.Status == models.StatusCancelled {
		return nil
	}
	children, err := s.taskRepo.ListSwarmChildren(ctx, *planner.ParentTaskID)
	if err != nil {
		return err
	}
	if hasExecutionChildren(children) && planner.SwarmStatus == "planned" {
		return s.RecomputeParentStatus(ctx, *planner.ParentTaskID)
	}
	if hasExecutionChildren(children) && planner.SwarmStatus != "planned" {
		parent, err := s.taskRepo.GetByID(ctx, *planner.ParentTaskID)
		if err != nil || parent == nil {
			return err
		}
		if !isFollowupPlannerApplication(planner, parent) && planner.SwarmStatus == "coordinating" {
			return s.RecomputeParentStatus(ctx, *planner.ParentTaskID)
		}
	}
	if s.execRepo == nil {
		return errors.New("swarm planner output unavailable: execution repository is not configured")
	}
	exec, err := s.execRepo.GetLatestCompletedByTask(ctx, planner.ID)
	if err != nil {
		return err
	}
	if exec == nil || strings.TrimSpace(exec.Output) == "" {
		return s.markPlannerOutputInvalid(ctx, planner, "planner completed without JSON output")
	}
	output, err := ParsePlannerOutputJSON(exec.Output)
	if err != nil {
		return s.markPlannerOutputInvalid(ctx, planner, fmt.Sprintf("invalid planner JSON: %v", err))
	}
	return s.ApplyPlannerOutput(ctx, planner.ID, output)
}

func (s *SwarmService) recordPlannerApplicationError(runCtx context.Context, planner *models.Task, cause error) {
	if planner == nil || planner.ParentTaskID == nil || cause == nil {
		return
	}
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
	defer cancel()
	storedPlanner, err := s.taskRepo.GetByID(ctx, planner.ID)
	if err != nil || storedPlanner == nil || storedPlanner.SwarmStatus == "invalid_plan" || storedPlanner.SwarmStatus == "planned" {
		return
	}
	message := fmt.Sprintf("applying planner output: %v", cause)
	parent, err := s.taskRepo.GetByID(ctx, *storedPlanner.ParentTaskID)
	if err != nil || parent == nil {
		return
	}
	if parent.Status == models.StatusCancelled {
		return
	}
	plannerStatus, parentStatus := "plan_apply_failed", "blocked"
	if isFollowupPlannerApplication(storedPlanner, parent) {
		plannerStatus, parentStatus = "coordinating", "needs_coordination"
	}
	if err := s.commitPlannerFailure(ctx, parent, storedPlanner, plannerStatus, "", parentStatus, message); err != nil {
		applog.Infof("[swarm] recording planner application error planner=%s: %v", storedPlanner.ID, err)
	}
}

func (s *SwarmService) persistMergerResultToParent(ctx context.Context, parentTaskID, mergerTaskID string) error {
	if s.execRepo == nil {
		return errors.New("swarm merger result unavailable: execution repository is not configured")
	}
	exec, err := s.execRepo.GetLatestCompletedByTask(ctx, mergerTaskID)
	if err != nil {
		return err
	}
	if exec == nil {
		return errors.New("swarm merger completed without a final execution")
	}
	if err := s.execRepo.UpsertSwarmParentResult(ctx, parentTaskID, exec.ID, exec.Output, exec.DiffOutput, exec.DurationMs); err != nil {
		return err
	}
	if strings.TrimSpace(exec.DiffOutput) != "" {
		return s.taskRepo.UpdateMergeStatus(ctx, parentTaskID, models.MergeStatusPending)
	}
	return nil
}

func (s *SwarmService) markPlannerOutputInvalid(ctx context.Context, planner *models.Task, message string) error {
	if planner == nil || planner.ParentTaskID == nil {
		return errors.New(message)
	}
	s.orchestration.Lock()
	defer s.orchestration.Unlock()
	parent, err := s.taskRepo.GetByID(ctx, *planner.ParentTaskID)
	if err != nil || parent == nil {
		return errors.New(message)
	}
	if parent.Status == models.StatusCancelled {
		return nil
	}
	stored, err := s.taskRepo.GetByID(ctx, planner.ID)
	if err != nil || stored == nil {
		return errors.New(message)
	}
	if err := s.commitPlannerFailure(ctx, parent, stored, "invalid_plan", models.StatusFailed, "blocked", message); err != nil {
		return errors.Join(errors.New(message), err)
	}
	*planner = *stored
	return errors.New(message)
}

func (s *SwarmService) swarmChildRunContext(ctx context.Context, parent, child *models.Task) (context.Context, error) {
	if parent == nil || child == nil || child.ParentTaskID == nil || *child.ParentTaskID != parent.ID || child.ProjectID != parent.ProjectID {
		return ctx, persistence.ErrProjectDenied
	}
	if s.workerSvc == nil {
		return ctx, nil
	}
	parentCtx, err := s.workerSvc.runPrincipalContext(ctx, *parent)
	if err != nil {
		return ctx, err
	}
	childCtx, err := s.workerSvc.runPrincipalContext(ctx, *child)
	if err != nil {
		return ctx, err
	}
	parentUser, parentOK := models.PrincipalFromContext(parentCtx)
	childUser, childOK := models.PrincipalFromContext(childCtx)
	if s.workerSvc.runIdentities != nil && parentOK && childOK {
		childCtx = persistence.WithSwarmWriteIdentities(childCtx, []persistence.SwarmWriteIdentity{
			{TaskID: parent.ID, ProjectID: parent.ProjectID, UserID: parentUser.UserID, AllowLegacyOwner: s.workerSvc.runAuthOff},
			{TaskID: child.ID, ProjectID: child.ProjectID, UserID: childUser.UserID, AllowLegacyOwner: s.workerSvc.runAuthOff},
		})
	}
	return childCtx, nil
}

func (s *SwarmService) submitIfRunnable(ctx context.Context, task *models.Task) error {
	if task.Status == models.StatusBlocked || task.Status == models.StatusRunning || task.Status == models.StatusQueued {
		return nil
	}
	if s.workerSvc != nil {
		var err error
		ctx, err = s.workerSvc.runPrincipalContext(ctx, *task)
		if err != nil {
			return err
		}
	}
	if task.Category != models.CategoryActive && task.Category != models.CategoryScheduled {
		if err := s.taskRepo.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
			return err
		}
		task.Category = models.CategoryActive
	}
	if task.Status != models.StatusPending {
		if err := s.taskRepo.UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
			return err
		}
		task.Status = models.StatusPending
	}
	if s.workerSvc != nil {
		s.workerSvc.ClearCancellationRequested(task.ID)
		s.workerSvc.Submit(*task)
	}
	return nil
}

func (s *SwarmService) ensureIntegrationWorktreeMetadata(ctx context.Context, parent *models.Task) error {
	if parent.WorktreePath != "" && parent.WorktreeBranch != "" {
		return nil
	}
	branch := swarmBranch(parent.Title, "integration", parent.ID)
	path := filepath.Join(".worktrees", branch)
	parent.WorktreePath = path
	parent.WorktreeBranch = branch
	return s.taskRepo.UpdateWorktreeInfo(ctx, parent.ID, path, branch)
}

func validatePlannerOutput(output PlannerOutput, parentCfg models.SwarmConfig) error {
	if len(output.Workers) == 0 {
		return errors.New("planner output must include at least one worker")
	}
	if parentCfg.MaxWorkers > 0 && len(output.Workers) > parentCfg.MaxWorkers {
		return fmt.Errorf("planner output has %d workers, max is %d", len(output.Workers), parentCfg.MaxWorkers)
	}
	if parentCfg.ReviewerEnabled && strings.TrimSpace(output.ReviewerPrompt) == "" {
		return errors.New("reviewer_prompt is required")
	}
	if parentCfg.MergerEnabled && strings.TrimSpace(output.MergerPrompt) == "" {
		return errors.New("merger_prompt is required")
	}
	for i, w := range output.Workers {
		if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Prompt) == "" || strings.TrimSpace(w.WorkerKind) == "" || len(w.Ownership) == 0 {
			return fmt.Errorf("worker %d must include title, prompt, worker_kind, and ownership", i+1)
		}
		if err := models.ValidateWorkerIsolation(workerIsolation(w, parentCfg)); err != nil {
			return fmt.Errorf("worker %q: %w", w.Title, err)
		}
	}
	return nil
}

func validateFollowupPlannerOutput(output PlannerOutput, existing []models.Task, parentCfg models.SwarmConfig) error {
	workersByID := map[string]struct{}{}
	workerCount := 0
	newWorkers := 0
	for _, child := range existing {
		if child.SwarmRole == models.SwarmRoleWorker {
			workersByID[child.ID] = struct{}{}
			workerCount++
		}
	}
	for _, worker := range output.Workers {
		if strings.TrimSpace(worker.TaskID) == "" {
			newWorkers++
			continue
		}
		if _, ok := workersByID[worker.TaskID]; !ok {
			return fmt.Errorf("coordinator referenced unknown worker task %s", worker.TaskID)
		}
	}
	reconciledWorkers := len(followupCreatedWorkers(output, existing, parentCfg.Generation))
	missingWorkers := max(0, newWorkers-reconciledWorkers)
	if parentCfg.MaxWorkers > 0 && workerCount+missingWorkers > parentCfg.MaxWorkers {
		return fmt.Errorf("coordinator output would create %d workers, max is %d", workerCount+missingWorkers, parentCfg.MaxWorkers)
	}
	return nil
}

func followupCreatedWorkers(output PlannerOutput, existing []models.Task, generation int) []models.Task {
	referencedWorkerIDs := make(map[string]struct{}, len(output.Workers))
	for _, worker := range output.Workers {
		if taskID := strings.TrimSpace(worker.TaskID); taskID != "" {
			referencedWorkerIDs[taskID] = struct{}{}
		}
	}
	workers := make([]models.Task, 0)
	for _, child := range existing {
		if child.SwarmRole != models.SwarmRoleWorker {
			continue
		}
		if _, referenced := referencedWorkerIDs[child.ID]; referenced {
			continue
		}
		cfg, _ := models.ParseSwarmConfig(child.SwarmConfig)
		if cfg.RerunGeneration == generation {
			workers = append(workers, child)
		}
	}
	sort.SliceStable(workers, func(i, j int) bool {
		if workers[i].SwarmSequence != workers[j].SwarmSequence {
			return workers[i].SwarmSequence < workers[j].SwarmSequence
		}
		return workers[i].ID < workers[j].ID
	})
	return workers
}

func ParsePlannerOutputJSON(raw string) (PlannerOutput, error) {
	trimmed := strings.TrimSpace(raw)
	var output PlannerOutput
	if err := json.Unmarshal([]byte(trimmed), &output); err == nil {
		output.NormalizeMergerFields()
		return output, nil
	}
	var lastValidCandidate *PlannerOutput
	for _, candidate := range plannerOutputJSONCandidates(trimmed) {
		var candidateOutput PlannerOutput
		if err := json.Unmarshal([]byte(candidate), &candidateOutput); err != nil {
			continue
		}
		if len(candidateOutput.Workers) == 0 {
			continue
		}
		candidateOutput.NormalizeMergerFields()
		lastValidCandidate = &candidateOutput
	}
	if lastValidCandidate != nil {
		return *lastValidCandidate, nil
	}
	if err := json.Unmarshal([]byte(trimmed), &output); err != nil {
		return output, err
	}
	output.NormalizeMergerFields()
	return output, nil
}

func plannerOutputJSONCandidates(raw string) []string {
	var candidates []string
	addCandidate := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		for _, existing := range candidates {
			if existing == candidate {
				return
			}
		}
		candidates = append(candidates, candidate)
	}
	for _, candidate := range balancedPlannerJSONObjects(raw) {
		addCandidate(candidate)
	}
	return candidates
}

func balancedPlannerJSONObjects(raw string) []string {
	var candidates []string
	inString := false
	escaped := false
	depth := 0
	start := -1
	for i, r := range raw {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				inString = false
			}
			continue
		}
		switch r {
		case '"':
			if depth > 0 {
				inString = true
			}
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth == 0 {
				continue
			}
			depth--
			if depth == 0 && start >= 0 {
				candidates = append(candidates, raw[start:i+1])
				start = -1
			}
		}
	}
	return candidates
}

func maxWorkers(parent *models.Task) int {
	cfg, _ := models.ParseSwarmConfig(parent.SwarmConfig)
	if cfg.MaxWorkers <= 0 {
		return 3
	}
	return cfg.MaxWorkers
}

func workerIsolation(w PlannerWorker, parentCfg models.SwarmConfig) string {
	if w.Isolation != "" {
		return w.Isolation
	}
	if parentCfg.DefaultWorkerIsolation != "" {
		return parentCfg.DefaultWorkerIsolation
	}
	return "worktree"
}

func findChild(children []models.Task, role models.SwarmRole) *models.Task {
	for i := range children {
		if children[i].SwarmRole == role {
			return &children[i]
		}
	}
	return nil
}

func isMergerRole(role models.SwarmRole) bool {
	return role == models.SwarmRoleMerger || role == models.SwarmRoleLegacyIntegrator
}

func findMergerChild(children []models.Task) *models.Task {
	if child := findChild(children, models.SwarmRoleMerger); child != nil {
		return child
	}
	return findChild(children, models.SwarmRoleLegacyIntegrator)
}

func swarmBranch(title, kind, id string) string {
	return "swarm-" + slug(title) + "-" + slug(kind) + "-" + shortID(id)
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonSlug.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 24 {
		s = strings.Trim(s[:24], "-")
	}
	if s == "" {
		return "task"
	}
	return s
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" || id == "pending" {
		return "pending"
	}
	return id
}

func plannerPrompt(parentPrompt string, maxWorkers int) string {
	return fmt.Sprintf(`You are the planner for a swarm task.

Your only job is to decompose the goal into worker tasks and handoff instructions. You are not a worker, reviewer, or merger.

Goal:
%s

Role boundaries:
- Do not implement the requested feature or bug fix yourself.
- Do not modify, create, delete, format, or regenerate files.
- Do not run build, test, formatter, generator, git, or shell commands.
- Do not investigate the repository beyond what is necessary to name high-level ownership and read/write scopes.
- Delegate all implementation, verification, review, and merge work to workers, reviewer, and merger through the JSON fields.

Worker scheduling constraint:
- Every entry in workers runs immediately and in parallel with every other worker. There is no dependency scheduling between workers: you cannot make one worker wait for another worker to finish, and natural-language phrasing like "after the other workers complete" or "once implementation is done" inside a worker's title/prompt will NOT be enforced.
- Never create a worker whose job is to validate, test, or review the output of other workers in this same plan. That work belongs in reviewer_prompt (runs only after all required workers complete) and merger_prompt (runs only after the reviewer). Only put independent, immediately-runnable implementation objectives in workers.

Output contract:
- Return exactly one raw JSON object and nothing else.
- Do not wrap the JSON in Markdown fences.
- Do not include progress notes, tool transcripts, analysis, or prose outside the JSON object.
- The JSON object must contain workers and may contain reviewer_prompt, merger_prompt, and notes.

Create up to %d workers. Each worker must have a bounded objective, clear ownership, and an isolation mode that can start immediately without waiting on any other worker. Prefer non-overlapping write scopes.

JSON schema:
	{"workers":[{"title":"Backend worker","prompt":"Implement API/service changes...","worker_kind":"backend","ownership":["internal/service"],"isolation":"worktree","write_scope":["internal/service"],"read_scope":["."],"required":true}],"reviewer_prompt":"Review worker diffs...","merger_prompt":"Merge accepted worker outputs...","notes":"Optional short plan summary."}`, parentPrompt, maxWorkers)
}

func coordinatorFollowupPrompt(parentPrompt, followup string, generation int) string {
	return fmt.Sprintf(`You are coordinating a follow-up for an existing swarm task.

Your only job is to decide which workers need new delegated work. You are not a worker, reviewer, or merger.

Parent goal:
%s

Follow-up request:
%s

Role boundaries:
- Do not implement the follow-up yourself.
- Do not modify, create, delete, format, or regenerate files.
- Do not run build, test, formatter, generator, git, or shell commands.
- Do not investigate the repository beyond what is necessary to name affected workers and high-level scopes.
- Delegate all implementation, verification, review, and merge work to workers, reviewer, and merger through the JSON fields.

Worker scheduling constraint:
- Every entry in workers runs immediately and in parallel with every other worker, including carried-forward existing workers. There is no dependency scheduling between workers: natural-language phrasing like "after the other workers complete" inside a worker's title/prompt will NOT be enforced.
- Never create or update a worker whose job is to validate, test, or review the output of other workers in this plan. That work belongs in reviewer_prompt (runs only after all required workers complete) and merger_prompt (runs only after the reviewer).

Output contract:
- Return exactly one raw JSON object and nothing else.
- Do not wrap the JSON in Markdown fences.
- Do not include progress notes, tool transcripts, analysis, or prose outside the JSON object.
- The JSON object must contain workers and may contain reviewer_prompt, merger_prompt, and notes.

For existing affected workers, include their existing task_id. Omit unaffected workers. For new workers, omit task_id.

This is swarm generation %d. JSON schema:
	{"workers":[{"task_id":"existing-worker-task-id-if-applicable","title":"Backend worker","prompt":"Specific follow-up for this worker...","worker_kind":"backend","ownership":["internal/service"],"isolation":"worktree","write_scope":["internal/service"],"read_scope":["."],"required":true}],"reviewer_prompt":"Review only the changed/new worker outputs plus carried-forward completed workers...","merger_prompt":"Merge the updated accepted outputs into the parent final result...","notes":"Optional coordination summary."}`, parentPrompt, followup, generation)
}

func workerPrompt(parentPrompt string, worker PlannerWorker, worktreePath string) string {
	return fmt.Sprintf(`You are a worker in an OpenVibely swarm task.

Parent goal:
%s

Your objective:
%s

Ownership:
%s

Worktree:
%s

Stay inside your ownership unless the task is impossible without crossing it. If you cross ownership, say exactly what changed and why. Produce a concise summary, tests run, changed files, and any handoff notes for reviewer/merger.`, parentPrompt, worker.Prompt, strings.Join(worker.Ownership, ", "), worktreePath)
}

func reviewerPrompt(parentPrompt, prompt string) string {
	return fmt.Sprintf(`You are the reviewer for an OpenVibely swarm task.

Parent goal:
%s

Review instruction:
%s

Review the worker changes before merging. Check correctness, tests, conflicts, missing requirements, ownership violations, and cross-worker incompatibilities. Do not edit source files.

Return a structured report with accepted worker task ids, rejected or blocked worker task ids, required fixes, merge risks, and tests that should be run by the merger.`, parentPrompt, prompt)
}

func mergerPrompt(parentPrompt, prompt, worktree string) string {
	return fmt.Sprintf(`You are the merger for an OpenVibely swarm task.

Parent goal:
%s

Merge worktree:
%s

Merge instruction:
%s

Apply accepted worker changes into the parent merge worktree. Do not use a worker worktree as the final destination. If conflicts occur, stop and report the conflict. When merging succeeds, produce the final parent-facing summary, tests run, changed files, and final diff status.`, parentPrompt, worktree, prompt)
}

func AttachSwarmChildren(tasks []models.Task) []models.Task {
	childrenByParent := map[string][]models.Task{}
	out := make([]models.Task, 0, len(tasks))
	for _, task := range tasks {
		if models.IsSwarmChildRole(task.SwarmRole) && task.ParentTaskID != nil {
			childrenByParent[*task.ParentTaskID] = append(childrenByParent[*task.ParentTaskID], task)
			continue
		}
		out = append(out, task)
	}
	for i := range out {
		if out[i].SwarmRole == models.SwarmRoleParent {
			children := childrenByParent[out[i].ID]
			if len(children) == 0 {
				children = out[i].SwarmChildren
			}
			sort.SliceStable(children, func(a, b int) bool {
				if children[a].SwarmSequence != children[b].SwarmSequence {
					return children[a].SwarmSequence < children[b].SwarmSequence
				}
				return children[a].CreatedAt.Before(children[b].CreatedAt)
			})
			out[i].SwarmChildren = children
		}
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
