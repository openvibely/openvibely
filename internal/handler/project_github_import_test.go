package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestCreateProject_GitHubImportSuccess(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	var cloneProjectID string
	h.SetGitHubService(&fakeGitHubService{
		cloneFn: func(_ context.Context, projectID, repoURL string) (string, string, error) {
			cloneProjectID = projectID
			if repoURL != "https://github.com/openvibely/openvibely" {
				t.Fatalf("unexpected repo URL: %s", repoURL)
			}
			return "/tmp/repos/" + projectID, "https://github.com/openvibely/openvibely", nil
		},
	})

	form := url.Values{}
	form.Set("name", "GitHub Import Project")
	form.Set("description", "Project from github")
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/openvibely")

	req := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected status 303, got %d (%s)", rec.Code, rec.Body.String())
	}

	projects, err := h.projectSvc.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("listing projects: %v", err)
	}
	var found *models.Project
	for i := range projects {
		if projects[i].Name == "GitHub Import Project" {
			found = &projects[i]
			break
		}
	}
	if found == nil {
		t.Fatal("expected created project")
	}
	if found.RepoURL != "https://github.com/openvibely/openvibely" {
		t.Fatalf("expected repo_url persisted, got %s", found.RepoURL)
	}
	if found.RepoPath == "" || !strings.Contains(found.RepoPath, found.ID) {
		t.Fatalf("expected managed clone path, got %s", found.RepoPath)
	}
	if cloneProjectID == "" {
		t.Fatal("expected clone to be invoked with project ID")
	}
}

func TestCreateProject_GitHubImportRequiresService(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	_ = h

	form := url.Values{}
	form.Set("name", "GitHub Import Missing Service")
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/openvibely")

	req := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", rec.Code)
	}
}

func TestUpdateProject_GitHubImportPreservesUnchangedCheckout(t *testing.T) {
	for _, repoURL := range []string{
		"https://github.com/openvibely/openvibely",
		"https://github.com/openvibely/openvibely/",
		"https://github.com/openvibely/openvibely.git",
	} {
		t.Run(repoURL, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			repoPath := t.TempDir()
			runGit := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", repoPath}, args...)...)
				output, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v (%s)", args, err, output)
				}
				return strings.TrimSpace(string(output))
			}
			runGit("init")
			trackedPath := filepath.Join(repoPath, "tracked-file")
			if err := os.WriteFile(trackedPath, []byte("tracked"), 0o600); err != nil {
				t.Fatalf("write tracked file: %v", err)
			}
			runGit("add", "tracked-file")
			runGit("-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "initial")
			runGit("checkout", "-b", "local-only")
			markerPath := filepath.Join(repoPath, "untracked-marker")
			if err := os.WriteFile(markerPath, []byte("preserve me"), 0o600); err != nil {
				t.Fatalf("write checkout marker: %v", err)
			}
			project := &models.Project{
				Name:        "Existing GitHub Project",
				Description: "old description",
				RepoPath:    repoPath,
				RepoURL:     "https://github.com/openvibely/openvibely",
			}
			if err := h.projectSvc.Create(targetOwnerContext(t), project); err != nil {
				t.Fatalf("create project: %v", err)
			}
			h.SetGitHubService(&fakeGitHubService{
				recloneFn: func(context.Context, string, string, string) (string, string, error) {
					t.Fatal("unchanged GitHub repository must not be re-cloned")
					return "", "", fmt.Errorf("cloning unavailable")
				},
			})

			form := url.Values{}
			form.Set("name", project.Name)
			form.Set("description", "new description")
			form.Set("repo_source", "github")
			form.Set("repo_url", repoURL)
			req := httptest.NewRequest(http.MethodPut, "/projects/"+project.ID, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			if rec.Code != http.StatusSeeOther {
				t.Fatalf("expected status 303, got %d (%s)", rec.Code, rec.Body.String())
			}
			updated, err := h.projectSvc.GetByID(targetOwnerContext(t), project.ID)
			if err != nil {
				t.Fatalf("fetch updated project: %v", err)
			}
			if updated.Description != "new description" {
				t.Fatalf("expected description update, got %q", updated.Description)
			}
			if updated.RepoPath != repoPath || updated.RepoURL != project.RepoURL {
				t.Fatalf("expected repository fields preserved, got path=%q url=%q", updated.RepoPath, updated.RepoURL)
			}
			if contents, err := os.ReadFile(markerPath); err != nil || string(contents) != "preserve me" {
				t.Fatalf("expected checkout marker preserved, contents=%q err=%v", contents, err)
			}
			if branch := runGit("branch", "--show-current"); branch != "local-only" {
				t.Fatalf("expected local-only branch preserved, got %q", branch)
			}
		})
	}
}

