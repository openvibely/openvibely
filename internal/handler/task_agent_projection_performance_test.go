package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

type taskUIAgentRenderFixture struct {
	h                 *Handler
	e                 http.Handler
	agentRepo         persistence.AgentStore
	projectID         string
	detailTask        string
	noAgentDetailTask string
}

type taskUIAgentRenderCase struct {
	name    string
	request func(*taskUIAgentRenderFixture) *http.Request
}

func BenchmarkHandlerTaskUIAgentProjection(b *testing.B) {
	fixture := newTaskUIAgentRenderFixture(b)
	for _, tc := range taskUIAgentRenderCases() {
		b.Run(tc.name+"/compact Task UI projection", func(b *testing.B) {
			fixture.h.taskUIAgentOptionsLoader = fixture.compactAgentLoader
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				fixture.e.ServeHTTP(rec, tc.request(fixture))
				if rec.Code != http.StatusOK {
					b.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
				if i == 0 {
					b.ReportMetric(float64(rec.Body.Len()), "response_html_bytes")
				}
			}
		})
	}
}

func newTaskUIAgentRenderFixture(tb testing.TB) *taskUIAgentRenderFixture {
	tb.Helper()
	connections := teststores.New(tb, teststores.WithProductionTopology())

	ctx := context.Background()
	writerAgentRepo := connections.Agents
	var assignedID, fallbackID string
	for i := 0; i < 1000; i++ {
		agent := newProductionTaskUIAgent(fmt.Sprintf("Task UI Performance Agent %04d", i))
		if i == 1 {
			agent.Enabled = false
			agent.SelectableAsPrimary = false
		}
		if err := writerAgentRepo.Create(ctx, agent); err != nil {
			tb.Fatalf("create rich Agent %d: %v", i, err)
		}
		switch i {
		case 0:
			assignedID = agent.ID
		case 1:
			fallbackID = agent.ID
		}
	}

	writerTaskRepo := connections.Tasks
	boardTask := &models.Task{
		ProjectID:         "default",
		Title:             "Task UI Performance Board Badge",
		Category:          models.CategoryBacklog,
		Priority:          2,
		Status:            models.StatusPending,
		Prompt:            "render compact Agent badge",
		AgentDefinitionID: &assignedID,
	}
	if err := writerTaskRepo.Create(ctx, boardTask); err != nil {
		tb.Fatalf("create Task UI board task: %v", err)
	}
	detailTask := &models.Task{
		ProjectID:         "default",
		Title:             "Task UI Performance Detail Fallback",
		Category:          models.CategoryBacklog,
		Priority:          2,
		Status:            models.StatusPending,
		Prompt:            "render compact Agent selector",
		AgentDefinitionID: &fallbackID,
	}
	if err := writerTaskRepo.Create(ctx, detailTask); err != nil {
		tb.Fatalf("create Task UI detail task: %v", err)
	}
	noAgentDetailTask := &models.Task{
		ProjectID: "default",
		Title:     "Task UI Performance Detail No Agent",
		Category:  models.CategoryBacklog,
		Priority:  2,
		Status:    models.StatusPending,
		Prompt:    "render compact no-Agent selector",
	}
	if err := writerTaskRepo.Create(ctx, noAgentDetailTask); err != nil {
		tb.Fatalf("create Task UI no-Agent detail task: %v", err)
	}

	wired := wireTestHandler(tb, connections.Stores, testHandlerOptions{})
	h, e := wired.Handler, wired.Echo
	h.SetAgentRepo(connections.Agents)
	return &taskUIAgentRenderFixture{
		h:                 h,
		e:                 e,
		agentRepo:         connections.Agents,
		projectID:         "default",
		detailTask:        detailTask.ID,
		noAgentDetailTask: noAgentDetailTask.ID,
	}
}

