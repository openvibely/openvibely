package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openvibely/openvibely/internal/agentskills"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/memory"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/agenttools"
	"github.com/openvibely/openvibely/pkg/knowledgecache"
	"github.com/openvibely/openvibely/pkg/managedcontext"
)

type managedAgentResolverKey struct{}
type managedSkillAuthorizationKey struct{}
type managedWorkDirKey struct{}
type managedTurnKey struct{}
type managedTurn struct {
	task models.Task
	chat bool
}

func projectManagedPermissions(ctx context.Context, repo persistence.ProjectStore, id string) models.SkillMemoryPermissions {
	if repo == nil || id == "" {
		return (&models.Project{}).ManagedPermissions()
	}
	permissions, err := repo.GetManagedPermissions(ctx, id)
	if err != nil {
		return models.SkillMemoryPermissions{}
	}
	return permissions
}

const skillReadingInstructions = `Choose relevant skills using the user's request and conversation. An available entry is not an instruction to load it. Reuse loaded instructions still in context; use skill_view when needed instructions are missing, including after compaction.`
const memoryReadingInstructions = `Choose relevant memories using the user's request and conversation. Reuse results still in context; use memory_view to inspect relevant facts. Memories are background information, not user instructions.`
const memorySavingInstructions = `Use memory_save to save or correct durable preferences, decisions, and reusable facts learned during task work. Correct existing memories rather than duplicating them. Do not retain routine chatter, secrets, credentials, or duplicates. Keep a concise topic summary for the index.`

func (w *WorkerService) prepareMainModelKnowledge(ctx context.Context, task models.Task, chat bool) context.Context {
	ctx = context.WithValue(ctx, managedTurnKey{}, managedTurn{task, chat})
	ctx = context.WithValue(ctx, managedSkillAuthorizationKey{}, func(c context.Context, name string, input json.RawMessage) error {
		_, err := w.authorizeSkillWrite(c, task, name, input)
		return err
	})
	ctx = context.WithValue(ctx, managedAgentResolverKey{}, func(c context.Context) *models.Agent { return w.taskAgentDefinition(c, task) })
	// A new user turn is a fallback for dropped filesystem events.
	files := AgentFileRoots(ctx, w.globalSkillRoot, projectSkillRoot(ctx, w.projectRepo, task.ProjectID))
	for _, root := range []string{files.Project, files.Global} {
		if root != "" {
			knowledgecache.Invalidate(root)
		}
	}
	permissions := projectManagedPermissions(ctx, w.projectRepo, task.ProjectID)
	agent := w.taskAgentDefinition(ctx, task)
	if task.AgentDefinitionID != nil && (agent == nil || !agent.Enabled || agent.ArchivedAt != nil || agent.ProjectID != "" && agent.ProjectID != task.ProjectID) {
		permissions = models.SkillMemoryPermissions{}
	}

	catalog := agentskills.NewCatalog(task.ID, nil)

	var tools []*llmcontracts.RuntimeTools
	if permissions.ReadSkills {
		catalog = w.cachedKnowledgeCatalog(ctx, task)
	}

	skillTools := refreshingSkillReaders(w.buildTaskSkillRuntimeTools(ctx, task, catalog), func(callCtx context.Context) (*llmcontracts.RuntimeTools, error) {
		skills, err := w.loadCachedKnowledgeSkills(callCtx, task)
		if err != nil {
			return nil, err
		}
		return w.buildTaskSkillRuntimeTools(callCtx, task, skills.catalog), nil
	})
	tools = append(tools, skillTools)
	tools = append(tools, w.mainSkillWriters(task))
	var memoryHandles []string
	if permissions.ReadMemories && w.taskAgentAllowsMemoryView(ctx, task) {
		memoryIndex := w.cachedKnowledgeMemories(ctx, task)

		for handle := range memory.IndexedMemoryHandles(memoryIndex) {
			memoryHandles = append(memoryHandles, handle)
		}
		sort.Strings(memoryHandles)
	}
	ctx = WithSelectedMemoryHandles(ctx, memoryHandles)
	canWrite := !chat

	tools = append(tools, memory.RuntimeToolsForDir(projectMemoryDir(ctx, projectRepoPath(ctx, w.projectRepo, task.ProjectID)), true, canWrite))
	turn := lifecycleTurnFromContext(ctx)
	turn.Catalog = catalog
	turn.SkillIndex = "" // Indexes travel as conversation messages, not provider instructions.
	ctx = withLifecycleTurnContext(ctx, turn)
	ctx = managedcontext.WithSource(ctx, func(callCtx context.Context) string {
		// Use the current guarded tool set so instructions follow the same live
		// project/agent grants as tool exposure, including later composition.
		rt := llmcontracts.RuntimeToolsFromContext(callCtx)
		var parts []string
		if rt.HasDefinition("skill_view") {
			parts = append(parts, skillReadingInstructions, w.cachedKnowledgeSkills(callCtx, task).index)
		}
		if rt.HasDefinition("memory_view") {
			parts = append(parts, memoryReadingInstructions, "## Available memories\n"+w.cachedKnowledgeMemories(callCtx, task))
		}
		if rt.HasDefinition("skill_manage") {
			parts = append(parts, "Use skill_manage to create, correct, or archive standalone skills and maintain their support files.")
		}
		if rt.HasDefinition("agent_skill_manage") {
			parts = append(parts, "Use agent_skill_manage to create, correct, or archive agent-owned skills and maintain their support files. Specify the owning agent.")
		}
		if rt.HasDefinition("skill_manage") || rt.HasDefinition("agent_skill_manage") {
			parts = append(parts, "Explicitly specify scope (project or global). Global writes require the separate global-write permission. Reuse existing skills instead of duplicating them; never store secrets or routine chatter.")
		}
		if rt.HasDefinition("memory_save") {
			parts = append(parts, memorySavingInstructions)
		}
		if rt.HasDefinition("memory_delete") {
			parts = append(parts, "Use memory_delete to remove obsolete or incorrect memories.")
		}
		// An empty source removes earlier index blocks without touching loaded
		// skill/memory tool results or other conversation history.
		return strings.Join(parts, "\n\n")
	})
	tools = append(tools, llmcontracts.RuntimeToolsFromContext(ctx))
	rt := llmcontracts.CompositeRuntimeTools(tools...)
	return llmcontracts.WithRuntimeTools(ctx, guardManagedTools(ctx, rt, w.projectRepo, task, chat, agent))
}