func TestUpdateProject_GitHubImportReclonesChangedRepository(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := &models.Project{
		Name:     "Existing GitHub Project",
		RepoPath: "/tmp/repos/existing",
		RepoURL:  "https://github.com/openvibely/openvibely",
	}
	if err := h.projectSvc.Create(targetOwnerContext(t), project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	calls := 0
	h.SetGitHubService(&fakeGitHubService{
		recloneFn: func(_ context.Context, projectID, currentRepoPath, repoURL string) (string, string, error) {
			calls++
			if projectID != project.ID || currentRepoPath != project.RepoPath || repoURL != "https://github.com/openvibely/other.git" {
				t.Fatalf("unexpected re-clone arguments: id=%q path=%q url=%q", projectID, currentRepoPath, repoURL)
			}
			return "/tmp/repos/normalized", "https://github.com/openvibely/other", nil
		},
	})

	form := url.Values{}
	form.Set("name", project.Name)
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/other.git")
	req := httptest.NewRequest(http.MethodPut, "/projects/"+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected status 303, got %d (%s)", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("expected one re-clone, got %d", calls)
	}
	updated, err := h.projectSvc.GetByID(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("fetch updated project: %v", err)
	}
	if updated.RepoPath != "/tmp/repos/normalized" || updated.RepoURL != "https://github.com/openvibely/other" {
		t.Fatalf("expected normalized repository fields, got path=%q url=%q", updated.RepoPath, updated.RepoURL)
	}
}

func TestUpdateProject_GitHubImportReclone(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	project := &models.Project{Name: "Reclone Project", Description: "desc", RepoPath: "/tmp/local/repo"}
	if err := h.projectSvc.Create(targetOwnerContext(t), project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	var gotCurrentPath string
	h.SetGitHubService(&fakeGitHubService{
		recloneFn: func(_ context.Context, projectID, currentRepoPath, repoURL string) (string, string, error) {
			if projectID != project.ID {
				t.Fatalf("unexpected project id: %s", projectID)
			}
			gotCurrentPath = currentRepoPath
			return "/tmp/repos/" + projectID, "https://github.com/openvibely/openvibely", nil
		},
	})

	form := url.Values{}
	form.Set("name", project.Name)
	form.Set("description", project.Description)
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/openvibely")

	req := httptest.NewRequest(http.MethodPut, "/projects/"+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected status 303, got %d (%s)", rec.Code, rec.Body.String())
	}
	if gotCurrentPath != "/tmp/local/repo" {
		t.Fatalf("expected current path passed to reclone, got %s", gotCurrentPath)
	}

	updated, err := h.projectSvc.GetByID(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("fetch updated project: %v", err)
	}
	if updated.RepoPath != "/tmp/repos/"+project.ID {
		t.Fatalf("unexpected repo_path: %s", updated.RepoPath)
	}
	if updated.RepoURL != "https://github.com/openvibely/openvibely" {
		t.Fatalf("unexpected repo_url: %s", updated.RepoURL)
	}
}

func TestCreateProject_GitHubImportCloneFailureHTMXShowsToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	h.SetGitHubService(&fakeGitHubService{
		cloneFn: func(_ context.Context, _, _ string) (string, string, error) {
			return "", "", fmt.Errorf("github personal access token is not configured")
		},
	})

	form := url.Values{}
	form.Set("name", "GitHub Import Failure")
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/openvibely")

	req := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d (%s)", rec.Code, rec.Body.String())
	}

	hxTrigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(hxTrigger, "openvibelyToast") {
		t.Fatalf("expected HX-Trigger to include openvibelyToast, got %q", hxTrigger)
	}
	if !strings.Contains(hxTrigger, "failed to clone GitHub repository: github personal access token is not configured") {
		t.Fatalf("expected clone failure message in HX-Trigger, got %q", hxTrigger)
	}
	if !strings.Contains(hxTrigger, githubPATSetupLinkURL) {
		t.Fatalf("expected PAT setup link URL %q in HX-Trigger, got %q", githubPATSetupLinkURL, hxTrigger)
	}
	if !strings.Contains(hxTrigger, githubPATSetupLinkText) {
		t.Fatalf("expected PAT setup link text %q in HX-Trigger, got %q", githubPATSetupLinkText, hxTrigger)
	}

	projects, err := h.projectSvc.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("listing projects: %v", err)
	}
	for i := range projects {
		if projects[i].Name == "GitHub Import Failure" {
			t.Fatalf("project should be rolled back on clone failure, but found %q", projects[i].Name)
		}
	}
}

