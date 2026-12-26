package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/service/authz"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/agentplugins"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/cardcursor"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/httpretry"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/mcpconfig"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/util"
	"github.com/openvibely/openvibely/web/templates/pages"
)

var (
	discoverPluginStateFn       = agentplugins.DiscoverState
	addMarketplaceFn            = agentplugins.AddMarketplace
	updateMarketplaceFn         = agentplugins.UpdateMarketplace
	removeMarketplaceFn         = agentplugins.RemoveMarketplace
	installPluginFn             = agentplugins.InstallPlugin
	uninstallPluginFn           = agentplugins.UninstallPlugin
	resetMarketplacesFn         = agentplugins.ResetDefaultMarketplaces
	resolvePluginBundleFn       = agentplugins.ResolveRuntimeBundle
	ensurePluginMCPRunningFn    = agentplugins.EnsurePluginMCPRunning
	reconcilePluginMCPRunningFn = agentplugins.ReconcileInstalledPluginMCPRunning
	pluginMCPRuntimeStateFn     = agentplugins.PluginMCPRuntimeState
	pluginServerNameMappingFn   = agentplugins.PluginServerNameMapping
)

type generatedAgentResponse struct {
	Name            string                   `json:"name"`
	Description     string                   `json:"description"`
	SystemPrompt    string                   `json:"system_prompt"`
	Model           string                   `json:"model"`
	Tools           []string                 `json:"tools"`
	Plugins         []string                 `json:"plugins,omitempty"`
	Skills          []models.SkillConfig     `json:"skills"`
	MCPServers      []models.MCPServerConfig `json:"mcp_servers,omitempty"`
	GenerationMode  string                   `json:"generation_mode,omitempty"` // llm | fallback
	GenerationError string                   `json:"generation_error,omitempty"`
}

var titleWordPattern = regexp.MustCompile(`[A-Za-z0-9]+`)

func defaultAgentTools() []string {
	return []string{"Read", "Grep", "Glob", "Bash", "memory_view"}
}

func containsAnyTerm(text string, terms ...string) bool {
	lower := strings.ToLower(text)
	for _, term := range terms {
		if strings.Contains(lower, strings.ToLower(term)) {
			return true
		}
	}
	return false
}

func defaultAgentToolsForDescription(description string) []string {
	tools := defaultAgentTools()
	if containsAnyTerm(description, "ui", "ux", "design", "frontend", "accessibility", "playwright", "screenshot", "browser") {
		tools = append(tools, "WebFetch", "WebSearch")
	}
	if containsAnyTerm(description, "implement", "fix", "refactor", "code", "component") {
		tools = append(tools, "Edit", "Write")
	}
	return normalizeAgentTools(tools)
}

func normalizeMCPServers(servers []models.MCPServerConfig) []models.MCPServerConfig {
	seen := map[string]struct{}{}
	normalized := make([]models.MCPServerConfig, 0, len(servers))
	for _, server := range servers {
		name := strings.TrimSpace(server.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := seen[key]; exists {
			continue
		}

		cmd := make([]string, 0, len(server.Command))
		for _, part := range server.Command {
			part = strings.TrimSpace(part)
			if part != "" {
				cmd = append(cmd, part)
			}
		}

		env := map[string]string{}
		for k, v := range server.Env {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k != "" {
				env[k] = v
			}
		}
		headers := map[string]string{}
		for k, v := range server.Headers {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k != "" {
				headers[k] = v
			}
		}

		normalized = append(normalized, models.MCPServerConfig{
			Name:    name,
			Type:    strings.TrimSpace(server.Type),
			Command: cmd,
			URL:     strings.TrimSpace(server.URL),
			Env:     env,
			Headers: headers,
		})
		seen[key] = struct{}{}
	}

	sort.Slice(normalized, func(i, j int) bool {
		return strings.ToLower(normalized[i].Name) < strings.ToLower(normalized[j].Name)
	})
	return normalized
}

func pickRelevantMCPServers(description string, discovered []models.MCPServerConfig) []models.MCPServerConfig {
	if len(discovered) == 0 {
		return nil
	}
	desc := strings.ToLower(description)
	keywords := []string{"playwright", "browser", "ui", "ux", "accessibility", "frontend", "screenshot"}

	var relevant []models.MCPServerConfig
	for _, server := range discovered {
		haystack := strings.ToLower(server.Name + " " + strings.Join(server.Command, " ") + " " + server.URL)
		for _, keyword := range keywords {
			if strings.Contains(desc, keyword) && strings.Contains(haystack, keyword) {
				relevant = append(relevant, server)
				break
			}
		}
	}
	if len(relevant) > 0 {
		return normalizeMCPServers(relevant)
	}
	return nil
}

func parseMCPServersFromSettingsFile(path string) ([]models.MCPServerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	servers, err := mcpconfig.ParseNestedServers(data, mcpconfig.ParseOptions{})
	if err != nil {
		return nil, err
	}
	return normalizeMCPServers(servers), nil
}

func discoverLocalMCPServers(workDir string) []models.MCPServerConfig {
	paths := make([]string, 0, 2)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"))
	}
	if workDir != "" {
		paths = append(paths, filepath.Join(workDir, ".claude", "settings.json"))
	}

	var combined []models.MCPServerConfig
	for _, path := range paths {
		servers, err := parseMCPServersFromSettingsFile(path)
		if err != nil {
			continue
		}
		combined = append(combined, servers...)
	}
	return normalizeMCPServers(combined)
}

func buildAllowedAgentModels(configs []models.LLMConfig) map[string]struct{} {
	allowed := make(map[string]struct{}, len(configs)*2)
	for _, cfg := range configs {
		if id := strings.TrimSpace(cfg.ID); id != "" {
			allowed[id] = struct{}{}
		}
		// Legacy Agent rows stored provider model slugs before this picker selected
		// concrete model configurations. Keep those values accepted so old forms and
		// generated drafts do not lose their explicit preference on save.
		if modelID := strings.TrimSpace(cfg.Model); modelID != "" {
			allowed[modelID] = struct{}{}
		}
	}
	return allowed
}

func normalizeAgentModel(model string, allowed map[string]struct{}) string {
	normalized := strings.TrimSpace(model)
	if normalized == "" {
		return "inherit"
	}
	if strings.EqualFold(normalized, "inherit") {
		return "inherit"
	}
	if _, ok := allowed[normalized]; ok {
		return normalized
	}
	return "inherit"
}

func agentToolsInclude(tools []string, tool string) bool {
	for _, existing := range tools {
		if existing == tool {
			return true
		}
	}
	return false
}

func validateScopedFilesDirectory(directory string) (string, error) {
	directory = strings.TrimSpace(directory)
	if directory == "" {
		return ".openvibely/memories", nil
	}
	normalizedInput := strings.ReplaceAll(directory, "\\", "/")
	if filepath.IsAbs(directory) || strings.HasPrefix(normalizedInput, "/") || strings.HasPrefix(normalizedInput, "~") || (len(normalizedInput) >= 2 && normalizedInput[1] == ':') {
		return "", fmt.Errorf("directory must be a project-relative directory")
	}
	cleaned := filepath.ToSlash(filepath.Clean(normalizedInput))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("directory must stay inside the project-relative directory scope")
	}
	return cleaned, nil
}

func normalizeAndValidateAgentToolConfig(agent *models.Agent) error {
	if agent == nil {
		return nil
	}
	if !agentToolsInclude(agent.Tools, models.AgentToolScopedFiles) {
		agent.ToolConfig.ScopedFiles = nil
		agent.ToolConfig.SkipDefaultTools = false
		agent.ToolConfig.DisableRuntimeWorktree = false
		return nil
	}
	for i := range agent.ToolConfig.ScopedFiles {
		directory, err := validateScopedFilesDirectory(agent.ToolConfig.ScopedFiles[i].Directory)
		if err != nil {
			return err
		}
		agent.ToolConfig.ScopedFiles[i].Directory = directory
	}
	return nil
}

func normalizeAgentTools(tools []string) []string {
	toolNameMap := make(map[string]string, len(models.AllAgentTools))
	for _, tool := range models.AllAgentTools {
		toolNameMap[strings.ToLower(tool)] = tool
	}
	// Shell and Process share the existing Bash permission.
	toolNameMap["shell"] = "Bash"

	seen := make(map[string]struct{}, len(tools))
	normalized := make([]string, 0, len(tools))
	for _, tool := range tools {
		trimmed := strings.TrimSpace(tool)
		if trimmed == "" {
			continue
		}
		canonical, ok := toolNameMap[strings.ToLower(trimmed)]
		if !ok {
			continue
		}
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		normalized = append(normalized, canonical)
	}

	if len(normalized) == 0 {
		return defaultAgentTools()
	}
	return normalized
}

func normalizeAgentPlugins(plugins []string) []string {
	return agentplugins.NormalizePluginIDs(plugins)
}

func normalizeGeneratedSkills(skills []models.SkillConfig, description string) []models.SkillConfig {
	normalized := make([]models.SkillConfig, 0, len(skills))
	for _, skill := range skills {
		name := strings.TrimSpace(skill.Name)
		content := strings.TrimSpace(skill.Content)
		if name == "" || content == "" {
			continue
		}
		normalized = append(normalized, models.SkillConfig{
			Name:        name,
			Description: strings.TrimSpace(skill.Description),
			Tools:       strings.TrimSpace(skill.Tools),
			Content:     content,
		})
		if len(normalized) >= 5 {
			break
		}
	}

	if len(normalized) == 0 {
		return buildFallbackSkills(description)
	}
	return normalized
}

func titleCaseWords(text string, maxWords int) string {
	parts := titleWordPattern.FindAllString(text, -1)
	if len(parts) == 0 {
		return "Custom Agent"
	}
	if len(parts) > maxWords {
		parts = parts[:maxWords]
	}
	for i := range parts {
		lower := strings.ToLower(parts[i])
		parts[i] = strings.ToUpper(lower[:1]) + lower[1:]
	}
	return strings.Join(parts, " ")
}

