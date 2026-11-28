package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
)

var preparedChunksSink *preparedDiffChunks

func BenchmarkPrepareDiffChunks(b *testing.B) {
	file := components.DiffFile{Path: "big.txt", Hunks: []components.DiffHunk{{Header: "@@ generated @@", Lines: make([]components.DiffLine, 50000)}}}
	for i := range file.Hunks[0].Lines {
		file.Hunks[0].Lines[i] = components.DiffLine{Type: "add", Content: "a short generated source line", NewNum: i + 1}
	}
	meta := components.DiffFileRenderMeta{File: file}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		preparedChunksSink = prepareDiffChunks(meta, "revision")
	}
}

func BenchmarkDiffChunkRequest(b *testing.B) {
	h, e, _, db := setupTestHandlerWithStores(b)
	defer db.Close()
	h.SetReviewCommentRepo(db.ReviewComments)
	ctx := context.Background()
	projects, err := db.Projects.List(ctx)
	if err != nil || len(projects) == 0 {
		b.Fatal(err)
	}
	task := &models.Task{ProjectID: projects[0].ID, Title: "cached diff", Prompt: "test", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	if err := h.taskSvc.Create(ctx, task); err != nil {
		b.Fatal(err)
	}
	agents, err := h.llmConfigRepo.List(ctx)
	if err != nil || len(agents) == 0 {
		b.Fatal(err)
	}
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agents[0].ID, Status: models.ExecCompleted, PromptSent: "test"}
	if err := h.execRepo.Create(ctx, execution); err != nil {
		b.Fatal(err)
	}

	diff := "diff --git a/big.txt b/big.txt\n--- a/big.txt\n+++ b/big.txt\n@@ -0,0 +1,50000 @@\n" + strings.Repeat("+a short generated source line\n", 50000)
	if err := h.execRepo.UpdateDiffOutput(ctx, execution.ID, diff); err != nil {
		b.Fatal(err)
	}
	revision := components.DiffCodeRevision(components.ParseDiffOutput(diff)[0])
	for _, view := range []string{"inline", "split"} {
		for _, cold := range []bool{true, false} {
			b.Run(fmt.Sprintf("%s/cold=%t", view, cold), func(b *testing.B) {
				request := func() {
					req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/tasks/%s/changes/file?file_index=0&chunk=0&view=%s&revision=%s&file_path=big.txt", task.ID, view, revision), nil)
					rec := httptest.NewRecorder()
					c := e.NewContext(req, rec)
					c.SetParamNames("taskId")
					c.SetParamValues(task.ID)
					if err := h.GetTaskChangesFile(c); err != nil {
						b.Fatal(err)
					}
					if rec.Code != http.StatusOK {
						b.Fatalf("status=%d", rec.Code)
					}
				}
				request()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					// Include reset overhead: cold means a completely empty chunk cache.
					if cold {
						h.diffChunks.mu.Lock()
						h.diffChunks.entries = nil
						h.diffChunks.bytes = 0
						h.diffChunks.mu.Unlock()
					}
					request()
				}
			})
		}
	}
}
