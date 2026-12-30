package service

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

const automationCapabilityLimit = 50

type AutomationCapabilitySnapshotBuilder struct {
	projectRepo      persistence.ProjectStore
	agentRepo        persistence.AgentStore
	taskRepo         persistence.TaskStore
	settingsRepo     persistence.SettingsStore
	githubAuthRepo   persistence.GitHubAuthStore
	githubConnection automationGitHubConnectionProvider
	llmConfigRepo    persistence.LLMConfigStore
}

func NewAutomationCapabilitySnapshotBuilder(projectRepo persistence.ProjectStore, agentRepo persistence.AgentStore, taskRepo persistence.TaskStore, settingsRepo persistence.SettingsStore) *AutomationCapabilitySnapshotBuilder {
	return &AutomationCapabilitySnapshotBuilder{projectRepo: projectRepo, agentRepo: agentRepo, taskRepo: taskRepo, settingsRepo: settingsRepo}
}

func (b *AutomationCapabilitySnapshotBuilder) SetGitHubAuthRepository(githubAuthRepo persistence.GitHubAuthStore) {
	b.githubAuthRepo = githubAuthRepo
}

func (b *AutomationCapabilitySnapshotBuilder) SetGitHubConnectionProvider(provider automationGitHubConnectionProvider) {
	b.githubConnection = provider
}

func (b *AutomationCapabilitySnapshotBuilder) SetLLMConfigRepository(llmConfigRepo persistence.LLMConfigStore) {
	b.llmConfigRepo = llmConfigRepo
}

func (b *AutomationCapabilitySnapshotBuilder) Build(ctx context.Context, projectID string) (models.AutomationCapabilitySnapshot, error) {
	return b.build(ctx, projectID, true, false, automationCapabilityLimit)
}

// BuildForEditor and validation need every selectable model, even when a saved
// selection falls outside the bounded snapshot used for generation.
func (b *AutomationCapabilitySnapshotBuilder) BuildForEditor(ctx context.Context, projectID string) (models.AutomationCapabilitySnapshot, error) {
	return b.build(ctx, projectID, true, false, 0)
}

// BuildForValidation builds the project capability data needed by Automation
// validation. It loads the compact selectable-Agent identity projection only
// when includeAgentReferences is true; full Agent configuration remains part of
// Build for description generation and other capability consumers.
func (b *AutomationCapabilitySnapshotBuilder) BuildForValidation(ctx context.Context, projectID string, includeAgentReferences bool) (models.AutomationCapabilitySnapshot, error) {
	return b.build(ctx, projectID, false, includeAgentReferences, 0)
}