func buildFallbackSkills(description string) []models.SkillConfig {
	if containsAnyTerm(description, "ui", "ux", "design", "frontend", "accessibility", "playwright", "screenshot", "browser") {
		return []models.SkillConfig{
			{
				Name:        "ui-component-recon",
				Description: "Inspect target components and usage context before reviewing.",
				Tools:       "Read, Grep, Glob, Bash, WebFetch",
				Content: `Map the component's variants, states, and surrounding layout context first.
- Identify entry points and props.
- Capture constraints from design system tokens, spacing scale, and typography.
- Note interaction flows and error/empty/loading states before judging visuals.`,
			},
			{
				Name:        "playwright-visual-a11y-audit",
				Description: "Run screenshot-driven and accessibility-focused checks with browser tooling.",
				Tools:       "Bash, WebSearch, WebFetch",
				Content: `When browser automation is available (e.g., Playwright MCP), run a structured audit:
- Capture screenshots for default, hover, focus, active, disabled, and responsive breakpoints.
- Check keyboard navigation, focus order, focus visibility, and semantic roles.
- Flag contrast, touch target size, and motion/animation accessibility risks.
- Record concrete evidence tied to specific UI states.`,
			},
			{
				Name:        "actionable-design-feedback",
				Description: "Convert findings into prioritized, implementable recommendations.",
				Tools:       "Read, Edit, Write",
				Content: `Deliver feedback in priority order with concrete fixes:
- Severity: critical / high / medium / low.
- Problem: what users experience.
- Why: UX or accessibility principle being violated.
- Fix: exact implementation guidance (layout, copy, affordance, color, spacing, semantics).
- Validation: how to verify the fix after changes.`,
			},
		}
	}

	return []models.SkillConfig{
		{
			Name:        "scope-and-plan",
			Description: "Clarify scope and constraints before execution.",
			Tools:       "Read, Grep, Glob, Bash",
			Content:     "Identify objective, constraints, and key files first. Produce a concise plan before making changes.",
		},
		{
			Name:        "execute-and-verify",
			Description: "Perform focused execution with clear validation.",
			Tools:       "Read, Edit, Write, Bash",
			Content:     "Apply minimal, targeted changes and validate outcomes. Summarize results, risks, and next steps clearly.",
		},
	}
}

func fallbackGeneratedAgent(description string, discoveredMCP []models.MCPServerConfig) generatedAgentResponse {
	tools := defaultAgentToolsForDescription(description)
	relevantMCP := pickRelevantMCPServers(description, discoveredMCP)
	systemPrompt := fmt.Sprintf(`You are a specialist execution agent for: %s

Core behavior:
- Start by understanding context and constraints before acting.
- Be explicit about assumptions, tradeoffs, and risk.
- Prefer concrete, high-signal output over generic advice.
- If browser or MCP tools are available, use them to gather evidence.
- Provide actionable recommendations with clear priority and validation steps.`, description)

	return generatedAgentResponse{
		Name:         titleCaseWords(description, 3),
		Description:  description,
		SystemPrompt: systemPrompt,
		Model:        "inherit",
		Tools:        tools,
		Skills:       buildFallbackSkills(description),
		MCPServers:   relevantMCP,
	}
}

func normalizeGeneratedAgent(input generatedAgentResponse, description string, discoveredMCP []models.MCPServerConfig, allowedModels map[string]struct{}) generatedAgentResponse {
	normalized := input
	if strings.TrimSpace(normalized.Name) == "" {
		normalized.Name = titleCaseWords(description, 3)
	}
	if strings.TrimSpace(normalized.Description) == "" {
		normalized.Description = description
	}
	if strings.TrimSpace(normalized.SystemPrompt) == "" {
		normalized.SystemPrompt = fmt.Sprintf("You are a specialized agent focused on: %s.", description)
	}
	normalized.Model = normalizeAgentModel(normalized.Model, allowedModels)
	normalized.Tools = normalizeAgentTools(normalized.Tools)
	normalized.Skills = normalizeGeneratedSkills(normalized.Skills, description)
	normalized.MCPServers = normalizeMCPServers(normalized.MCPServers)
	if len(normalized.MCPServers) == 0 {
		normalized.MCPServers = pickRelevantMCPServers(description, discoveredMCP)
	}
	return normalized
}

func buildAgentGenerationPrompt(description string) string {
	return fmt.Sprintf(`Generate an agent definition.

User request:
"%s"

Return ONLY one JSON object with exactly these keys:
{
  "name": "string",
  "description": "string",
  "system_prompt": "string",
  "model": "inherit|configured model id from /models (e.g., claude-sonnet-5-5, gpt-5.4)",
  "tools": ["Read","Write","Edit","Bash","Glob","Grep","WebFetch","WebSearch","NotebookEdit"],
  "skills": [
    {"name":"string","description":"string","tools":"comma-separated tools","content":"string"}
  ],
  "mcp_servers": [
    {"name":"string","command":["binary","arg1"],"url":"","env":{"KEY":"VALUE"}}
  ]
}

Requirements:
- Produce 2-4 high-quality skills with concrete, actionable content.
- Avoid generic rewording; include practical workflow steps.
- If UI/UX or browser testing is requested, include at least one skill dedicated to screenshot-based and accessibility review.
- Treat this as pure text-in/JSON-out generation. Do not use or invoke tools, plugins, MCP servers, or shell commands.
- Do not reference plugin installation state, plugin IDs, or tool catalogs.
- No markdown, no explanations, no trailing text.`, description)
}

func shortGenerationError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	msg = strings.ReplaceAll(msg, "\n", " | ")
	if len(msg) > 280 {
		return msg[:280] + "..."
	}
	return msg
}

func parseSelectedPlugins(pluginsJSON string) []string {
	var selected []string
	pluginsJSON = strings.TrimSpace(pluginsJSON)
	if pluginsJSON == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(pluginsJSON), &selected); err != nil {
		return nil
	}
	return normalizeAgentPlugins(selected)
}

func validateInstalledPluginSelection(state models.PluginState, selected []string) error {
	if len(selected) == 0 {
		return nil
	}
	installed := map[string]struct{}{}
	for _, p := range state.Installed {
		id := strings.ToLower(strings.TrimSpace(p.ID))
		if id != "" {
			installed[id] = struct{}{}
		}
	}
	if len(installed) == 0 {
		return fmt.Errorf("selected plugins are not installed: %s", strings.Join(selected, ", "))
	}
	var invalid []string
	for _, id := range selected {
		key := strings.ToLower(strings.TrimSpace(id))
		if key == "" {
			continue
		}
		if _, ok := installed[key]; !ok {
			invalid = append(invalid, id)
		}
	}
	if len(invalid) > 0 {
		sort.Strings(invalid)
		return fmt.Errorf("selected plugins are not installed: %s", strings.Join(invalid, ", "))
	}
	return nil
}

func isPluginInstalled(state models.PluginState, pluginID string) bool {
	key := strings.ToLower(strings.TrimSpace(pluginID))
	if key == "" {
		return false
	}
	for _, p := range state.Installed {
		if strings.ToLower(strings.TrimSpace(p.ID)) == key {
			return true
		}
	}
	return false
}

func containsPluginID(ids []string, pluginID string) bool {
	key := strings.ToLower(strings.TrimSpace(pluginID))
	if key == "" {
		return false
	}
	for _, id := range ids {
		if strings.ToLower(strings.TrimSpace(id)) == key {
			return true
		}
	}
	return false
}

func (h *Handler) enablePluginForAgent(ctx context.Context, agentID, pluginID string) error {
	agentID = strings.TrimSpace(agentID)
	pluginID = strings.TrimSpace(pluginID)
	if agentID == "" {
		return fmt.Errorf("agent_id is required")
	}
	if pluginID == "" {
		return fmt.Errorf("plugin_id is required")
	}
	if h.agentRepo == nil {
		return fmt.Errorf("agent repository unavailable")
	}

	agent, err := h.agentRepo.GetByID(ctx, agentID)
	if err != nil {
		return fmt.Errorf("load agent: %w", err)
	}
	if agent == nil {
		return fmt.Errorf("agent not found")
	}
	if containsPluginID(agent.Plugins, pluginID) {
		return nil
	}

	nextPlugins := append(append([]string{}, agent.Plugins...), pluginID)
	validated, err := h.normalizeAndValidateSelectedPlugins(ctx, nextPlugins)
	if err != nil {
		return err
	}
	agent.Plugins = validated
	if err := h.agentRepo.Update(ctx, agent); err != nil {
		return fmt.Errorf("update agent plugins: %w", err)
	}
	h.publishAgentChanges(agent)
	return nil
}

func (h *Handler) installPluginForModalAgent(c echo.Context, pluginID, scope, agentID string) (warning string, installErr error, enableErr error) {
	ownerID := agentID
	if ownerID == "" {
		ownerID = c.QueryParam("agent_id")
	}
	projectID, err := h.settingsAgentProject(c, ownerID)
	if _, isRemote := remoteid.ServerOf(ownerID); !isRemote && ownerID != "" {
		var httpErr *echo.HTTPError
		if errors.As(err, &httpErr) && httpErr.Code == http.StatusNotFound {
			// Preserve Local install behavior: installing can succeed even if
			// attaching it to a removed Agent needs a separate retry.
			projectID, err = h.settingsAgentProject(c, "")
		}
	}
	if err != nil {
		return "", err, nil
	}
	if _, remoteProject := remoteid.ServerOf(projectID); !remoteProject {
		if _, remoteAgent := remoteid.ServerOf(agentID); !remoteAgent {
			// Only this local fast path skips the server-admin check in actPluginOperation.
			if err := h.requireServerAdmin(c.Request().Context()); err != nil {
				return "", err, nil
			}
			return h.installPluginOnOwner(c.Request().Context(), projectID, pluginID, scope, agentID)
		}
	}
	result, err := actPluginOperation(h, c.Request().Context(), pluginOperationArgs{ProjectID: projectID, AgentID: agentID, PluginID: pluginID, Scope: scope, Operation: "install"})
	if err != nil {
		return "", err, nil
	}
	if result.EnableError != "" {
		return result.Warning, nil, errors.New(result.EnableError)
	}
	return result.Warning, nil, nil
}

