package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/agentskills"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/memory"
	"github.com/openvibely/openvibely/internal/models"
)

func (w *WorkerService) buildSkillCatalog(ctx context.Context, task models.Task) *agentskills.Catalog {
	catalog, err := w.loadSkillCatalog(ctx, task)
	if err != nil {
		return agentskills.NewCatalog(task.ID, nil)
	}
	return catalog
}

func (w *WorkerService) loadSkillCatalog(ctx context.Context, task models.Task) (*agentskills.Catalog, error) {
	projectRoot := projectSkillRoot(ctx, w.projectRepo, task.ProjectID)
	if agent := w.taskAgentDefinition(ctx, task); agent != nil && agent.Key != "" {
		if !agent.Enabled || agent.ArchivedAt != nil || agent.ProjectID != "" && agent.ProjectID != task.ProjectID {
			return agentskills.NewCatalog(task.ID, nil), nil
		}
		roots := AgentReadRoots(ctx, w.globalSkillRoot, projectRoot, agent.Key)
		return agentskills.BuildAgentCatalogContext(ctx, task.ID, roots.Global, roots.Project, agent.Key)
	}
	roots := AgentFileRoots(ctx, w.globalSkillRoot, projectRoot)
	return agentskills.BuildCatalogContext(ctx, task.ID, roots.Global, roots.Project)
}

func (w *WorkerService) renderAvailableSkillsForTask(ctx context.Context, task models.Task, projectRoot string) string {
	if agent := w.taskAgentDefinition(ctx, task); agent != nil && agent.Key != "" {
		if !agent.Enabled || agent.ArchivedAt != nil || agent.ProjectID != "" && agent.ProjectID != task.ProjectID {
			return ""
		}
		roots := AgentReadRoots(ctx, w.globalSkillRoot, projectRoot, agent.Key)
		return agentskills.RenderAvailableAgentSkillsMarkdownContext(ctx, roots.Global, roots.Project, agent.Key)
	}
	roots := AgentFileRoots(ctx, w.globalSkillRoot, projectRoot)
	return agentskills.RenderAvailableSkillsMarkdownContext(ctx, roots.Global, roots.Project)
}

func (w *WorkerService) buildLifecycleReadRuntimeTools(ctx context.Context, task models.Task, catalog *agentskills.Catalog) *llmcontracts.RuntimeTools {
	if catalog == nil {
		return nil
	}
	var tools *llmcontracts.RuntimeTools
	if catalog.IsAgentOwned() {
		tools = agentskills.InspectSelectedSkillRuntimeTools(catalog)
	} else {
		var inspector agentskills.AgentInspector
		if w.agentRepo != nil {
			inspector = newAgentInspector(w.agentRepo, w.lifecycleRepo, w.CurrentLifecycleCatalog)
		}
		projectRoot := projectSkillRoot(ctx, w.projectRepo, task.ProjectID)
		roots := AgentFileRoots(ctx, w.globalSkillRoot, projectRoot)
		tools = agentskills.SkillRuntimeTools(catalog, roots.Global, roots.Project, inspector)
	}
	return w.instrumentSkillRuntimeTools(tools, catalog, skillAnalyticsContext{ProjectID: task.ProjectID, TaskID: task.ID, Source: models.SkillEventSourceLifecycleHook, Surface: models.SkillSurfaceLifecycleHook})
}

func (w *WorkerService) buildTaskSkillRuntimeTools(ctx context.Context, task models.Task, catalog *agentskills.Catalog) *llmcontracts.RuntimeTools {
	if catalog == nil {
		return nil
	}
	turn := lifecycleTurnFromContext(ctx)
	agentID := ""
	if turn.AssignedAgent != nil {
		agentID = turn.AssignedAgent.ID
	}
	return w.instrumentSkillRuntimeTools(agentskills.SelectedSkillRuntimeTools(catalog), catalog, skillAnalyticsContext{ProjectID: task.ProjectID, TaskID: task.ID, ThreadID: turnThreadID(task.ID, turn), AgentID: agentID, Source: models.SkillEventSourceManual, Surface: skillAnalyticsSurface(task, turn)})
}

func (w *WorkerService) buildTaskMemoryRuntimeTools(ctx context.Context, task models.Task, memories []memory.SelectedMemory) *llmcontracts.RuntimeTools {
	if w == nil || len(memories) == 0 || !w.taskAgentAllowsMemoryView(ctx, task) {
		return nil
	}
	repoPath := projectRepoPath(ctx, w.projectRepo, task.ProjectID)
	if strings.TrimSpace(repoPath) == "" {
		return nil
	}
	return memory.SelectedMemoryRuntimeToolsForDir(projectMemoryDir(ctx, repoPath), memories)
}