func (b *AutomationCapabilitySnapshotBuilder) build(ctx context.Context, projectID string, includeAgentCapabilities, includeAgentReferences bool, modelLimit int) (models.AutomationCapabilitySnapshot, error) {
	var snapshot models.AutomationCapabilitySnapshot
	if b == nil || b.projectRepo == nil {
		return snapshot, errors.New("project repository is unavailable")
	}
	project, err := b.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return snapshot, err
	}
	if project == nil {
		return snapshot, errors.New("project not found")
	}
	snapshot.Project.ID = project.ID
	snapshot.Project.Name = project.Name
	snapshot.SupportedNodeTypes = customAutomationDescriptionNodeTypes()
	snapshot.SupportedRoles = supportedAutomationRoles()
	snapshot.Integrations = map[string]models.AutomationIntegrationCapability{
		"native": {Configured: true, ApprovalModes: []string{"notification_approval"}},
		"github": {Configured: b.githubConfigured(ctx, project), ApprovalModes: []string{"assignment", "pull_request_review"}},
	}
	snapshot.SafetyBoundaries = map[string]bool{
		"human_approval_required": true, "merge_requires_separate_authorization": true,
		"release_requires_separate_authorization": true, "deployment_requires_separate_authorization": true,
	}
	if b.agentRepo != nil {
		if includeAgentCapabilities {
			agents, listErr := b.agentRepo.ListSelectableForProject(ctx, projectID, automationCapabilityLimit)
			if listErr != nil {
				return snapshot, listErr
			}
			for _, agent := range agents {
				if len(snapshot.Agents) >= automationCapabilityLimit {
					break
				}
				if !agent.Enabled || agent.ArchivedAt != nil || !agent.SelectableAsPrimary || (agent.ProjectID != "" && agent.ProjectID != projectID) {
					continue
				}
				key := strings.TrimSpace(agent.Key)
				if key == "" {
					key = agent.ID
				}
				capabilities := append([]string(nil), agent.Tools...)
				sort.Strings(capabilities)
				snapshot.Agents = append(snapshot.Agents, models.AutomationCapabilityRef{ID: key, Name: agent.Name, Capabilities: capabilities})
			}
		} else if includeAgentReferences {
			references, listErr := b.agentRepo.ListSelectableReferencesForProject(ctx, projectID, automationCapabilityLimit)
			if listErr != nil {
				return snapshot, listErr
			}
			for _, reference := range references {
				key := strings.TrimSpace(reference.Key)
				if key == "" {
					key = reference.ID
				}
				snapshot.Agents = append(snapshot.Agents, models.AutomationCapabilityRef{ID: key})
			}
		}
	}
	if b.llmConfigRepo != nil {
		configs, listErr := b.llmConfigRepo.ListPickerOptions(ctx)
		if listErr != nil {
			return snapshot, listErr
		}
		for _, cfg := range configs {
			if modelLimit > 0 && len(snapshot.Models) >= modelLimit {
				break
			}
			name := strings.TrimSpace(cfg.Name)
			if name == "" {
				name = cfg.ID
			}
			snapshot.Models = append(snapshot.Models, models.AutomationCapabilityRef{ID: cfg.ID, Name: name, Capabilities: []string{strings.TrimSpace(cfg.Model)}})
		}
	}
	if b.taskRepo != nil {
		tasks, listErr := b.taskRepo.ListAutomationReusableTasks(ctx, projectID, automationCapabilityLimit)
		if listErr != nil {
			return snapshot, listErr
		}
		for _, task := range tasks {
			snapshot.ReusableResources = append(snapshot.ReusableResources, models.AutomationCapabilityRef{ID: task.ID, Name: task.Title, Capabilities: []string{"task"}})
		}
	}
	sort.Slice(snapshot.Agents, func(i, j int) bool { return capabilityRefLess(snapshot.Agents[i], snapshot.Agents[j]) })
	sort.Slice(snapshot.Models, func(i, j int) bool { return capabilityRefLess(snapshot.Models[i], snapshot.Models[j]) })
	sort.Slice(snapshot.ReusableResources, func(i, j int) bool {
		return capabilityRefLess(snapshot.ReusableResources[i], snapshot.ReusableResources[j])
	})
	return snapshot, nil
}

func capabilityRefLess(a, b models.AutomationCapabilityRef) bool {
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.ID < b.ID
}

func supportedAutomationRoles() []string {
	return customAutomationDescriptionRoles()
}

func (b *AutomationCapabilitySnapshotBuilder) githubConfigured(ctx context.Context, project *models.Project) bool {
	if b == nil || b.settingsRepo == nil || b.githubAuthRepo == nil || b.githubConnection == nil || project == nil {
		return false
	}
	inboxReady, err := automationGitHubAuthorizedInboxReady(ctx, b.githubAuthRepo, project.ID)
	if err != nil || !inboxReady {
		return false
	}
	repo, err := resolveAutomationProjectGitHubRepository(ctx, b.githubConnection, project)
	if err != nil {
		return false
	}
	if managed, configured := managedAutomationGitHub(ctx, b.githubConnection, repo); managed {
		return configured
	}
	mode, err := b.settingsRepo.Get(ctx, GitHubSettingAuthMode)
	if err != nil {
		return false
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != GitHubAuthModePAT && mode != GitHubAuthModeApp {
		return false
	}
	status, err := b.githubConnection.GetConnectionStatus(ctx)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(status.AuthMode), mode) && status.authConfigured()
}