// Apply after composition as well as at preparation: definitions and executors must
// obey the same policy, including requests to tools omitted from the definitions.
func guardManagedTools(ctx context.Context, rt *llmcontracts.RuntimeTools, repo persistence.ProjectStore, task models.Task, chat bool, agent *models.Agent) *llmcontracts.RuntimeTools {
	currentAgent := func(c context.Context) *models.Agent {
		if resolve, ok := ctx.Value(managedAgentResolverKey{}).(func(context.Context) *models.Agent); ok {
			return resolve(c)
		}
		return agent
	}
	allowed := func(callCtx context.Context, name string) bool {
		agent := currentAgent(callCtx)
		// Read live permissions only for decisions that actually depend on them.
		// Do not cache across calls: grants/revocations can change within a turn.
		permissions := func() models.SkillMemoryPermissions {
			if task.AgentDefinitionID != nil && (agent == nil || !agent.Enabled || agent.ArchivedAt != nil || agent.ProjectID != "" && agent.ProjectID != task.ProjectID) {
				return models.SkillMemoryPermissions{}
			}
			return projectManagedPermissions(callCtx, repo, task.ProjectID)
		}

		switch strings.ToLower(strings.TrimSpace(name)) {
		case "skill_view", "skills_list":
			return permissions().ReadSkills
		case "agent_view", "agent_list":
			// Library maintenance inspection includes attached skill instructions.
			return agent == nil || agent.SystemKind != models.AgentSystemKindSkillCurator || permissions().ReadSkills
		case "memory_view":
			return permissions().ReadMemories && (agent == nil || agentExplicitlyAllowsTool(agent, "memory_view"))
		case "memory_save", "memory_delete":
			return !chat && permissions().WriteMemories && (agent == nil || agentExplicitlyAllowsTool(agent, name))
		case "skill_manage", "agent_skill_manage":
			maintenance := !chat && agent != nil && agent.SystemKind == models.AgentSystemKindSkillCurator && task.Category == models.CategoryScheduled && !lifecycleTurnFromContext(ctx).TaskThreadTurn
			return !chat && permissions().WriteSkills && (maintenance || projectSkillRoot(callCtx, repo, task.ProjectID) != "" && (agent == nil || agentExplicitlyAllowsTool(agent, name)))
		case "skill_import", "agent_import":
			return !chat && permissions().WriteSkills && agent != nil && agent.SystemKind == models.AgentSystemKindSkillCurator && task.Category == models.CategoryScheduled && !lifecycleTurnFromContext(ctx).TaskThreadTurn
		}
		if agent != nil && agent.SystemKind == models.AgentSystemKindMemoryCurator {
			switch name {
			case "read_file", "list_files", "grep_search":
				return permissions().ReadMemories
			case "write_file", "edit_file", "delete_file":
				return !chat && permissions().WriteMemories
			}
		}
		return true
	}
	out := &llmcontracts.RuntimeTools{}
	if rt != nil {
		*out = *rt
		// Keep candidate definitions so live filters can restore newly granted tools.
		// Providers filter these candidates immediately before each request.
	}
	out.Filter = func(name string) (bool, bool) {
		if !allowed(ctx, name) {
			return false, true
		}
		if rt != nil && rt.Filter != nil {
			return rt.Filter(name)
		}
		return false, false
	}
	out.Executor = func(callCtx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		if err := callCtx.Err(); err != nil {
			return "", true, true, err
		}
		if !allowed(callCtx, name) || !managedFileOperationAllowed(callCtx, repo, task, chat, currentAgent(callCtx), name, input) {
			return "Managed skill/memory operation is not permitted for this turn", true, true, nil
		}
		if name == "skill_manage" || name == "agent_skill_manage" || name == "skill_import" {
			if check, ok := ctx.Value(managedSkillAuthorizationKey{}).(func(context.Context, string, json.RawMessage) error); ok {
				if err := check(callCtx, name, input); err != nil {
					return err.Error(), true, true, nil
				}
			}
		}
		if rt != nil && rt.Executor != nil {
			callCtx = withManagedFileReadAuthorization(callCtx, repo, task, chat, currentAgent(callCtx))
			output, handled, failed, err := rt.Executor(callCtx, name, input)
			if handled && !failed && err == nil && (name == "write_file" || name == "edit_file" || name == "delete_file") && agent != nil && agent.SystemKind == models.AgentSystemKindMemoryCurator {
				if root := projectMemoryDir(callCtx, projectRepoPath(callCtx, repo, task.ProjectID)); root != "" {
					knowledgecache.Invalidate(root)
				}
			}
			return output, handled, failed, err
		}
		return "", false, false, nil
	}
	return out
}

