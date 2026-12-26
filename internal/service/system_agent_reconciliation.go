package service

import (
	"context"
	"slices"

	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type systemAgentPermissionMode int

const (
	systemAgentMemoryPermissions systemAgentPermissionMode = iota
	systemAgentFullPermissions
)

type systemAgentDeclarationSpec struct {
	systemKind     string
	key            string
	sourceRefs     []string
	permissionMode systemAgentPermissionMode
}

type systemAgentLifecycleHookReconcileResult struct {
	existing []models.AgentLifecycleHook
	desired  map[string]struct{}
}

// ensureSystemAgent keeps the existing ID, model choice and optional enabled
// setting. Only organization maintenance can retire older system profiles.
func ensureSystemAgent(ctx context.Context, repo persistence.AgentStore, want *models.Agent) (*models.Agent, error) {
	if persistence.ServerMaintenance(ctx) {
		ctx = persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID)
	}
	principal, user := models.PrincipalFromContext(ctx)
	if user && (principal.UserID == "" || principal.OrgID == "") {
		return nil, persistence.ErrOrgDenied
	}
	if !user {
		if org, scoped := persistence.MaintenanceOrg(ctx); !scoped || org == "" {
			return nil, persistence.ErrOrgDenied
		}
	}
	agent, err := repo.GetByKey(ctx, want.Key)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		agent, err = repo.GetBySystemKind(ctx, want.SystemKind)
		if err != nil {
			return nil, err
		}
	}
	if agent != nil && (agent.ProjectID != "" || agent.Scope != models.AgentScopeGlobal ||
		(agent.SystemKind != "" && agent.SystemKind != want.SystemKind)) {
		return nil, persistence.ErrOrgDenied
	}
	var duplicates []string
	if keys := models.SystemAgentLegacyKeys(want.SystemKind); len(keys) != 0 {
		rows, err := repo.ListIncludingArchived(ctx)
		if err != nil {
			return nil, err
		}
		legacy, ids := legacySystemAgents(rows, want.SystemKind, keys)
		duplicates = ids
		if agent == nil {
			agent = legacy
		}
	}
	if agent == nil {
		agent = want
		err = repo.Create(ctx, agent)
	} else if applySystemAgentDeclaration(agent, want) {
		err = repo.Update(ctx, agent)
	}
	if err != nil {
		return nil, err
	}
	if !user {
		for _, id := range duplicates {
			if id == agent.ID {
				continue
			}
			cleaner, ok := repo.(persistence.SystemAgentCleaner)
			if !ok {
				return nil, persistence.ErrOrgDenied
			}
			if err := cleaner.DeleteLegacySystemAgent(ctx, agent.ID, id); err != nil {
				return nil, err
			}
		}
	}
	return agent, nil
}

// Pick a live upgrade candidate in declaration order. Archived duplicates
// remain eligible for cleanup, but are never restored as the current agent.
func legacySystemAgents(rows []models.Agent, kind string, keys []string) (*models.Agent, []string) {
	var candidate *models.Agent
	var ids []string
	best := len(keys) + 1
	for i := range rows {
		old := &rows[i]
		rank := slices.Index(keys, old.Key)
		if old.IsLegacySystemAgent(kind) {
			ids = append(ids, old.ID)
		} else if rank < 0 || old.CreatedBy != models.AgentCreatedByAgent || old.SystemKind != old.Key {
			continue
		}
		// Generated profiles with a matching old key and kind but stale
		// project scope can be repaired in place, never deleted.
		if old.GeneratedStatus == models.AgentStatusArchived || old.ArchivedAt != nil {
			continue
		}
		if rank < 0 {
			rank = len(keys)
		}
		if rank < best {
			best, candidate = rank, old
		}
	}
	return candidate, ids
}

func systemAgentFromDeclaration(decl *agentlibrary.SkillDeclaration, spec systemAgentDeclarationSpec) *models.Agent {
	agent := &models.Agent{
		Name:                decl.Agent.AgentDisplayName(),
		Description:         decl.Agent.Description,
		SystemPrompt:        decl.Agent.SystemPrompt,
		Model:               firstNonEmptyString(decl.ModelDefaults.Model, "inherit"),
		Tools:               compactStrings(decl.Tools),
		ToolConfig:          toolConfigFromAgentDeclaration(decl.ToolConfig),
		Plugins:             compactStrings(decl.Plugins),
		MCPServers:          mcpServersFromAgentDeclaration(decl.MCPServers),
		Skills:              skillsFromBundledAgentIndex(decl.Agent.SystemPrompt),
		SystemKind:          spec.systemKind,
		Key:                 spec.key,
		Scope:               models.AgentScope(firstNonEmptyString(decl.Agent.Scope, string(models.AgentScopeGlobal))),
		ProjectID:           decl.Agent.ProjectID,
		SelectableAsPrimary: decl.Agent.SelectableAsPrimary,
		Enabled:             true,
		GeneratedStatus:     models.AgentStatusProtected,
		CreatedBy:           models.AgentCreatedBySystem,
		PermissionDefaults:  systemAgentPermissionDefaults(decl, spec.permissionMode),
		ModelDefaults: models.AgentModelDefaults{
			Model:       decl.ModelDefaults.Model,
			Temperature: decl.ModelDefaults.Temperature,
			MaxTokens:   decl.ModelDefaults.MaxTokens,
		},
		SourceRefs: append([]string(nil), spec.sourceRefs...),
	}
	if decl.Agent.Enabled != nil {
		agent.Enabled = *decl.Agent.Enabled
	}
	return agent
}