func (h *Handler) installPluginOnOwner(ctx context.Context, projectID, pluginID, scope, agentID string) (warning string, installErr error, enableErr error) {
	pluginID = strings.TrimSpace(pluginID)
	agentID = strings.TrimSpace(agentID)
	if pluginID == "" {
		return "", fmt.Errorf("plugin_id is required"), nil
	}

	alreadyInstalled := false
	if state, err := discoverPluginStateFn(ctx); err == nil {
		alreadyInstalled = isPluginInstalled(state, pluginID)
	}
	if !alreadyInstalled {
		if err := installPluginFn(ctx, pluginID, scope); err != nil {
			applog.Infof("[handler] InstallPlugin error: %v", err)
			h.createPluginRuntimeAlert(ctx, projectID, fmt.Sprintf("Plugin install failed: %s", pluginID), shortGenerationError(err))
			return "", err, nil
		}
	}

	workDir, err := os.Getwd()
	if err != nil || strings.TrimSpace(workDir) == "" {
		workDir = "."
	}
	startCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	warning = ""
	if err := ensurePluginMCPRunningFn(startCtx, []string{pluginID}, workDir); err != nil {
		warning = shortGenerationError(err)
		applog.Infof("[handler] InstallPlugin MCP startup warning plugin=%q: %v", pluginID, err)
		h.createPluginRuntimeAlert(ctx, projectID, fmt.Sprintf("Plugin MCP startup failed: %s", pluginID), warning)
	}

	if agentID == "" {
		return warning, nil, nil
	}
	if err := h.enablePluginForAgent(ctx, agentID, pluginID); err != nil {
		applog.Infof("[handler] InstallPlugin enable warning plugin=%q agent=%q: %v", pluginID, agentID, err)
		h.createPluginRuntimeAlert(ctx, projectID, fmt.Sprintf("Plugin enable failed: %s", pluginID), shortGenerationError(err))
		return warning, nil, fmt.Errorf("could not enable plugin for agent: %w", err)
	}
	return warning, nil, nil
}

func (h *Handler) normalizeAndValidateSelectedPlugins(ctx context.Context, selected []string) ([]string, error) {
	normalized := normalizeAgentPlugins(selected)
	if len(normalized) == 0 {
		return []string{}, nil
	}
	state, err := discoverPluginStateFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not validate installed plugins: %w", err)
	}
	if err := validateInstalledPluginSelection(state, normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}

type agentDialogFormOptions struct {
	operation                 string
	defaultMissingCollections bool
}

func (h *Handler) applyAgentDialogFormFields(c echo.Context, agent *models.Agent, opts agentDialogFormOptions) error {
	projectID, err := h.settingsAgentProject(c, c.QueryParam("agent_id"))
	if err != nil {
		return err
	}
	return h.applyAgentOwnerForm(c.Request().Context(), c, projectID, agent, opts)
}
func (h *Handler) applyAgentOwnerForm(ctx context.Context, c ownerForm, projectID string, agent *models.Agent, opts agentDialogFormOptions) error {
	if agent == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "agent is required")
	}
	operation := strings.TrimSpace(opts.operation)
	if operation == "" {
		operation = "Agent"
	}

	agent.Name = c.FormValue("name")
	agent.Description = c.FormValue("description")
	agent.SystemPrompt = c.FormValue("system_prompt")
	agent.Model = c.FormValue("model")

	modelPickerOptions, err := h.llmConfigRepo.ListPickerOptions(ctx)
	if err != nil {
		applog.Infof("[handler] %s listing model picker options failed: %v", operation, err)
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	agent.Model = normalizeAgentModel(agent.Model, buildAllowedAgentModels(modelPickerOptions))

	if toolsJSON := c.FormValue("tools_json"); toolsJSON != "" {
		if err := json.Unmarshal([]byte(toolsJSON), &agent.Tools); err != nil {
			applog.Infof("[handler] %s error parsing tools: %v", operation, err)
		}
	}
	if opts.defaultMissingCollections && agent.Tools == nil {
		agent.Tools = []string{}
	}
	agent.Tools = normalizeAgentTools(agent.Tools)

	if toolConfigJSON := c.FormValue("tool_config_json"); toolConfigJSON != "" {
		if err := json.Unmarshal([]byte(toolConfigJSON), &agent.ToolConfig); err != nil {
			applog.Infof("[handler] %s error parsing tool_config: %v", operation, err)
			return echo.NewHTTPError(http.StatusBadRequest, "Invalid tool configuration")
		}
	}
	if err := normalizeAndValidateAgentToolConfig(agent); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	if pluginsJSON := c.FormValue("plugins_json"); pluginsJSON != "" {
		if err := json.Unmarshal([]byte(pluginsJSON), &agent.Plugins); err != nil {
			applog.Infof("[handler] %s error parsing plugins: %v", operation, err)
		}
	}
	validatedPlugins, err := h.normalizeAndValidateSelectedPlugins(ctx, agent.Plugins)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	agent.Plugins = validatedPlugins

	if skillsJSON := c.FormValue("skills_json"); skillsJSON != "" {
		if err := json.Unmarshal([]byte(skillsJSON), &agent.Skills); err != nil {
			applog.Infof("[handler] %s error parsing skills: %v", operation, err)
		}
	}
	if opts.defaultMissingCollections && agent.Skills == nil {
		agent.Skills = []models.SkillConfig{}
	}

	if mcpJSON := c.FormValue("mcp_servers_json"); mcpJSON != "" {
		if err := json.Unmarshal([]byte(mcpJSON), &agent.MCPServers); err != nil {
			applog.Infof("[handler] %s error parsing mcp_servers: %v", operation, err)
		}
	}
	if opts.defaultMissingCollections && agent.MCPServers == nil {
		agent.MCPServers = []models.MCPServerConfig{}
	}

	if err := applyLifecycleAgentFormFields(c, agent); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if agent.Scope != models.AgentScopeProject {
		// The selected workspace is navigation state, not global Agent ownership.
		agent.ProjectID = ""
	}
	if owner := strings.TrimSpace(c.FormValue("agent_project_id")); owner != "" && agent.Scope == models.AgentScopeProject {
		current := projectID
		if models.IsAggregateProject(owner) || !models.InScope(ctx, owner) || (!models.IsAggregateProject(current) && current != owner) {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose a valid project for this Agent")
		}
		if agent.ProjectID != "" && agent.ProjectID != owner {
			return echo.NewHTTPError(http.StatusBadRequest, "Cannot change this Agent's project")
		}
		project, err := h.projectSvc.GetByID(ctx, owner)
		if err != nil || project == nil {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose a valid project for this Agent")
		}
		agent.ProjectID = project.ID
	}
	if agent.Scope == models.AgentScopeProject && strings.TrimSpace(agent.ProjectID) == "" {
		if pid := projectID; pid != "" && !models.IsAggregateProject(pid) {
			agent.ProjectID = pid
		}
	}
	if agent.Scope == models.AgentScopeProject && strings.TrimSpace(agent.ProjectID) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Choose a project for this Agent")
	}
	return nil
}

const (
	generateAgentTimeout               = 90 * time.Second
	generateAgentTransientRetryCount   = 2
	generateAgentTransientRetryDelay   = 750 * time.Millisecond
	generateAgentRepairOutputMaxLength = 8000
)

type generateAgentMalformedResponseError struct {
	modelName string
	cause     error
}

func (e *generateAgentMalformedResponseError) Error() string {
	if e == nil {
		return "model returned malformed JSON output"
	}
	if strings.TrimSpace(e.modelName) == "" {
		return "model returned malformed JSON output"
	}
	return fmt.Sprintf("model %s returned malformed JSON output", e.modelName)
}

func (e *generateAgentMalformedResponseError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func isGenerateAgentRequestCanceled(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(msg, "request canceled") || strings.Contains(msg, "context canceled")
}

func isGenerateAgentTransientTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	if strings.Contains(msg, "context deadline exceeded") {
		return true
	}
	return httpretry.IsRetryableError(err)
}

func isGenerateAgentMalformedModelOutputError(err error) bool {
	if err == nil {
		return false
	}
	var malformedErr *generateAgentMalformedResponseError
	if errors.As(err, &malformedErr) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "invalid json from model") {
		return true
	}
	if strings.Contains(msg, "subtype=invalid_json") {
		return true
	}
	if strings.Contains(msg, "malformed json") || strings.Contains(msg, "malformed output") {
		return true
	}
	if strings.Contains(msg, "invalid character") && strings.Contains(msg, "looking for beginning of value") {
		return true
	}
	return false
}

func buildGenerateAgentStrictRetryPrompt(basePrompt string, parseErr error) string {
	hint := "malformed or non-JSON output"
	if parseErr != nil {
		hint = shortGenerationError(parseErr)
	}
	return basePrompt + fmt.Sprintf(`

IMPORTANT RETRY INSTRUCTION:
- The previous attempt failed because the response was %s.
- Return ONLY strict JSON (no prose, no markdown fences, no prefix/suffix).
- The first non-whitespace character must be '{' and the last must be '}'.
- Do not execute tools, plugins, or MCP actions during this retry; return JSON directly.
- Include exactly these top-level keys: "name", "description", "system_prompt", "model", "tools", "skills", "mcp_servers".`, hint)
}

