package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

func TestAPIGetProjects_JSONFormat(t *testing.T) {
	storeEnv := teststores.New(t)
	projectRepo := storeEnv.Stores.Projects
	projectSvc := service.NewProjectService(projectRepo)
	ctx := targetOwnerContext(t)

	project := &models.Project{
		Name:        "API Test Project",
		Description: "Testing JSON format",
		RepoPath:    "/api/test/path",
	}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	h := &Handler{
		projectSvc: projectSvc,
	}

	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)

	if err := h.APIGetProjects(c); err != nil {
		t.Fatalf("APIGetProjects returned error: %v", err)
	}

	// Verify Content-Type is application/json
	contentType := rec.Header().Get("Content-Type")
	if contentType != "application/json" && contentType != "application/json; charset=UTF-8" {
		t.Errorf("expected Content-Type 'application/json', got %q", contentType)
	}

	// Verify valid JSON structure matches specification
	var response struct {
		Projects []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Path      string `json:"path"`
			CreatedAt string `json:"created_at"`
		} `json:"projects"`
	}

	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to parse response as expected structure: %v", err)
	}

	if len(response.Projects) == 0 {
		t.Fatal("expected at least one project in response")
	}

	// Find our created project
	var found bool
	for _, p := range response.Projects {
		if p.Name == "API Test Project" {
			found = true
			if p.Path != "/api/test/path" {
				t.Errorf("expected path '/api/test/path', got %q", p.Path)
			}
			if p.ID == "" {
				t.Error("project ID is empty")
			}
			if p.CreatedAt == "" {
				t.Error("created_at is empty")
			}
		}
	}

	if !found {
		t.Error("created project not found in response")
	}
}