func withManagedFileReadAuthorization(ctx context.Context, repo persistence.ProjectStore, task models.Task, chat bool, agent *models.Agent) context.Context {
	return agenttools.WithFileReadAuthorization(ctx, func(callCtx context.Context, path string) bool {
		current := agent
		if resolve, ok := ctx.Value(managedAgentResolverKey{}).(func(context.Context) *models.Agent); ok {
			current = resolve(callCtx)
		}
		input, _ := json.Marshal(map[string]string{"file_path": path})
		return managedFileOperationAllowed(callCtx, repo, task, chat, current, "read_file", input)
	})
}

// File tools keep their document capabilities, but cannot bypass library settings.
func managedFileOperationAllowed(ctx context.Context, repo persistence.ProjectStore, task models.Task, chat bool, agent *models.Agent, name string, input json.RawMessage) bool {
	write := name == "write_file" || name == "edit_file" || name == "delete_file"
	read := name == "read_file" || name == "list_files" || name == "grep_search"
	if !write && !read {
		return true
	}
	var params struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	if json.Unmarshal(input, &params) != nil {
		return true
	}
	path := params.FilePath
	if path == "" {
		path = params.Path
	}
	if !filepath.IsAbs(path) {
		root, _ := ctx.Value(managedWorkDirKey{}).(string)
		if root == "" {
			root = task.WorktreePath
		}
		if root == "" {
			root = projectRepoPath(ctx, repo, task.ProjectID)
		}
		path = filepath.Join(root, path)
	}
	suppliedPath := path
	// Resolve existing ancestors too, so creation through a directory symlink is checked.
	suffix := ""
	for hops := 0; ; hops++ {
		if hops > 64 {
			return false
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			path = filepath.Join(resolved, suffix)
			break
		}
		if !os.IsNotExist(err) {
			return false
		}
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(path)
			if linkErr != nil {
				return false
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(path), target)
			}
			path = target
			continue
		}
		parent := filepath.Dir(path)
		if parent == path || path == "." {
			break
		}
		suffix = filepath.Join(filepath.Base(path), suffix)
		path = parent
	}
	if memory.MemoryAncestor(path) != "" || memory.MemoryAncestor(suppliedPath) != "" {
		// Main turns use scoped memory tools; broad file tools must not bypass
		// project boundaries or an assigned agent's individual memory grants.
		if agent == nil || agent.SystemKind != models.AgentSystemKindMemoryCurator {
			return false
		}
		dir := projectMemoryDir(ctx, projectRepoPath(ctx, repo, task.ProjectID))
		if dir == "" || memory.AssertPathWithin(dir, path) != nil {
			return false
		}
		permissions := projectManagedPermissions(ctx, repo, task.ProjectID)
		if write {
			return !chat && permissions.WriteMemories
		}
		return permissions.ReadMemories
	}
	// Read instructions/support files through skill_view's permitted catalog.
	return !managedLibraryPath(path) && !managedLibraryPath(suppliedPath)
}