func buildGenerateAgentUserError(modelName string, err error) string {
	if isGenerateAgentRequestCanceled(err) {
		return fmt.Sprintf("%s: generation canceled because the request ended", modelName)
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "context deadline exceeded") {
		return fmt.Sprintf("%s: generation timed out after %s (default model request exceeded deadline)", modelName, generateAgentTimeout)
	}
	if isGenerateAgentMalformedModelOutputError(err) {
		return fmt.Sprintf("%s: model output was malformed, so a local template draft was used (try Generate again; switch the default model if this repeats)", modelName)
	}
	return fmt.Sprintf("%s: %s", modelName, shortGenerationError(err))
}

func extractBalancedJSONObjectCandidates(input string) []string {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil
	}

	const maxObjects = 8
	objects := make([]string, 0, maxObjects)
	depth := 0
	start := -1
	inString := false
	escaped := false

	for i := 0; i < len(input); i++ {
		ch := input[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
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
				objects = append(objects, input[start:i+1])
				start = -1
				if len(objects) >= maxObjects {
					return objects
				}
			}
		}
	}

	return objects
}

func isGeneratedAgentPayloadShape(payload map[string]json.RawMessage) bool {
	if len(payload) == 0 {
		return false
	}
	expectedKeys := []string{"name", "description", "system_prompt", "model", "tools", "skills", "mcp_servers"}
	matches := 0
	hasSystemPrompt := false
	for _, key := range expectedKeys {
		raw, ok := payload[key]
		if !ok || strings.TrimSpace(string(raw)) == "" || strings.TrimSpace(string(raw)) == "null" {
			continue
		}
		matches++
		if key == "system_prompt" {
			hasSystemPrompt = true
		}
	}
	if hasSystemPrompt {
		return true
	}
	return matches >= 2
}

func parseGeneratedAgentJSONPayload(payload string) (generatedAgentResponse, error) {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return generatedAgentResponse{}, fmt.Errorf("empty JSON payload")
	}

	var shape map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &shape); err != nil {
		return generatedAgentResponse{}, err
	}
	if !isGeneratedAgentPayloadShape(shape) {
		return generatedAgentResponse{}, fmt.Errorf("JSON payload does not match generated agent schema")
	}

	var generated generatedAgentResponse
	if err := json.Unmarshal([]byte(payload), &generated); err != nil {
		return generatedAgentResponse{}, err
	}
	return generated, nil
}

func stripGenerateAgentToolWrappers(output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ""
	}

	lines := strings.Split(trimmed, "\n")
	start := 0
	for start < len(lines) {
		line := strings.TrimSpace(lines[start])
		if line == "" {
			start++
			continue
		}
		if strings.HasPrefix(line, "[Using tool:") || strings.HasPrefix(line, "[Tool ") {
			start++
			continue
		}
		break
	}
	return strings.TrimSpace(strings.Join(lines[start:], "\n"))
}

func parseGeneratedAgentOutput(output string) (generatedAgentResponse, error) {
	cleaned := strings.TrimSpace(util.StripMarkdownFences(output))
	cleaned = stripGenerateAgentToolWrappers(cleaned)
	if cleaned == "" {
		return generatedAgentResponse{}, fmt.Errorf("empty model output")
	}

	candidates := make([]string, 0, 16)
	seen := map[string]struct{}{}
	addCandidate := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		if _, ok := seen[candidate]; ok {
			return
		}
		seen[candidate] = struct{}{}
		candidates = append(candidates, candidate)
	}

	addCandidate(cleaned)
	addCandidate(util.ExtractJSONObject(cleaned))
	for _, candidate := range extractBalancedJSONObjectCandidates(cleaned) {
		addCandidate(candidate)
	}

	var lastErr error
	for _, candidate := range candidates {
		if generated, err := parseGeneratedAgentJSONPayload(candidate); err == nil {
			return generated, nil
		} else {
			lastErr = err
		}

		var wrapper map[string]json.RawMessage
		if err := json.Unmarshal([]byte(candidate), &wrapper); err != nil {
			continue
		}
		for _, key := range []string{"agent", "data", "result", "output"} {
			raw, ok := wrapper[key]
			if !ok {
				continue
			}
			nested := strings.TrimSpace(string(raw))
			if nested == "" {
				continue
			}
			if strings.HasPrefix(nested, "\"") {
				var nestedStr string
				if err := json.Unmarshal(raw, &nestedStr); err == nil {
					nested = strings.TrimSpace(util.ExtractJSONObject(nestedStr))
					if nested == "" {
						nested = strings.TrimSpace(util.StripMarkdownFences(nestedStr))
					}
				}
			} else {
				extracted := util.ExtractJSONObject(nested)
				if extracted != "" {
					nested = extracted
				}
			}
			if nested == "" {
				continue
			}
			if generated, err := parseGeneratedAgentJSONPayload(nested); err == nil {
				return generated, nil
			} else {
				lastErr = err
			}
		}
	}

	if lastErr != nil {
		return generatedAgentResponse{}, lastErr
	}
	return generatedAgentResponse{}, fmt.Errorf("no JSON object found in model output")
}

func buildGenerateAgentRepairPrompt(rawOutput string) string {
	rawOutput = strings.TrimSpace(rawOutput)
	if rawOutput == "" {
		rawOutput = "(empty model output)"
	}
	rawOutput = util.TruncateWithSuffix(rawOutput, generateAgentRepairOutputMaxLength, "...[truncated]")

	return fmt.Sprintf(`The previous response was not valid JSON for an agent definition.

Rewrite it into strict JSON.
Return ONLY one JSON object with these keys:
- "name"
- "description"
- "system_prompt"
- "model"
- "tools"
- "skills"
- "mcp_servers"

Requirements:
- No markdown fences
- No prefix or suffix text
- "tools" must be an array of strings
- Do not execute tools, plugins, or MCP actions while rewriting.
- "skills" must be an array of objects with keys "name", "description", "tools", "content"
- "mcp_servers" must be an array of objects with keys "name", "command", "url", "env"
- Use "inherit" when model is unknown

Malformed source output:
<<<SOURCE
%s
SOURCE`, rawOutput)
}

func (h *Handler) repairGenerateAgentJSON(ctx context.Context, rawOutput string, cfg models.LLMConfig, workDir string) (generatedAgentResponse, error) {
	repairPrompt := buildGenerateAgentRepairPrompt(rawOutput)
	repairedOutput, _, err := h.llmSvc.CallAgentDirectNoTools(ctx, repairPrompt, nil, cfg, workDir)
	if err != nil {
		return generatedAgentResponse{}, fmt.Errorf("repair call failed: %w", err)
	}
	generated, err := parseGeneratedAgentOutput(repairedOutput)
	if err != nil {
		// Log the first 500 chars of the repaired output that still failed
		outputSample := repairedOutput
		if len(outputSample) > 500 {
			outputSample = outputSample[:500] + "..."
		}
		applog.Infof("[handler] GenerateAgent repair returned malformed JSON model=%s err=%v output=%q", cfg.Name, err, outputSample)
		return generatedAgentResponse{}, fmt.Errorf("repair parse failed: %w", err)
	}
	return generated, nil
}

func waitForGenerateAgentRetry(ctx context.Context) error {
	return httpretry.Wait(ctx, generateAgentTransientRetryDelay)
}

func (h *Handler) generateAgentWithLLM(ctx context.Context, prompt string, cfg models.LLMConfig, workDir string) (generatedAgentResponse, error) {
	generateCtx, cancel := context.WithTimeout(ctx, generateAgentTimeout)
	defer cancel()

	activePrompt := prompt
	var lastErr error
	for attempt := 1; attempt <= generateAgentTransientRetryCount; attempt++ {
		output, _, err := h.llmSvc.CallAgentDirectNoTools(generateCtx, activePrompt, nil, cfg, workDir)
		if err == nil {
			generated, parseErr := parseGeneratedAgentOutput(output)
			if parseErr == nil {
				if attempt > 1 {
					applog.Infof("[handler] GenerateAgent default model generation succeeded after retry attempt=%d/%d model=%s", attempt, generateAgentTransientRetryCount, cfg.Name)
				}
				return generated, nil
			}

			// Log the first 500 chars of the malformed output to diagnose the issue
			outputSample := output
			if len(outputSample) > 500 {
				outputSample = outputSample[:500] + "..."
			}
			applog.Infof("[handler] GenerateAgent malformed JSON output attempt=%d/%d model=%s err=%v output=%q", attempt, generateAgentTransientRetryCount, cfg.Name, parseErr, outputSample)
			repaired, repairErr := h.repairGenerateAgentJSON(generateCtx, output, cfg, workDir)
			if repairErr == nil {
				applog.Infof("[handler] GenerateAgent JSON repair succeeded attempt=%d/%d model=%s", attempt, generateAgentTransientRetryCount, cfg.Name)
				return repaired, nil
			}

			applog.Infof("[handler] GenerateAgent JSON repair failed attempt=%d/%d model=%s err=%v", attempt, generateAgentTransientRetryCount, cfg.Name, repairErr)
			lastErr = &generateAgentMalformedResponseError{modelName: cfg.Name, cause: parseErr}
			if generateCtx.Err() != nil {
				return generatedAgentResponse{}, generateCtx.Err()
			}
			if attempt >= generateAgentTransientRetryCount {
				return generatedAgentResponse{}, lastErr
			}
			activePrompt = buildGenerateAgentStrictRetryPrompt(prompt, parseErr)
			if err := waitForGenerateAgentRetry(generateCtx); err != nil {
				return generatedAgentResponse{}, err
			}
			continue
		}

		if isGenerateAgentMalformedModelOutputError(err) {
			applog.Infof("[handler] GenerateAgent provider returned malformed JSON error attempt=%d/%d model=%s err=%v", attempt, generateAgentTransientRetryCount, cfg.Name, err)
			repaired, repairErr := h.repairGenerateAgentJSON(generateCtx, err.Error(), cfg, workDir)
			if repairErr == nil {
				applog.Infof("[handler] GenerateAgent provider-error JSON repair succeeded attempt=%d/%d model=%s", attempt, generateAgentTransientRetryCount, cfg.Name)
				return repaired, nil
			}
			applog.Infof("[handler] GenerateAgent provider-error JSON repair failed attempt=%d/%d model=%s err=%v", attempt, generateAgentTransientRetryCount, cfg.Name, repairErr)
			lastErr = &generateAgentMalformedResponseError{modelName: cfg.Name, cause: err}
			if generateCtx.Err() != nil {
				return generatedAgentResponse{}, generateCtx.Err()
			}
			if attempt >= generateAgentTransientRetryCount {
				return generatedAgentResponse{}, lastErr
			}
			activePrompt = buildGenerateAgentStrictRetryPrompt(prompt, err)
			if err := waitForGenerateAgentRetry(generateCtx); err != nil {
				return generatedAgentResponse{}, err
			}
			continue
		}

		lastErr = err
		if generateCtx.Err() != nil {
			return generatedAgentResponse{}, generateCtx.Err()
		}
		if isGenerateAgentRequestCanceled(err) {
			return generatedAgentResponse{}, err
		}
		if attempt >= generateAgentTransientRetryCount || !isGenerateAgentTransientTimeoutError(err) {
			return generatedAgentResponse{}, err
		}

		applog.Infof("[handler] GenerateAgent transient generation failure attempt=%d/%d model=%s prompt_len=%d err=%v", attempt, generateAgentTransientRetryCount, cfg.Name, len(activePrompt), err)
		if err := waitForGenerateAgentRetry(generateCtx); err != nil {
			return generatedAgentResponse{}, err
		}
	}

	if lastErr != nil {
		return generatedAgentResponse{}, lastErr
	}
	return generatedAgentResponse{}, fmt.Errorf("generation failed for model %s", cfg.Name)
}

