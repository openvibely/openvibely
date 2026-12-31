package handler

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/gitdiff"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestDiffCountsWorktreeForcedColor(t *testing.T) {
	for _, color := range []string{"never", "always"} {
		t.Run(color, func(t *testing.T) {
			repo := createHandlerTestGitRepo(t)
			tree := t.TempDir()
			runGit(t, repo, "worktree", "add", "-b", "task", tree, "main")
			runGit(t, repo, "config", "color.diff", color)
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(tree, path), []byte(content), 0644); err != nil {
					t.Fatal(err)
				}
			}
			write("README.md", "committed\n")
			runGit(t, tree, "commit", "-am", "edit readme")
			write("README.md", "live\n")

			for _, tc := range []struct{ name, path, line string }{
				{"committed", "", "committed"},
				{"live", tree, "live"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					diff := service.GetWorktreeDiffWithUncommitted(repo, "task", "main", tc.path)
					if files, adds, dels := diffCounts(diff); files != 1 || adds != 1 || dels != 1 {
						t.Errorf("got %d files, +%d -%d, want 1 file, +1 -1: %q", files, adds, dels, diff)
					}
					file, ok := service.GetWorktreeDiffFileWithUncommitted(t.Context(), repo, "task", "main", tc.path, 0)
					if !ok || file != diff || !strings.Contains(file, "\n+"+tc.line+"\n") {
						t.Errorf("expected the same single-file patch with +%s, got %q", tc.line, file)
					}
				})
			}

			write("untracked.txt", "extra\n")
			diff := service.GetWorktreeDiffWithUncommitted(repo, "task", "main", tree)
			files := components.ParseDiffOutput(diff)
			if len(files) != 2 || files[0].Path != "README.md" || files[1].Path != "untracked.txt" {
				t.Errorf("expected tracked and untracked files exactly once, got %q", diff)
			}
			if got := runGit(t, repo, "config", "--local", "--get", "color.diff"); got != color {
				t.Errorf("color.diff changed from %q to %q", color, got)
			}
		})
	}
}

func TestDiffCountsIncludesOmittedFiles(t *testing.T) {
	var b strings.Builder
	for i := 0; i < gitdiff.MaxFiles+150; i++ {
		fmt.Fprintf(&b, "diff --git a/f%d b/f%d\n--- a/f%d\n+++ b/f%d\n@@ -0,0 +1 @@\n+x\n", i, i, i, i)
	}
	files, adds, _ := diffCounts(gitdiff.Limit(b.String()))
	if files != gitdiff.MaxFiles+150 || adds != gitdiff.MaxFiles {
		t.Fatalf("files=%d adds=%d, want %d files and %d adds", files, adds, gitdiff.MaxFiles+150, gitdiff.MaxFiles)
	}
}

func TestDiffCountsSQLDeletionAndMirroredInsertion(t *testing.T) {
	deletion := "diff --git a/query.sql b/query.sql\n--- a/query.sql\n+++ b/query.sql\n@@ -1,2 +1 @@\n--- obsolete\n SELECT 1;\n"
	if _, adds, dels := diffCounts(deletion); adds != 0 || dels != 1 {
		t.Fatalf("deleted SQL comment: adds=%d dels=%d, want 0 and 1", adds, dels)
	}
	addition := "diff --git a/query.sql b/query.sql\n--- a/query.sql\n+++ b/query.sql\n@@ -1 +1,2 @@\n SELECT 1;\n+++ example\n"
	if _, adds, dels := diffCounts(addition); adds != 1 || dels != 0 {
		t.Fatalf("added '++ example' line: adds=%d dels=%d, want 1 and 0", adds, dels)
	}
}