func (w *WorkerService) taskAgentAllowsMemoryView(ctx context.Context, task models.Task) bool {
	agent := w.taskAgentDefinition(ctx, task)
	if agent == nil {
		return true
	}
	for _, tool := range agent.Tools {
		if strings.EqualFold(strings.TrimSpace(tool), "memory_view") {
			return true
		}
	}
	return false
}

func (w *WorkerService) taskAgentDefinition(ctx context.Context, task models.Task) *models.Agent {
	if task.AgentDefinitionID == nil || *task.AgentDefinitionID == "" || w == nil || w.agentRepo == nil {
		return nil
	}
	agent, err := w.agentRepo.GetByID(ctx, *task.AgentDefinitionID)
	if err != nil {
		return nil
	}
	return agent
}

func (w *WorkerService) buildLifecycleRuntimeTools(ctx context.Context, task models.Task, catalog *agentskills.Catalog) *llmcontracts.RuntimeTools {
	if catalog == nil {
		return nil
	}
	var inspector agentskills.AgentInspector
	if w.agentRepo != nil {
		inspector = newAgentInspector(w.agentRepo, w.lifecycleRepo, w.CurrentLifecycleCatalog)
	}
	importer := w.buildLifecycleImporter(ctx, task)
	var recorder agentlibrary.MutationRecorder
	if w.mutationRecorder != nil {
		recorder = w.mutationRecorder(task)
	}
	projectRoot := projectSkillRoot(ctx, w.projectRepo, task.ProjectID)
	files := AgentFileRoots(ctx, w.globalSkillRoot, projectRoot)
	assignedAgent := w.taskAgentDefinition(ctx, task)
	assignedAgentKey := ""
	agentScope := "project"
	if assignedAgent != nil {
		assignedAgentKey = strings.TrimSpace(assignedAgent.Key)
		if strings.TrimSpace(string(assignedAgent.Scope)) == "global" {
			agentScope = "global"
		}
	}
	tools := lifecycleRuntimeTools(catalog, inspector, importer, recorder, files.Global, files.Project, assignedAgentKey, agentScope)
	// Detached lifecycle hooks do not inherit the main turn's permission guard.
	// Rebuild their mutation importer on each call so revocations take effect and
	// a disabled global-write grant never leaves a writable global root available.
	tools.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		permissions := projectManagedPermissions(ctx, w.projectRepo, task.ProjectID)
		name = strings.ToLower(strings.TrimSpace(name))
		switch name {
		case "skill_manage", "skill_import", "agent_skill_manage":
			if !permissions.WriteSkills {
				return "skill writing is not permitted", true, true, nil
			}
			roots := AgentFileRoots(ctx, w.globalSkillRoot, projectRoot)
			if !permissions.AllowGlobalSkillWrites {
				roots.Global = ""
			}
			scopedImporter := agentlibrary.NewImporter(roots, agentlibrary.NewRepoApplier(w.agentRepo, w.lifecycleRepo))
			return lifecycleRuntimeTools(catalog, inspector, scopedImporter, recorder, files.Global, files.Project, assignedAgentKey, agentScope).Executor(ctx, name, input)
		default:
			return lifecycleRuntimeTools(catalog, inspector, importer, recorder, files.Global, files.Project, assignedAgentKey, agentScope).Executor(ctx, name, input)
		}
	}
	return instrumentSkillEditRuntimeTools(w.skillAnalyticsRepo, tools, skillAnalyticsContext{ProjectID: task.ProjectID, TaskID: task.ID, AgentID: agentIDFromAgent(assignedAgent), Source: models.SkillEventSourceLifecycleHook, Surface: models.SkillSurfaceLifecycleHook})
}

func (w *WorkerService) buildLifecycleImporter(ctx context.Context, task models.Task) *agentlibrary.Importer {
	if w.agentRepo == nil || w.lifecycleRepo == nil {
		return nil
	}
	projectRoot := ""
	if w.projectRepo != nil && task.ProjectID != "" {
		projectRoot = projectSkillRoot(ctx, w.projectRepo, task.ProjectID)
	}
	roots := AgentFileRoots(ctx, w.globalSkillRoot, projectRoot)
	return agentlibrary.NewImporter(roots, agentlibrary.NewRepoApplier(w.agentRepo, w.lifecycleRepo))
}