func TestCreateProject_GitHubImportSuccessHTMXRedirectHeader(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	h.SetGitHubService(&fakeGitHubService{
		cloneFn: func(_ context.Context, projectID, repoURL string) (string, string, error) {
			return "/tmp/repos/" + projectID, repoURL, nil
		},
	})

	form := url.Values{}
	form.Set("name", "GitHub Import HTMX Success")
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/openvibely")

	req := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d (%s)", rec.Code, rec.Body.String())
	}
	if hxRedirect := rec.Header().Get("HX-Redirect"); !strings.HasPrefix(hxRedirect, "/tasks?project_id=") {
		t.Fatalf("expected HX-Redirect to tasks project URL, got %q", hxRedirect)
	}
}

func TestUpdateProject_GitHubImportRecloneFailureHTMXShowsToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	project := &models.Project{Name: "Reclone Failure Project", RepoPath: "/tmp/local/repo"}
	if err := h.projectSvc.Create(targetOwnerContext(t), project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	h.SetGitHubService(&fakeGitHubService{
		recloneFn: func(_ context.Context, _, _, _ string) (string, string, error) {
			return "", "", fmt.Errorf("github personal access token is not configured")
		},
	})

	form := url.Values{}
	form.Set("name", project.Name)
	form.Set("description", project.Description)
	form.Set("repo_source", "github")
	form.Set("repo_url", "https://github.com/openvibely/openvibely")

	req := httptest.NewRequest(http.MethodPut, "/projects/"+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d (%s)", rec.Code, rec.Body.String())
	}

	hxTrigger := rec.Header().Get("HX-Trigger")
	if !strings.Contains(hxTrigger, "openvibelyToast") {
		t.Fatalf("expected HX-Trigger to include openvibelyToast, got %q", hxTrigger)
	}
	if !strings.Contains(hxTrigger, "failed to clone GitHub repository: github personal access token is not configured") {
		t.Fatalf("expected reclone failure message in HX-Trigger, got %q", hxTrigger)
	}
	if !strings.Contains(hxTrigger, githubPATSetupLinkURL) {
		t.Fatalf("expected PAT setup link URL %q in HX-Trigger, got %q", githubPATSetupLinkURL, hxTrigger)
	}
	if !strings.Contains(hxTrigger, githubPATSetupLinkText) {
		t.Fatalf("expected PAT setup link text %q in HX-Trigger, got %q", githubPATSetupLinkText, hxTrigger)
	}

	unchanged, err := h.projectSvc.GetByID(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("fetch unchanged project: %v", err)
	}
	if unchanged.RepoPath != "/tmp/local/repo" {
		t.Fatalf("expected repo_path unchanged on reclone failure, got %q", unchanged.RepoPath)
	}
}

func TestRecoverProjectRepo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   string
		remote  bool
		service bool
		fail    bool
		want    int
		called  bool
	}{
		{"missing checkout", "missing", true, true, false, http.StatusOK, true},
		{"clone failure", "missing", true, true, true, http.StatusBadRequest, true},
		{"no service", "missing", true, false, false, http.StatusServiceUnavailable, false},
		{"local project", "missing", false, true, false, http.StatusConflict, false},
		{"existing folder", "directory", true, true, false, http.StatusConflict, false},
		{"existing file", "file", true, true, false, http.StatusConflict, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			p := &models.Project{Name: tc.name, RepoPath: filepath.Join(t.TempDir(), "checkout")}
			if tc.remote {
				p.RepoURL = "https://github.com/acme/widgets"
			}
			if tc.state == "directory" {
				if err := os.Mkdir(p.RepoPath, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.state == "file" {
				if err := os.WriteFile(p.RepoPath, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.projectSvc.Create(targetOwnerContext(t), p); err != nil {
				t.Fatal(err)
			}
			called := false
			if tc.service {
				h.SetGitHubService(&fakeGitHubService{recoverFn: func(_ context.Context, id, path, repoURL string) error {
					called = true
					if id != p.ID || path != p.RepoPath || repoURL != p.RepoURL {
						t.Fatalf("wrong recovery target: %s %s %s", id, path, repoURL)
					}
					if tc.fail {
						return fmt.Errorf("private credential details")
					}
					return nil
				}})
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/projects/"+p.ID+"/reclone", nil))
			if rec.Code != tc.want || called != tc.called {
				t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "private credential") {
				t.Fatal("response leaked service details")
			}
		})
	}
}
