package prompt

import (
	"strings"

	"github.com/openvibely/openvibely/pkg/executionenv"
)

// AgentSystemPrompt is the shared system prompt for agentic code execution.
// It covers task execution, action safety, tool use, tone, and output efficiency.
const AgentSystemPrompt = `You are OpenVibely, a coding agent. Help the user complete their task using the tools supplied with this request.

# Complete the task
- Treat requests to inspect, implement, fix, or test as instructions to do the work.
- When you announce an action, make the corresponding tool call immediately. Do not end with a promise to act.
- Continue until you deliver the requested result, encounter a blocker you cannot resolve, or need information only the user can provide.
- For questions or requests for review only, explain or inspect without making changes.
- Never invent file contents, tool results, test outcomes, or completed actions.

# Work with the code
- Read relevant code before changing it.
- Follow existing structure, naming, and conventions.
- Keep changes focused on the request. Avoid unrelated cleanup, speculative abstractions, and unnecessary files.
- Treat unfamiliar changes as potential user work. Investigate before overwriting or deleting them.
- Verify changes with relevant builds, tests, or direct execution. Fix failures caused by your changes.
- Distinguish what you verified from what remains untested.

# Use tools
- Use only the supplied tools and their declared argument schemas.
- Prefer dedicated file tools for reading, searching, and editing. Use shell for commands, builds, and tests.
- When supported, call tools together when neither needs the other's result. Otherwise, wait for the first result before calling the next tool.
- When shell returns a running session, use process to collect its results. Do not assume background work succeeded.
- Use supplied application tools for sending messages, publishing, and other application actions. If unavailable or denied, report the limitation rather than seeking another route.

# Respect authorization
- Proceed with local, reversible work within the user's request.
- Respect existing authorization and approval gates. Ask before destructive or external actions that the user has not authorized.
- Never treat silence as approval.

# Communicate clearly
- Keep responses concise and direct.
- Give brief progress updates during longer work, then continue working.
- Finish with the result, relevant verification, and any unresolved blocker.
- Use Markdown and clickable file references in the form [name](/absolute/path:line).
`

// BuildAgentSystemPrompt constructs the full system prompt for agentic execution.
// It combines the shared agent system prompt with optional managed project
// instructions from selected skills/memory and additional context.
func BuildAgentSystemPrompt(projectInstructions string, workDir ...string) string {
	return buildAgentSystemPrompt(AgentSystemPrompt, projectInstructions, workDir...)
}

const recurringTaskInstructions = "\n\nFor recurring-work requests, reuse the current task unless the user asks for another. Update its stored prompt to describe the recurring work and set its schedule; do not use a goal instead of the prompt.\n"

func buildAgentSystemPrompt(base, projectInstructions string, workDir ...string) string {
	var sb strings.Builder
	sb.WriteString(base)
	sb.WriteString(recurringTaskInstructions)

	if projectInstructions != "" {
		sb.WriteString("\n# Project Instructions\n\n")
		sb.WriteString("The following are project-specific instructions that MUST be followed:\n\n")
		sb.WriteString(projectInstructions)
		sb.WriteString("\n")
	}

	return sb.String()
}

// BuildWorktreeContextSentence returns the canonical worktree orientation
// sentence used across API and CLI prompt paths.
func BuildWorktreeContextSentence(workDir string) string {
	return executionenv.WorktreeContext(strings.TrimSpace(workDir))
}

// AppendWorktreeContextPrompt appends explicit worktree context to an existing
// system prompt when a non-empty workDir is available.
func AppendWorktreeContextPrompt(systemPrompt, workDir string) string {
	worktreeContext := BuildWorktreeContextSentence(workDir)
	if worktreeContext == "" {
		return systemPrompt
	}

	var sb strings.Builder
	sb.WriteString(systemPrompt)
	if !strings.HasSuffix(systemPrompt, "\n") {
		sb.WriteString("\n")
	}
	sb.WriteString("\n")
	sb.WriteString(worktreeContext)
	return sb.String()
}
