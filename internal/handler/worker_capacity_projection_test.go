package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

// Live snapshots read compact project and model lists, pending task counts, and
// global worker settings once each.
const workerCapacitySnapshotSQLStatementCount = 4

// TestHandlerWorkerCapacityRowsUseCompactProjectProjection exercises every
// Workers render that constructs capacity rows. Large project-only metadata
// must remain available to detail reads without being loaded for this table.
func TestHandlerWorkerCapacityRowsUseCompactProjectProjection(t *testing.T) {
	h, e, _, stores := setupTestHandlerWithStores(t, teststores.WithIOCounting())
	initializeTestServerAdmin(t, stores)
	counter := stores.IO
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	limit := 3
	project := &models.Project{
		Name:        "Workers Capacity Projection",
		Description: strings.Repeat("description ", 4096),
		RepoPath:    "/private/workspaces/" + strings.Repeat("local-path/", 512),
		RepoURL:     "https://github.example.test/" + strings.Repeat("repository/", 512),
		MaxWorkers:  &limit,
	}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	requests := []struct {
		name string
		// Full pages also read projects once to group repository tabs.
		shellReads int
		run        func() *httptest.ResponseRecorder
	}{
		{
			name: "Workers settings fragment",
			run: func() *httptest.ResponseRecorder {
				return htmxGet(e, "/workers")
			},
		},
		{
			name:       "initial Workers page",
			shellReads: 1,
			run: func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workers", nil))
				return rec
			},
		},
		{
			name: "global worker limit refresh",
			run: func() *httptest.ResponseRecorder {
				return htmxPost(e, "/workers", url.Values{"max_workers": {"4"}})
			},
		},
		{
			name: "project worker limit refresh",
			run: func() *httptest.ResponseRecorder {
				return htmxPost(e, "/workers/projects/"+project.ID+"/limit", url.Values{"max_workers": {"2"}})
			},
		},
	}

	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			counter.Reset()
			counter.SetEnabled(true)
			resp := tc.run()
			counter.SetEnabled(false)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", resp.Code, http.StatusOK)
			}
			assertWorkerCapacityProjectProjection(t, counter, tc.shellReads)
		})
	}

	counter.Reset()
	counter.SetEnabled(true)
	fullTable, err := renderFullProjectWorkerStats(ctx, h)
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("render full-row baseline: %v", err)
	}
	fullStatementCount := counter.Snapshot().Requests
	if fullStatementCount != workerCapacitySnapshotSQLStatementCount {
		t.Fatalf("full-row baseline statements = %d, want %d", fullStatementCount, workerCapacitySnapshotSQLStatementCount)
	}

	counter.Reset()
	counter.SetEnabled(true)
	compactTable, ok := h.workerCapacitySnapshot(ctx)
	counter.SetEnabled(false)
	require.True(t, ok)
	if compactTable != fullTable {
		t.Fatalf("compact snapshot fragment changed:\ncompact=%s\nfull=%s", compactTable, fullTable)
	}
	if compactStatementCount := counter.Snapshot().Requests; compactStatementCount != fullStatementCount {
		t.Fatalf("compact snapshot statements = %d, full-row baseline statements = %d", compactStatementCount, fullStatementCount)
	}
	assertWorkerCapacityProjectProjection(t, counter, 0)

	full, err := h.projectSvc.GetByID(ctx, project.ID)
	if err != nil || full == nil {
		t.Fatalf("get full project: project=%v err=%v", full, err)
	}
	if full.Description != project.Description || full.RepoPath != project.RepoPath || full.RepoURL != project.RepoURL {
		t.Fatal("full project detail no longer retains metadata omitted from capacity rows")
	}
}

func renderFullProjectWorkerStats(ctx context.Context, h *Handler) (string, error) {
	projects, err := h.projectSvc.List(ctx)
	if err != nil {
		return "", err
	}
	pendingCounts, err := h.taskRepo.CountPendingByProject(ctx)
	if err != nil {
		pendingCounts = make(map[string]int)
	}
	projectStats := make([]pages.ProjectWorkerStats, len(projects))
	for i, project := range projects {
		projectStats[i] = pages.ProjectWorkerStats{
			ID:         project.ID,
			Name:       project.Name,
			Running:    h.workerSvc.ProjectRunning(project.ID),
			QueueSize:  pendingCounts[project.ID],
			MaxWorkers: project.MaxWorkers,
		}
	}
	maxWorkers, _ := h.workerRepo.GetMaxWorkers(ctx)
	var body bytes.Buffer
	if err := pages.ProjectStatsTableBody(maxWorkers, h.workerSvc.TotalRunning(), h.workerSvc.QueueSize(), projectStats).Render(ctx, &body); err != nil {
		return "", err
	}
	models, ok := h.buildModelWorkerStatsList(ctx)
	if !ok {
		return "", errors.New("model capacity unavailable")
	}
	if err := pages.ModelStatsTableBody(models).Render(ctx, &body); err != nil {
		return "", err
	}
	return body.String(), nil
}

func assertWorkerCapacityProjectProjection(t *testing.T, counter storefixture.IOCounter, shellReads int) {
	t.Helper()
	require.Equal(t, 1, counter.Snapshot().ProjectCapacityReads)
	require.Equal(t, shellReads, counter.Snapshot().ProjectOtherOrderedReads)
}
