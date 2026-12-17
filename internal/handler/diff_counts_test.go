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
