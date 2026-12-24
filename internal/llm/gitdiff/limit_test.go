package gitdiff

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fileDiff(name string, lines int, width int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nindex 1..2 100644\n--- a/%s\n+++ b/%s\n@@ -0,0 +1,%d @@\n", name, name, name, name, lines)
	row := "+" + strings.Repeat("x", width) + "\n"
	for i := 0; i < lines; i++ {
		b.WriteString(row)
	}
	return b.String()
}

func TestLimiterKeepsSmallDiffUnchanged(t *testing.T) {
	in := fileDiff("a.go", 3, 10) + fileDiff("b.go", 2, 5)
	l := NewLimiter()
	l.WriteString(in)
	if got := l.String(); got != in {
		t.Fatalf("small diff changed:\n%q\nwant\n%q", got, in)
	}
}

func TestLimiterMarksOversizedFile(t *testing.T) {
	l := NewLimiter()
	l.WriteString(fileDiff("big.txt", 600, 1000) + fileDiff("small.go", 1, 1))
	got := l.String()
	if !strings.Contains(got, "+++ b/big.txt\n"+TooLargeMarker+" +600 -0\n") {
		t.Fatalf("oversized file not reduced to header + marker: %.300q", got)
	}
	if !strings.Contains(got, "diff --git a/small.go") || !strings.Contains(got, "+x\n") {
		t.Fatal("later small file dropped")
	}
	if len(got) > 1024 {
		t.Fatalf("oversized content leaked: %d bytes", len(got))
	}
}

func TestLimiterEnforcesTotalBytes(t *testing.T) {
	l := NewLimiter()
	for i := 0; i < 5; i++ {
		l.WriteString(fileDiff(fmt.Sprintf("f%d.txt", i), 100, 3000))
	}
	got := l.String()
	if len(got) > MaxTotalBytes+4096 {
		t.Fatalf("total %d exceeds limit", len(got))
	}
	if strings.Count(got, TooLargeMarker) == 0 || strings.Count(got, "diff --git") != 5 {
		t.Fatalf("expected all files listed and later ones marked too large")
	}
}

func TestLimiterCapsFileCount(t *testing.T) {
	l := NewLimiter()
	for i := 0; i < MaxFiles+7; i++ {
		l.WriteString(fileDiff(fmt.Sprintf("f%d.txt", i), 1, 1))
	}
	got := l.String()
	if n := strings.Count(got, "diff --git"); n != MaxFiles {
		t.Fatalf("listed %d files, want %d", n, MaxFiles)
	}
	if OmittedFiles(got) != 7 {
		t.Fatalf("omitted = %d, want 7", OmittedFiles(got))
	}
}

func TestLimiterUntrackedSkipsReadingLargeFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), make([]byte, MaxFileBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l := NewLimiter()
	l.AddUntracked(dir, "big.bin")
	l.AddUntracked(dir, "small.txt")
	got := l.String()
	if !strings.Contains(got, "new file mode 100644\n"+TooLargeMarker) || strings.Contains(got, "Binary files") {
		t.Fatalf("large untracked file not marked too large: %q", got)
	}
	if !strings.Contains(got, "+hi\n") {
		t.Fatalf("small untracked file missing: %q", got)
	}
}

func TestLimitCapsSavedDiff(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 5; i++ {
		b.WriteString(fileDiff(fmt.Sprintf("f%d.txt", i), 100, 3000))
	}
	if got := Limit(b.String()); len(got) > MaxTotalBytes+4096 || !strings.Contains(got, TooLargeMarker) {
		t.Fatalf("saved diff not capped: %d bytes", len(got))
	}
	small := fileDiff("a.go", 2, 3)
	if got := Limit(small); got != small {
		t.Fatalf("small saved diff changed: %q", got)
	}
}

func TestLimiterTooLargeMarkerKeepsCounts(t *testing.T) {
	in := "diff --git a/big.txt b/big.txt\n--- a/big.txt\n+++ b/big.txt\n@@ -1,600 +1,700 @@\n" +
		strings.Repeat("-"+strings.Repeat("o", 1000)+"\n", 600) + strings.Repeat("+"+strings.Repeat("n", 1000)+"\n", 700)
	got := Limit(in)
	var adds, dels int
	var ok bool
	for _, line := range strings.Split(got, "\n") {
		if a, d, counted, found := ParseTooLargeMarker(line); found && counted {
			adds, dels, ok = a, d, true
		}
	}
	if !ok || adds != 700 || dels != 600 {
		t.Fatalf("marker counts = +%d -%d (found=%v), want +700 -600: %q", adds, dels, ok, got)
	}
}

func TestOmittedFilesIgnoresContentLines(t *testing.T) {
	diff := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -0,0 +1 @@\n+" + omittedPrefix + "5\n"
	if n := OmittedFiles(Limit(diff)); n != 0 {
		t.Fatalf("content line counted as omitted files: %d", n)
	}
}

func TestLimiterUntrackedBinaryAndText(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "img.bin"), append([]byte{0}, make([]byte, 20000)...), 0o644); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("line\n", 3000)
	if err := os.WriteFile(filepath.Join(dir, "long.txt"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	l := NewLimiter()
	l.AddUntracked(dir, "img.bin")
	l.AddUntracked(dir, "long.txt")
	got := l.String()
	if !strings.Contains(got, "Binary files /dev/null and b/img.bin differ") {
		t.Fatalf("binary file not detected: %.200q", got)
	}
	if !strings.Contains(got, "@@ -0,0 +1,3000 @@") || strings.Count(got, "+line\n") != 3000 {
		t.Fatal("text file past the 8 KB sniff was truncated")
	}
}