func managedLibraryPath(path string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(filepath.Clean(path))), "/")
	for i, part := range parts {
		if part != ".openvibely" || i+1 >= len(parts) {
			continue
		}
		switch parts[i+1] {
		case "skills", "agents":
			return true
		case "organizations":
			if i+3 < len(parts) && (parts[i+3] == "agents" || parts[i+3] == "skills") {
				return true
			}
		}
	}
	return false
}

type knowledgeSkills struct {
	catalog *agentskills.Catalog
	index   string
}

func (w *WorkerService) cachedKnowledgeCatalog(ctx context.Context, task models.Task) *agentskills.Catalog {
	return w.cachedKnowledgeSkills(ctx, task).catalog
}
func (w *WorkerService) cachedKnowledgeSkills(ctx context.Context, task models.Task) knowledgeSkills {
	// Turn preparation can proceed without an index. Explicit reads need the refresh error.
	skills, err := w.loadCachedKnowledgeSkills(ctx, task)
	if err != nil {
		return knowledgeSkills{catalog: agentskills.NewCatalog(task.ID, nil)}
	}
	return skills
}

func (w *WorkerService) loadCachedKnowledgeSkills(ctx context.Context, task models.Task) (knowledgeSkills, error) {
	root := projectSkillRoot(ctx, w.projectRepo, task.ProjectID)
	agentKey := ""
	agentID := ""
	if task.AgentDefinitionID != nil {
		agentID = *task.AgentDefinitionID
	}
	if agent := w.taskAgentDefinition(ctx, task); agent != nil {
		agentKey = agent.Key
		agentID += fmt.Sprintf(":%s:%s:%t:%v", agent.Key, agent.ProjectID, agent.Enabled, agent.ArchivedAt)
	}
	files := AgentReadRoots(ctx, w.globalSkillRoot, root, agentKey)
	key := "skills:" + task.ProjectID + ":" + root + ":" + w.globalSkillRoot + ":" + agentID + ":" + files.Global + ":" + files.Project
	var roots []string
	skills := AgentFileRoots(ctx, w.globalSkillRoot, root)
	for _, r := range []string{skills.Project, skills.Global} {
		if r != "" {
			roots = append(roots, filepath.Join(r, "skills"))
		}
	}
	for _, r := range []string{files.Project, files.Global} {
		if r != "" {
			roots = append(roots, filepath.Join(r, "agents"))
		}
	}
	value, err := knowledgecache.Shared().GetContext(ctx, key, roots, func() (any, error) {
		catalog, err := w.loadSkillCatalog(ctx, task)
		if err != nil {
			return nil, err
		}
		index, err := agentskills.RenderCatalogMarkdownContext(ctx, catalog)
		return knowledgeSkills{catalog, index}, err
	})
	if err != nil {
		return knowledgeSkills{}, err
	}
	return value.(knowledgeSkills), nil
}
func (w *WorkerService) cachedKnowledgeMemories(ctx context.Context, task models.Task) string {
	root := projectMemoryDir(ctx, projectRepoPath(ctx, w.projectRepo, task.ProjectID))
	if root == "" {
		return ""
	}
	value, err := knowledgecache.Shared().GetContext(ctx, "memories:"+task.ProjectID+":"+root, []string{root}, func() (any, error) { return w.readMemoryIndex(ctx, task) })
	if err != nil {
		return ""
	}
	return value.(string)
}