func newProductionTaskUIAgent(name string) *models.Agent {
	agent := &models.Agent{
		Name:         name,
		Description:  "production-shaped Task UI Agent performance fixture",
		SystemPrompt: fmt.Sprintf("%s %s", name, strings.Repeat("rich private Task UI Agent configuration ", 384)),
		Model:        "inherit",
		Tools:        []string{"Read", "Write", "Edit", "Bash", models.AgentToolScopedFiles},
		ToolConfig: models.AgentToolConfig{ScopedFiles: []models.ScopedFilesConfig{{
			Directory:   "src",
			Permissions: []string{"read", "write"},
		}}},
		Plugins:             []string{"github@marketplace", "playwright@claude-plugins-official"},
		PermissionDefaults:  models.AgentPermissionDefaults{ReadAgents: true, ReadSkills: true, ReadRepositoryFiles: true, UseShellOrTools: true},
		ModelDefaults:       models.AgentModelDefaults{Model: "gpt-5", Temperature: 0.3, MaxTokens: 8192},
		SourceRefs:          []string{"agents/task-ui/SKILLS.md", strings.Repeat("source-reference ", 128)},
		Enabled:             true,
		SelectableAsPrimary: true,
	}
	for i := 0; i < 12; i++ {
		suffix := fmt.Sprintf("%02d", i)
		agent.Tools = append(agent.Tools, "TaskUI"+suffix)
		agent.ToolConfig.ScopedFiles = append(agent.ToolConfig.ScopedFiles, models.ScopedFilesConfig{
			Directory:   "project/" + suffix,
			Permissions: []string{"read", "write", "execute"},
		})
		agent.Plugins = append(agent.Plugins, "task-ui-plugin-"+suffix)
		agent.MCPServers = append(agent.MCPServers, models.MCPServerConfig{
			Name:    "task-ui-mcp-" + suffix,
			Command: []string{"task-ui-mcp", "--profile", suffix},
			Env: map[string]string{
				"TOKEN":  strings.Repeat("x", 256),
				"CONFIG": strings.Repeat("configuration-", 32),
			},
		})
		agent.Skills = append(agent.Skills, models.SkillConfig{
			Name:        "task-ui-skill-" + suffix,
			Description: "production-shaped Task UI projection skill",
			Tools:       "Read, Grep, Edit, Bash",
			Content:     strings.Repeat("production-shaped skill body ", 128),
		})
		agent.SourceRefs = append(agent.SourceRefs, "agents/task-ui/"+suffix+"/SKILLS.md")
	}
	return agent
}

func taskUIAgentRenderCases() []taskUIAgentRenderCase {
	return []taskUIAgentRenderCase{
		{
			name: "full Task board",
			request: func(fixture *taskUIAgentRenderFixture) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/tasks?project_id="+fixture.projectID, nil)
			},
		},
		{
			name: "main-content Task board",
			request: func(fixture *taskUIAgentRenderFixture) *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+fixture.projectID, nil)
				req.Header.Set("HX-Request", "true")
				req.Header.Set("HX-Target", "main-content")
				return req
			},
		},
		{
			name: "board-only Task refresh",
			request: func(fixture *taskUIAgentRenderFixture) *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/tasks?project_id="+fixture.projectID, nil)
				req.Header.Set("HX-Request", "true")
				req.Header.Set("HX-Target", "kanban-board")
				return req
			},
		},
		{
			name: "initial Task Detail",
			request: func(fixture *taskUIAgentRenderFixture) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/tasks/"+fixture.detailTask, nil)
			},
		},
		{
			name: "initial Task Detail without assigned Agent",
			request: func(fixture *taskUIAgentRenderFixture) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/tasks/"+fixture.noAgentDetailTask, nil)
			},
		},
	}
}

func (fixture *taskUIAgentRenderFixture) compactAgentLoader(ctx context.Context) ([]persistence.AgentTaskUIOption, error) {
	return fixture.agentRepo.ListTaskUIOptions(ctx)
}