func (h *Handler) GenerateAgent(c echo.Context) error {
	description := strings.TrimSpace(c.FormValue("description"))
	selectedPlugins := parseSelectedPlugins(c.FormValue("plugins_json"))
	if description == "" {
		var body struct {
			Description string   `json:"description"`
			Plugins     []string `json:"plugins"`
		}
		if err := json.NewDecoder(c.Request().Body).Decode(&body); err == nil {
			description = strings.TrimSpace(body.Description)
			selectedPlugins = normalizeAgentPlugins(body.Plugins)
		}
	}
	if description == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "description is required")
	}

	projectID, err := h.settingsAgentProject(c, c.QueryParam("agent_id"))
	if err != nil {
		return err
	}
	generated, err := actGenerateAgent(h, c.Request().Context(), generateAgentArgs{ProjectID: projectID, AgentID: c.QueryParam("agent_id"), Description: description, Plugins: selectedPlugins})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, generated)
}

func (h *Handler) generateAgentOnOwner(ctx context.Context, projectID, description string, selectedPlugins []string) (generatedAgentResponse, error) {
	validatedPlugins, err := h.normalizeAndValidateSelectedPlugins(ctx, selectedPlugins)
	if err != nil {
		return generatedAgentResponse{}, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	selectedPlugins = validatedPlugins

	callCtx := ctx
	workDir, _ := os.Getwd()
	if models.IsAggregateProject(projectID) {
		// A combined/global draft has no repository-local tool configuration.
		workDir = ""
	}
	if projectID != "" {
		callCtx = llmcontracts.WithDirectUsageProject(callCtx, projectID)
		if h.projectSvc != nil {
			if project, getErr := h.projectSvc.GetByID(callCtx, projectID); getErr == nil && project != nil && strings.TrimSpace(project.RepoPath) != "" {
				workDir = project.RepoPath
			}
		}
	}
	discoveredMCP := discoverLocalMCPServers(workDir)
	generated := fallbackGeneratedAgent(description, discoveredMCP)
	generated.GenerationMode = "fallback"
	generated.Plugins = selectedPlugins
	allowedModels := map[string]struct{}{}

	if h.llmSvc == nil {
		generated.GenerationError = "LLM service unavailable"
		return normalizeGeneratedAgent(generated, description, discoveredMCP, allowedModels), nil
	}

	if h.llmConfigRepo == nil {
		generated.GenerationError = "Model configuration repository unavailable"
		return normalizeGeneratedAgent(generated, description, discoveredMCP, allowedModels), nil
	}

	modelPickerOptions, err := h.llmConfigRepo.ListPickerOptions(ctx)
	if err != nil {
		generated.GenerationError = fmt.Sprintf("Could not load model picker options: %s", shortGenerationError(err))
		return normalizeGeneratedAgent(generated, description, discoveredMCP, allowedModels), nil
	}
	allowedModels = buildAllowedAgentModels(modelPickerOptions)

	defaultModel, err := h.llmConfigRepo.GetDefault(ctx)
	if err != nil {
		generated.GenerationError = fmt.Sprintf("Could not load default model configuration: %s", shortGenerationError(err))
		return normalizeGeneratedAgent(generated, description, discoveredMCP, allowedModels), nil
	}
	if defaultModel == nil {
		generated.GenerationError = "No default model configuration available"
		return normalizeGeneratedAgent(generated, description, discoveredMCP, allowedModels), nil
	}

	prompt := buildAgentGenerationPrompt(description)
	startedAt := time.Now()
	llmGenerated, err := h.generateAgentWithLLM(callCtx, prompt, *defaultModel, workDir)
	duration := time.Since(startedAt)
	if err != nil {
		generated.GenerationError = buildGenerateAgentUserError(defaultModel.Name, err)
		if isGenerateAgentRequestCanceled(err) {
			applog.Infof("[handler] GenerateAgent default model generation canceled model=%s provider=%s prompt_len=%d duration=%s err=%v", defaultModel.Name, defaultModel.Provider, len(prompt), duration, err)
		} else if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "context deadline exceeded") {
			applog.Infof("[handler] GenerateAgent default model generation timed out model=%s provider=%s prompt_len=%d timeout=%s duration=%s err=%v", defaultModel.Name, defaultModel.Provider, len(prompt), generateAgentTimeout, duration, err)
		} else {
			applog.Infof("[handler] GenerateAgent default model generation failed model=%s provider=%s prompt_len=%d duration=%s err=%v", defaultModel.Name, defaultModel.Provider, len(prompt), duration, err)
		}
		return normalizeGeneratedAgent(generated, description, discoveredMCP, allowedModels), nil
	}

	normalized := normalizeGeneratedAgent(llmGenerated, description, discoveredMCP, allowedModels)
	normalized.Plugins = selectedPlugins
	normalized.GenerationMode = "llm"
	normalized.GenerationError = ""
	return normalized, nil
}

func writePluginJSONError(c echo.Context, err error) error {
	if errors.Is(err, authz.ErrDenied) {
		return projectAccessResponse(c, err)
	}
	var reconnect reconnectError
	var httpErr *echo.HTTPError
	if errors.As(err, &reconnect) || errors.As(err, &httpErr) {
		return err
	}

	return c.JSON(http.StatusBadRequest, map[string]interface{}{
		"ok":    false,
		"error": shortGenerationError(err),
	})
}

func (h *Handler) createPluginRuntimeAlert(ctx context.Context, projectID, title, message string) {
	if h.alertSvc == nil {
		return
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	title = strings.TrimSpace(title)
	message = strings.TrimSpace(message)
	if title == "" || message == "" {
		return
	}

	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	alert := &models.Alert{
		ProjectID: projectID,
		Type:      models.AlertCustom,
		Severity:  models.SeverityError,
		Title:     util.TruncateWithSuffix(title, 140, "..."),
		Message:   util.TruncateWithSuffix(message, 1000, "..."),
	}
	if err := h.alertSvc.Create(bgCtx, alert); err != nil {
		applog.Infof("[handler] createPluginRuntimeAlert error: %v", err)
	}
}

func decodePluginRequestBody(r io.Reader, dest interface{}) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	return dec.Decode(dest)
}

func (h *Handler) GetPluginState(c echo.Context) error {
	project, err := h.settingsAgentProject(c, c.QueryParam("agent_id"))
	if err != nil {
		return err
	}
	_, remoteProject := remoteid.ServerOf(project)
	_, remoteAgent := remoteid.ServerOf(c.QueryParam("agent_id"))
	if remoteProject || remoteAgent {
		state, err := actPluginState(h, c.Request().Context(), pluginOperationArgs{ProjectID: project, AgentID: c.QueryParam("agent_id")})
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, state)
	}
	ctx := c.Request().Context()
	state, err := discoverPluginStateFn(ctx)
	runtime := pluginMCPRuntimeStateFn()
	if err != nil {
		applog.Infof("[handler] GetPluginState error: %v", err)
		return c.JSON(http.StatusOK, map[string]interface{}{
			"marketplaces": []models.PluginMarketplace{},
			"installed":    []models.InstalledPlugin{},
			"available":    []models.AvailablePlugin{},
			"runtime":      enrichRuntimePluginIDs(ctx, runtime, nil),
			"error":        shortGenerationError(err),
		})
	}
	state.Runtime = enrichRuntimePluginIDs(ctx, runtime, state.Installed)
	return c.JSON(http.StatusOK, state)
}

// enrichRuntimePluginIDs annotates runtime entries with the owning plugin ID
// so the frontend can match runtime status to installed plugin rows.
func enrichRuntimePluginIDs(ctx context.Context, runtime []models.PluginRuntimeMCP, installed []models.InstalledPlugin) []models.PluginRuntimeMCP {
	if len(runtime) == 0 || len(installed) == 0 {
		return runtime
	}
	mapping := pluginServerNameMappingFn(ctx, installed)
	for i := range runtime {
		key := strings.ToLower(strings.TrimSpace(runtime[i].Name))
		if pid, ok := mapping[key]; ok {
			runtime[i].PluginID = pid
		}
	}
	return runtime
}