func systemAgentPermissionDefaults(decl *agentlibrary.SkillDeclaration, mode systemAgentPermissionMode) models.AgentPermissionDefaults {
	defaults := models.AgentPermissionDefaults{
		ReadTaskPrompt:     decl.Permissions.ReadTaskPrompt,
		ReadTaskExecution:  decl.Permissions.ReadTaskExecution,
		ReadProjectMemory:  decl.Permissions.ReadProjectMemory,
		WriteProjectMemory: decl.Permissions.WriteProjectMemory,
		UseShellOrTools:    decl.Permissions.UseShellOrTools,
	}
	if mode == systemAgentFullPermissions {
		defaults.ReadAgents = decl.Permissions.ReadAgents
		defaults.WriteAgents = decl.Permissions.WriteAgents
		defaults.ReadSkills = decl.Permissions.ReadSkills
		defaults.WriteSkills = decl.Permissions.WriteSkills
		defaults.ReadRepositoryFiles = decl.Permissions.ReadRepositoryFiles
		defaults.WriteRepositoryFiles = decl.Permissions.WriteRepositoryFiles
	}
	return defaults
}

func applySystemAgentDeclaration(agent, want *models.Agent) bool {
	changed := false
	set := func(ok bool, apply func()) {
		if ok {
			apply()
			changed = true
		}
	}
	set(agent.Name != want.Name, func() { agent.Name = want.Name })
	set(agent.Description != want.Description, func() { agent.Description = want.Description })
	set(agent.SystemPrompt != want.SystemPrompt, func() { agent.SystemPrompt = want.SystemPrompt })
	// Model is user-managed for protected system agents so users can pick a
	// concrete configured model without bundled declaration sync reverting it.
	set(!sameAgentToolsList(agent.Tools, want.Tools), func() { agent.Tools = append([]string(nil), want.Tools...) })
	set(!sameScopedToolConfig(agent.ToolConfig, want.ToolConfig), func() { agent.ToolConfig = want.ToolConfig })
	set(!sameSkillConfigs(agent.Skills, want.Skills), func() { agent.Skills = append([]models.SkillConfig(nil), want.Skills...) })
	set(agent.SystemKind != want.SystemKind, func() { agent.SystemKind = want.SystemKind })
	set(agent.Key != want.Key, func() { agent.Key = want.Key })
	set(agent.Scope != want.Scope, func() { agent.Scope = want.Scope })
	set(agent.ProjectID != want.ProjectID, func() { agent.ProjectID = want.ProjectID })
	set(agent.SelectableAsPrimary != want.SelectableAsPrimary, func() { agent.SelectableAsPrimary = want.SelectableAsPrimary })
	if IsRequiredSystemAgent(agent) {
		set(!agent.Enabled, func() { agent.Enabled = true })
	}
	set(agent.GeneratedStatus != want.GeneratedStatus, func() { agent.GeneratedStatus = want.GeneratedStatus })
	set(agent.CreatedBy == "" || agent.CreatedBy != want.CreatedBy, func() { agent.CreatedBy = want.CreatedBy })
	set(!sameStringSlice(agent.SourceRefs, want.SourceRefs), func() { agent.SourceRefs = append([]string(nil), want.SourceRefs...) })
	if !sameJSON(agent.PermissionDefaults, want.PermissionDefaults) {
		agent.PermissionDefaults = want.PermissionDefaults
		changed = true
	}
	if !sameJSON(agent.ModelDefaults, want.ModelDefaults) {
		agent.ModelDefaults = want.ModelDefaults
		changed = true
	}
	return changed
}

func reconcileDeclaredSystemAgentLifecycleHooks(ctx context.Context, lifecycleRepo persistence.LifecycleStore, agentID string, decl *agentlibrary.SkillDeclaration) (systemAgentLifecycleHookReconcileResult, error) {
	result := systemAgentLifecycleHookReconcileResult{desired: map[string]struct{}{}}
	if lifecycleRepo == nil || decl == nil {
		return result, nil
	}
	existing, err := lifecycleRepo.HooksByAgent(ctx, agentID)
	if err != nil {
		return result, err
	}
	for _, hook := range existing {
		if obsoleteCuratorHook(decl.Agent.Key, hook) {
			if err := lifecycleRepo.DeleteHook(ctx, hook.ID); err != nil {
				return result, err
			}
		}
	}
	result.existing = existing
	for when, hookDecl := range decl.LifecycleHooks {
		if when == "primary" {
			continue
		}
		hook := lifecycleHookFromAgentDeclaration(agentID, models.LifecycleWhen(when), hookDecl)
		result.desired[string(hook.When)+"/"+hook.SkillKey] = struct{}{}
		match := findAgentLifecycleHook(existing, hook.When, hook.SkillKey)
		if match == nil {
			if err := lifecycleRepo.CreateHook(ctx, hook); err != nil {
				return result, err
			}
			continue
		}
		hook.ID = match.ID
		hook.Enabled = match.Enabled
		if !sameLifecycleHook(match, hook) {
			if err := lifecycleRepo.UpdateHook(ctx, hook); err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

func obsoleteCuratorHook(kind string, hook models.AgentLifecycleHook) bool {
	return kind == models.AgentSystemKindSkillCurator && hook.When == models.LifecycleRouteTask && hook.SkillKey == "route_task" ||
		(kind == models.AgentSystemKindMemoryCurator || kind == "memory" || kind == "memory_consolidator") && ((hook.When == models.LifecycleRouteTask || hook.When == models.LifecycleBeforeRun) && hook.SkillKey == "recall_memory" || hook.When == models.LifecycleAfterComplete && hook.SkillKey == "update_memory")
}
