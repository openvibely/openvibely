package handler

import (
	"fmt"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/gitdiff"
)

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