func (h *Handler) AddPluginMarketplace(c echo.Context) error {
	var payload struct {
		Source string `json:"source"`
		Scope  string `json:"scope"`
	}
	if err := decodePluginRequestBody(c.Request().Body, &payload); err != nil {
		return writePluginJSONError(c, err)
	}
	if err := addMarketplaceFn(c.Request().Context(), payload.Source, payload.Scope); err != nil {
		applog.Infof("[handler] AddPluginMarketplace error: %v", err)
		return writePluginJSONError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) UpdatePluginMarketplace(c echo.Context) error {
	name := strings.TrimSpace(c.Param("name"))
	if name == "" {
		return writePluginJSONError(c, fmt.Errorf("name is required"))
	}
	if err := updateMarketplaceFn(c.Request().Context(), name); err != nil {
		applog.Infof("[handler] UpdatePluginMarketplace error: %v", err)
		return writePluginJSONError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) DeletePluginMarketplace(c echo.Context) error {
	name := strings.TrimSpace(c.Param("name"))
	if name == "" {
		return writePluginJSONError(c, fmt.Errorf("name is required"))
	}
	if err := removeMarketplaceFn(c.Request().Context(), name); err != nil {
		applog.Infof("[handler] DeletePluginMarketplace error: %v", err)
		return writePluginJSONError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) InstallPlugin(c echo.Context) error {
	var payload struct {
		PluginID string `json:"plugin_id"`
		Scope    string `json:"scope"`
		AgentID  string `json:"agent_id"`
	}
	if err := decodePluginRequestBody(c.Request().Body, &payload); err != nil {
		return writePluginJSONError(c, err)
	}

	warning, installErr, enableErr := h.installPluginForModalAgent(c, payload.PluginID, payload.Scope, payload.AgentID)
	if installErr != nil {
		return writePluginJSONError(c, installErr)
	}

	resp := map[string]interface{}{"ok": true}
	if warning != "" {
		resp["warning"] = warning
	}
	if strings.TrimSpace(payload.AgentID) != "" {
		resp["enabled_for_agent"] = enableErr == nil
		if enableErr != nil {
			resp["enable_error"] = shortGenerationError(enableErr)
		}
	}
	return c.JSON(http.StatusOK, resp)
}

func (h *Handler) UninstallPlugin(c echo.Context) error {
	var payload struct {
		PluginID string `json:"plugin_id"`
	}
	if err := decodePluginRequestBody(c.Request().Body, &payload); err != nil {
		return writePluginJSONError(c, err)
	}
	projectID, err := h.settingsAgentProject(c, c.QueryParam("agent_id"))
	if err != nil {
		return err
	}
	if _, err := actPluginOperation(h, c.Request().Context(), pluginOperationArgs{ProjectID: projectID, AgentID: c.QueryParam("agent_id"), PluginID: payload.PluginID, Operation: "uninstall"}); err != nil {
		return writePluginJSONError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) uninstallPluginOnOwner(ctx context.Context, projectID, pluginID string) error {
	if err := uninstallPluginFn(ctx, pluginID); err != nil {
		applog.Infof("[handler] UninstallPlugin error: %v", err)
		h.createPluginRuntimeAlert(ctx, projectID, fmt.Sprintf("Plugin uninstall failed: %s", pluginID), shortGenerationError(err))
		return err
	}

	workDir, err := os.Getwd()
	if err != nil || strings.TrimSpace(workDir) == "" {
		workDir = "."
	}
	reconcileCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := reconcilePluginMCPRunningFn(reconcileCtx, workDir); err != nil {
		warning := shortGenerationError(err)
		applog.Infof("[handler] UninstallPlugin MCP reconcile warning plugin=%q: %v", pluginID, err)
		h.createPluginRuntimeAlert(ctx, projectID, fmt.Sprintf("Plugin MCP reconcile warning: %s", pluginID), warning)
	}

	return nil
}

func (h *Handler) ResetPluginMarketplaces(c echo.Context) error {
	if err := resetMarketplacesFn(c.Request().Context()); err != nil {
		applog.Infof("[handler] ResetPluginMarketplaces error: %v", err)
		return writePluginJSONError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func buildAgentModelOptions(configs []models.LLMConfig) []models.AgentModelOption {
	seen := make(map[string]struct{}, len(configs))
	options := make([]models.AgentModelOption, 0, len(configs))
	for _, cfg := range configs {
		value := strings.TrimSpace(cfg.ID)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		label := strings.TrimSpace(cfg.Name)
		model := strings.TrimSpace(cfg.Model)
		if label == "" {
			label = model
		} else if model != "" {
			label = fmt.Sprintf("%s (%s)", label, model)
		}
		if label == "" {
			label = value
		}
		badgeLabel := cfg.ModelLabel()
		if badgeLabel == "" {
			badgeLabel = strings.TrimSpace(cfg.Name)
		}
		options = append(options, models.AgentModelOption{Value: value, Label: label, BadgeLabel: badgeLabel})
		seen[value] = struct{}{}
	}
	return options
}

func (h *Handler) materializeDBAgentsInPages(c echo.Context) error {
	if h == nil || h.agentRepo == nil || h.agentSkillRoot == "" {
		return nil
	}
	ctx := cardcursor.With(c.Request().Context(), nil)
	projectRoot := h.currentProjectSkillRoot(c)
	usedKeys := h.usedAgentKeys(ctx, projectRoot)

	// Reserve every existing key before generating any legacy key so page
	// boundaries cannot cause two rows to receive the same directory name.
	for offset := 0; ; {
		rows, err := h.agentRepo.ListPage(ctx, cardPageMaxSize+1, offset, "")
		if err != nil {
			return err
		}
		agents, hasMore := cardPageItems(rows, cardPageMaxSize)
		for _, agent := range agents {
			if key := strings.TrimSpace(agent.Key); key != "" {
				usedKeys[key] = true
			}
		}
		if !hasMore || len(agents) == 0 {
			break
		}
		offset += len(agents)
	}

	for offset := 0; ; {
		rows, err := h.agentRepo.ListPage(ctx, cardPageMaxSize+1, offset, "")
		if err != nil {
			return err
		}
		agents, hasMore := cardPageItems(rows, cardPageMaxSize)
		for i := range agents {
			agent := agents[i]
			agentProjectRoot := h.projectRootForAgentMaterialization(c, &agent)
			if err := h.materializeAgentToDiskWithUsedKeys(c, &agent, agentProjectRoot, usedKeys, false); err != nil {
				applog.Infof("[handler] ListAgents materialize DB agent warning: %v", err)
				continue
			}
			if err := h.migrateLegacyAgentSkills(c, &agent, agentProjectRoot); err != nil {
				applog.Infof("[handler] ListAgents migrate legacy agent skills warning: %v", err)
			}
		}
		if !hasMore || len(agents) == 0 {
			break
		}
		offset += len(agents)
	}
	return nil
}

func (h *Handler) publishAgentChanges(agents ...*models.Agent) {
	if h.broadcaster == nil {
		return
	}
	projects := make(map[string]struct{})
	global := false
	for _, agent := range agents {
		if agent.Scope != models.AgentScopeProject {
			global = true
			continue
		}
		if agent.ProjectID != "" {
			projects[agent.ProjectID] = struct{}{}
		}
	}
	// Peers only receive project events, including on scope changes and mixed deletes.
	if global {
		h.broadcaster.PublishGlobalAgentsChanged()
	}
	for projectID := range projects {
		h.broadcaster.Publish(events.TaskEvent{Type: events.AgentsChanged, ProjectID: projectID})
	}
}

// A live client's agents_changed refresh may already contain newer cards.
func (h *Handler) agentSaveResponse(c echo.Context) error {
	if h.broadcaster != nil && c.Request().Header.Get("X-OpenVibely-Live-Save") == "agents" {
		return c.NoContent(http.StatusNoContent)
	}
	return h.ListAgents(c)
}

func (h *Handler) ListAgents(c echo.Context) error {
	// applog.Debugf("[handler] ListAgents requested htmx=%v", isHTMX(c))

	liveRefresh := c.Request().Header.Get("X-OpenVibely-Live-Refresh") == "agents"
	if !liveRefresh && h.agentLibraryMaintenanceSvc != nil {
		projectID := ""
		projectRoot := ""
		if resolvedProjectID, err := h.getCurrentProjectID(c); err == nil && resolvedProjectID != "" && c.QueryParam("scope") != "global" {
			projectID = resolvedProjectID
			if h.projectSvc != nil {
				if project, getErr := h.projectSvc.GetByID(c.Request().Context(), resolvedProjectID); getErr == nil && project != nil && strings.TrimSpace(project.RepoPath) != "" {
					projectRoot = filepath.Join(project.RepoPath, ".openvibely")
				}
			}
		}
		if models.IsAggregateProject(projectID) {
			projects, err := h.projectSvc.ListSelectorOptions(c.Request().Context())
			if err != nil {
				return err
			}
			projects = scopedProjects(c.Request().Context(), projects)
			// Sync each real project, keeping declarations tied to their owner.
			for _, project := range projects {
				full, err := h.projectSvc.GetByID(c.Request().Context(), project.ID)
				if err != nil {
					return err
				}
				if _, remote := remoteid.ServerOf(project.ID); remote {
					if _, err := actAgentMaintain(h, c.Request().Context(), agentMaintainArgs{ProjectID: project.ID}); err != nil {
						return err
					}
					continue
				}
				if full != nil && strings.TrimSpace(full.RepoPath) != "" {
					if err := h.agentLibraryMaintenanceSvc.SyncRootDeclarationsForProject(c.Request().Context(), filepath.Join(full.RepoPath, ".openvibely"), project.ID); err != nil {
						applog.Infof("[handler] ListAgents sync root declarations warning project=%s: %v", project.ID, err)
					}
				}
			}
			projectID = ""
		}
		if _, remote := remoteid.ServerOf(projectID); remote {
			if _, err := actAgentMaintain(h, c.Request().Context(), agentMaintainArgs{ProjectID: projectID}); err != nil {
				return err
			}
		} else if err := h.agentLibraryMaintenanceSvc.SyncRootDeclarationsForProject(c.Request().Context(), projectRoot, projectID); err != nil {
			applog.Infof("[handler] ListAgents sync root declarations warning: %v", err)
		}
	}
	page := h.parseCardPageRequest(c)
	if !liveRefresh && page.Page == 0 && page.Search == "" {
		if err := h.materializeDBAgentsInPages(c); err != nil {
			applog.Infof("[handler] ListAgents maintenance list warning: %v", err)
		}
	}

	currentProjectID, _ := h.getCurrentProjectID(c)
	agentFilter := persistence.AgentPageFilter{
		ProjectID: currentProjectID,
		Search:    page.Search,
		Enabled:   optionalBoolQuery(c, "enabled"),
		Scope:     allowlistedQuery(c, "scope", "", "global", "project"),
		Origin:    allowlistedQuery(c, "origin", "", "custom", "generated", "protected"),
		Sort:      allowlistedQuery(c, "sort", "name_asc", "name_asc", "name_desc", "updated_desc", "created_desc"),
	}
	agents, err := h.listManagedAgents(c, page.PageSize+1, page.Offset, agentFilter)
	if err != nil {
		applog.Infof("[handler] ListAgents error: %v", err)
		return err
	}
	agents, hasMore := finishCardPage(c, agents, page.PageSize)

	modelPickerOptions, err := h.llmConfigRepo.ListPickerOptions(c.Request().Context())
	if err != nil {
		applog.Infof("[handler] ListAgents listing model picker options failed: %v", err)
		return err
	}
	modelOptions := buildAgentModelOptions(modelPickerOptions)

	listState := pages.CardListState{
		ProjectID: currentProjectID,
		Search:    page.Search,
		Sort:      agentFilter.Sort,
		Filters: map[string]string{
			"enabled": optionalBoolString(agentFilter.Enabled),
			"scope":   agentFilter.Scope,
			"origin":  agentFilter.Origin,
		},
	}
	return h.renderCardBrowserPage(
		c, "Agents",
		currentProjectID,
		page,
		hasMore,
		pages.AgentsContentPageWithState(agents, modelOptions, hasMore, listState),
		func(projects []models.Project, projectID string) templ.Component {
			return pages.AgentsPageWithState(projects, projectID, agents, modelOptions, hasMore, listState)
		},
	)
}

func agentNameValidationHTTPError(err error) error {
	if errors.Is(err, persistence.ErrAgentNameRequired) {
		return echo.NewHTTPError(http.StatusBadRequest, "agent name is required")
	}
	if errors.Is(err, persistence.ErrSelectableAgentNameAlreadyExists) {
		return echo.NewHTTPError(http.StatusBadRequest, "enabled selectable primary agent name already exists")
	}
	return nil
}

func cleanupCreatedAgentMaterialization(ctx context.Context, agent *models.Agent, projectRoot, agentSkillRoot string) error {
	if agent == nil {
		return errors.New("agent cleanup is not configured")
	}
	key := strings.TrimSpace(agent.Key)
	if key == "" || agentSkillRoot == "" {
		return nil
	}

	scope := string(agent.Scope)
	if scope != string(models.AgentScopeProject) {
		scope = string(models.AgentScopeGlobal)
	}
	root := service.AgentFileRoots(ctx, agentSkillRoot, projectRoot).ExactRootForScope(scope)
	if root == "" {
		return nil
	}

	var cleanupErrs []error
	if err := os.RemoveAll(filepath.Join(root, "agents", key)); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	if _, err := agentlibrary.RemoveAgentIndexEntry(filepath.Join(root, "agents", "AGENTS.md"), key); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	return errors.Join(cleanupErrs...)
}

func rollbackCreatedAgent(c echo.Context, agent *models.Agent, projectRoot string, agentRepo persistence.AgentStore, agentSkillRoot string) error {
	if agent == nil || agentRepo == nil {
		return errors.New("agent rollback is not configured")
	}

	var cleanupErrs []error
	if err := agentRepo.Delete(contextFromEcho(c), agent.ID); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	if err := cleanupCreatedAgentMaterialization(contextFromEcho(c), agent, projectRoot, agentSkillRoot); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	return errors.Join(cleanupErrs...)
}

func (h *Handler) rollbackCreatedAgent(c echo.Context, agent *models.Agent, projectRoot string, cause error) error {
	if rollbackErr := rollbackCreatedAgent(c, agent, projectRoot, h.agentRepo, h.agentSkillRoot); rollbackErr != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("%v; failed to roll back created agent: %v", cause, rollbackErr))
	}
	return cause
}

func (h *Handler) CreateAgent(c echo.Context) error {
	if handled, err := h.saveRemoteAgent(c, ""); handled {
		return err
	}

	agent := models.Agent{}
	if err := h.applyAgentDialogFormFields(c, &agent, agentDialogFormOptions{operation: "CreateAgent", defaultMissingCollections: true}); err != nil {
		return err
	}

	applog.Infof("[handler] CreateAgent name=%q model=%s tools=%d skills=%d mcp=%d",
		agent.Name, agent.Model, len(agent.Tools), len(agent.Skills), len(agent.MCPServers))

	if err := h.agentRepo.Create(c.Request().Context(), &agent); err != nil {
		applog.Infof("[handler] CreateAgent error: %v", err)
		if httpErr := agentNameValidationHTTPError(err); httpErr != nil {
			return httpErr
		}
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	projectRoot := h.projectRootForAgentMaterialization(c, &agent)
	rollback := func(cause error) error {
		return h.rollbackCreatedAgent(c, &agent, projectRoot, cause)
	}
	if err := h.saveAgentLifecycleHooksFromForm(c, agent.ID); err != nil {
		return rollback(err)
	}
	if err := h.materializeAgentToDisk(c, &agent, projectRoot); err != nil {
		return rollback(err)
	}
	if err := h.migrateLegacyAgentSkills(c, &agent, projectRoot); err != nil {
		return rollback(err)
	}

	h.publishAgentChanges(&agent)
	return h.agentSaveResponse(c)
}

func protectedSystemAgentLockedFieldsChanged(existing, candidate *models.Agent) bool {
	if existing == nil || candidate == nil {
		return true
	}
	if existing.Name != candidate.Name || existing.Description != candidate.Description || existing.SystemPrompt != candidate.SystemPrompt || existing.SystemKind != candidate.SystemKind || existing.Key != candidate.Key || existing.Scope != candidate.Scope || existing.ProjectID != candidate.ProjectID || existing.SelectableAsPrimary != candidate.SelectableAsPrimary || existing.CreatedBy != candidate.CreatedBy || existing.GeneratedStatus != candidate.GeneratedStatus || existing.AbsorbedInto != candidate.AbsorbedInto {
		return true
	}
	if !sameStringSliceForAgentHandler(existing.Tools, candidate.Tools) || !sameStringSliceForAgentHandler(existing.Plugins, candidate.Plugins) || !sameStringSliceForAgentHandler(existing.SourceRefs, candidate.SourceRefs) {
		return true
	}
	return !sameJSONForAgentHandler(existing.ToolConfig, candidate.ToolConfig) || !sameJSONForAgentHandler(existing.MCPServers, candidate.MCPServers) || !sameJSONForAgentHandler(existing.Skills, candidate.Skills) || !sameJSONForAgentHandler(existing.PermissionDefaults, candidate.PermissionDefaults) || !sameJSONForAgentHandler(existing.ModelDefaults, candidate.ModelDefaults)
}

func applyProtectedAgentControlFormFields(c ownerForm, agent *models.Agent, allowedModels map[string]struct{}) error {
	if agent == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "agent is required")
	}
	form, err := c.FormParams()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid agent form")
	}
	if violatesProtectedAgentTextField(form, "name", agent.Name) || violatesProtectedAgentTextField(form, "description", agent.Description) || violatesProtectedAgentTextField(form, "system_prompt", agent.SystemPrompt) || violatesProtectedAgentTextField(form, "key", agent.Key) || violatesProtectedAgentTextField(form, "scope", string(agent.Scope)) || violatesProtectedAgentTextField(form, "project_id", agent.ProjectID) {
		return echo.NewHTTPError(http.StatusForbidden, "protected system agents only allow model and eligible enabled-state changes")
	}
	if violatesProtectedAgentBoolField(form, "selectable_as_primary", agent.SelectableAsPrimary) {
		return echo.NewHTTPError(http.StatusForbidden, "protected system agents only allow model and eligible enabled-state changes")
	}
	if violatesProtectedAgentJSONField(form, "tools_json", agent.Tools) || violatesProtectedAgentJSONField(form, "tool_config_json", agent.ToolConfig) || violatesProtectedAgentJSONField(form, "plugins_json", agent.Plugins) || violatesProtectedAgentJSONField(form, "skills_json", agent.Skills) || violatesProtectedAgentJSONField(form, "mcp_servers_json", agent.MCPServers) || violatesProtectedAgentJSONField(form, "permission_defaults_json", agent.PermissionDefaults) || violatesProtectedAgentJSONField(form, "source_refs_json", agent.SourceRefs) {
		return echo.NewHTTPError(http.StatusForbidden, "protected system agents only allow model and eligible enabled-state changes")
	}
	agent.Model = normalizeAgentModel(form.Get("model"), allowedModels)
	if _, ok := form["enabled"]; ok {
		agent.Enabled = parseBoolFormValue(form.Get("enabled"))
	}
	return nil
}

func violatesProtectedAgentTextField(form url.Values, key, current string) bool {
	if _, ok := form[key]; !ok {
		return false
	}
	return strings.TrimSpace(form.Get(key)) != strings.TrimSpace(current)
}

func violatesProtectedAgentBoolField(form url.Values, key string, current bool) bool {
	if _, ok := form[key]; !ok {
		return false
	}
	return parseBoolFormValue(form.Get(key)) != current
}

func violatesProtectedAgentJSONField(form url.Values, key string, current any) bool {
	raw := strings.TrimSpace(form.Get(key))
	if raw == "" {
		return false
	}
	currentType := reflect.TypeOf(current)
	if currentType == nil {
		var submitted any
		if err := json.Unmarshal([]byte(raw), &submitted); err != nil {
			return true
		}
		return !sameJSONForAgentHandler(submitted, current)
	}
	normalized := reflect.New(currentType)
	if err := json.Unmarshal([]byte(raw), normalized.Interface()); err != nil {
		return true
	}
	return !sameJSONForAgentHandler(normalized.Elem().Interface(), current)
}

func sameStringSliceForAgentHandler(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameJSONForAgentHandler(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

func (h *Handler) UpdateAgent(c echo.Context) error {
	if handled, err := h.saveRemoteAgent(c, c.Param("id")); handled {
		return err
	}

	id := c.Param("id")
	existing, err := h.agentRepo.GetByID(c.Request().Context(), id)
	if err != nil || existing == nil {
		return echo.NewHTTPError(http.StatusNotFound, "Agent not found")
	}
	if err := h.ensureAgentProjectAccess(c, existing); err != nil {
		return err
	}
	previous := *existing
	if existing.GeneratedStatus == models.AgentStatusProtected {
		candidate := *existing
		modelPickerOptions, err := h.llmConfigRepo.ListPickerOptions(c.Request().Context())
		if err != nil {
			applog.Infof("[handler] UpdateAgent listing model picker options failed: %v", err)
			return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
		}
		if err := applyProtectedAgentControlFormFields(c, &candidate, buildAllowedAgentModels(modelPickerOptions)); err != nil {
			return err
		}
		if service.IsRequiredSystemAgent(existing) && !candidate.Enabled {
			return echo.NewHTTPError(http.StatusForbidden, "Goal Agent is required and cannot be disabled")
		}
		if !service.IsUserDisableableSystemAgent(existing) {
			candidate.Enabled = existing.Enabled
		}
		if protectedSystemAgentLockedFieldsChanged(existing, &candidate) {
			return echo.NewHTTPError(http.StatusForbidden, "protected system agents only allow model and eligible enabled-state changes")
		}
		if err := h.saveAgentLifecycleHooksFromForm(c, existing.ID); err != nil {
			return err
		}
		existing.Model = candidate.Model
		existing.Enabled = candidate.Enabled
	} else if err := h.applyAgentDialogFormFields(c, existing, agentDialogFormOptions{operation: "UpdateAgent"}); err != nil {
		return err
	}

	applog.Infof("[handler] UpdateAgent id=%s name=%q", id, existing.Name)

	if err := h.agentRepo.Update(c.Request().Context(), existing); err != nil {
		applog.Infof("[handler] UpdateAgent error: %v", err)
		if httpErr := agentNameValidationHTTPError(err); httpErr != nil {
			return httpErr
		}
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	if existing.GeneratedStatus == models.AgentStatusProtected {
		h.publishAgentChanges(&previous, existing)
		return h.agentSaveResponse(c)
	}
	if err := h.saveAgentLifecycleHooksFromForm(c, existing.ID); err != nil {
		return err
	}
	if err := h.materializeAgentToDisk(c, existing, h.projectSkillRootForAgent(c, existing)); err != nil {
		return err
	}
	if err := h.migrateLegacyAgentSkills(c, existing, h.projectSkillRootForAgent(c, existing)); err != nil {
		return err
	}

	h.publishAgentChanges(&previous, existing)
	return h.agentSaveResponse(c)
}

func (h *Handler) DeleteAgentsBulk(c echo.Context) error {
	if h.agentRepo == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "agent repository unavailable")
	}
	ids, err := decodeBulkIDs(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if err := h.deleteManagedAgents(c, ids); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]int{"deleted": len(ids)})
}

func (h *Handler) DeleteAgent(c echo.Context) error {
	id := c.Param("id")
	applog.Infof("[handler] DeleteAgent id=%s", id)

	// A remote agent's package must only be removed on its owning server.
	if _, remote := remoteid.ServerOf(id); remote {
		if err := h.deleteManagedAgents(c, []string{id}); err != nil {
			return err
		}
		return h.agentSaveResponse(c)
	}

	if h.agentRepo == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "agent repository unavailable")
	}

	agent, err := h.agentRepo.GetByID(c.Request().Context(), id)
	if err != nil {
		applog.Infof("[handler] DeleteAgent lookup error: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	if agent == nil {
		return echo.NewHTTPError(http.StatusNotFound, "Agent not found")
	}
	if err := h.ensureAgentProjectAccess(c, agent); err != nil {
		return err
	}
	if agent.GeneratedStatus == models.AgentStatusProtected {
		return echo.NewHTTPError(http.StatusForbidden, "protected system agents cannot be deleted")
	}

	// Remove the on-disk agent directory so that SyncRootDeclarations does not
	// re-create the agent from the stale SKILLS.md on the next ListAgents call.
	if key := strings.TrimSpace(agent.Key); key != "" && h.agentSkillRoot != "" {
		scope := string(agent.Scope)
		if scope != "project" {
			scope = "global"
		}
		roots := service.AgentFileRoots(c.Request().Context(), h.agentSkillRoot, h.projectSkillRootForAgent(c, agent))
		if root := roots.ExactRootForScope(scope); root != "" {
			agentDir := filepath.Join(root, "agents", key)
			if stat, statErr := os.Stat(agentDir); statErr == nil && stat.IsDir() {
				if removeErr := os.RemoveAll(agentDir); removeErr != nil {
					applog.Infof("[handler] DeleteAgent remove on-disk dir warning key=%q path=%q: %v", key, agentDir, removeErr)
				} else {
					applog.Infof("[handler] DeleteAgent removed on-disk agent dir key=%q path=%q", key, agentDir)
				}
			}
			// Remove the agent's ## <key> section from the AGENTS.md index so the
			// deleted agent no longer appears in LLM context or the skill catalog.
			agentsIndexPath := filepath.Join(filepath.Dir(agentDir), "AGENTS.md")
			if _, idxErr := agentlibrary.RemoveAgentIndexEntry(agentsIndexPath, key); idxErr != nil {
				applog.Infof("[handler] DeleteAgent AGENTS.md cleanup warning key=%q: %v", key, idxErr)
			}
		}
	}

	if err := h.agentRepo.Delete(c.Request().Context(), id); err != nil {
		applog.Infof("[handler] DeleteAgent error: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	h.publishAgentChanges(agent)
	return h.agentSaveResponse(c)
}

// GetAgentJSON returns a single agent as JSON (for edit modal population).
func (h *Handler) GetAgentJSON(c echo.Context) error {
	if h.agentRepo == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "agent repo not configured")
	}
	id := c.Param("id")
	agent, err := h.agentRepo.GetByID(c.Request().Context(), id)
	if err != nil || agent == nil {
		return echo.NewHTTPError(http.StatusNotFound, "Agent not found")
	}
	if err := h.ensureAgentProjectAccess(c, agent); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, agent)
}

func (h *Handler) deleteAgents(ctx context.Context, scope string, ids []string, checkOnly bool) error {
	agents := make([]*models.Agent, 0, len(ids))
	for _, id := range ids {
		agent, getErr := h.agentRepo.GetByID(ctx, id)
		if getErr != nil || agent == nil {
			return echo.NewHTTPError(http.StatusBadRequest, "all selected agents must exist")
		}
		if agent.Scope == models.AgentScopeProject && scope != "" && !models.IsAggregateProject(scope) && agent.ProjectID != scope {
			return authz.ErrDenied
		}

		if agent.GeneratedStatus == models.AgentStatusProtected {
			return echo.NewHTTPError(http.StatusBadRequest, "protected system agents cannot be deleted")
		}
		agents = append(agents, agent)
	}
	if checkOnly {
		return nil
	}
	if err := h.agentRepo.DeleteBulk(ctx, ids); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	cleanupFailures := make([]string, 0)
	for _, agent := range agents {
		if key := strings.TrimSpace(agent.Key); key != "" && h.agentSkillRoot != "" {
			root := service.AgentFileRoots(ctx, h.agentSkillRoot, "").Global
			if agent.Scope == models.AgentScopeProject {
				root = service.AgentFileRoots(ctx, "", service.ProjectSkillRootForResolver(ctx, h.projectRepo, agent.ProjectID)).Project
			}
			if root != "" {
				dir := filepath.Join(root, "agents", key)
				if err := os.RemoveAll(dir); err != nil {
					cleanupFailures = append(cleanupFailures, fmt.Sprintf("%s package cleanup failed", key))
				}
				if _, err := agentlibrary.RemoveAgentIndexEntry(filepath.Join(root, "agents", "AGENTS.md"), key); err != nil {
					cleanupFailures = append(cleanupFailures, fmt.Sprintf("%s index cleanup failed", key))
				}
			}
		}
	}
	h.publishAgentChanges(agents...)
	if len(cleanupFailures) > 0 {
		return echo.NewHTTPError(http.StatusInternalServerError, "database agents were deleted; filesystem cleanup incomplete: "+strings.Join(cleanupFailures, "; "))
	}
	return nil
}
