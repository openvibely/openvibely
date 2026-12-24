package components

import (
	"bytes"
	"context"
	"fmt"
	"github.com/openvibely/openvibely/internal/llm/gitdiff"
	"reflect"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestDiffChunksPreserveLinesAndSplitPairs(t *testing.T) {
	file := DiffFile{Path: "big.go"}
	hunk := DiffHunk{Header: "@@ -1,601 +1,501 @@"}
	for i := 1; i <= 600; i++ {
		hunk.Lines = append(hunk.Lines, DiffLine{Type: "del", Content: fmt.Sprint(i), OldNum: i})
	}
	for i := 1; i <= 500; i++ {
		hunk.Lines = append(hunk.Lines, DiffLine{Type: "add", Content: fmt.Sprint(i), NewNum: i})
	}
	hunk.Lines = append(hunk.Lines, DiffLine{Type: "del", Content: "another old", OldNum: 601}, DiffLine{Type: "add", Content: "another new", NewNum: 501})
	hunk.Lines = append(hunk.Lines, DiffLine{Type: "ctx", Content: "end", OldNum: 602, NewNum: 502})
	file.Hunks = []DiffHunk{hunk}
	for _, view := range []string{"inline", "split"} {
		t.Run(view, func(t *testing.T) {
			chunks := DiffFileChunks(file, view)
			if len(chunks) < 3 {
				t.Fatal("expected several bounded chunks")
			}
			var lines []DiffLine
			var pairs []SplitPair
			for _, chunk := range chunks {
				count := 0
				for _, h := range chunk.Hunks {
					lines = append(lines, h.Lines...)
					p := splitHunkLines(h)
					pairs = append(pairs, p...)
					if view == "split" {
						count += len(p)
					} else {
						count += len(h.Lines)
					}
				}
				if count > diffChunkRows {
					t.Fatalf("unbounded chunk: %d", count)
				}
			}
			if view == "inline" && !reflect.DeepEqual(lines, hunk.Lines) {
				t.Fatal("inline lines lost or reordered")
			}
			if view == "split" && !reflect.DeepEqual(pairs, buildSplitLines(hunk.Lines)) {
				t.Fatal("split alignment changed across chunk boundary")
			}
		})
	}
}

// Compare complete outputs with the original constructor, including boundaries
// and stored split pairs, rather than only comparing flattened line contents.
func TestDiffChunksMatchReference(t *testing.T) {
	lines := func(kind string, count int, content string) []DiffLine {
		result := make([]DiffLine, count)
		for i := range result {
			result[i] = DiffLine{Type: kind, Content: content}
		}
		return result
	}
	file := func(hunks ...DiffHunk) DiffFile {
		oldNum, newNum := 0, 0
		for h := range hunks {
			for i := range hunks[h].Lines {
				line := &hunks[h].Lines[i]
				if line.Type != "add" {
					oldNum++
					line.OldNum = oldNum
				}
				if line.Type != "del" {
					newNum++
					line.NewNum = newNum
				}
			}
		}
		return DiffFile{Path: "new.go", OldPath: "old.go", Status: "renamed", Hunks: hunks}
	}
	check := func(name string, input DiffFile) {
		t.Helper()
		for _, view := range []string{"inline", "split"} {
			t.Run(name+"/"+view, func(t *testing.T) {
				want := referenceDiffFileChunks(input, view)
				got := DiffFileChunks(input, view)
				if !reflect.DeepEqual(got, want) {
					t.Fatal("chunk content, boundaries, metadata, line numbers or split alignment differ from original")
				}
			})
		}
	}
	for _, kind := range []string{"add", "del", "ctx"} {
		for _, count := range []int{199, 200, 201} {
			check(fmt.Sprintf("%s/%d", kind, count), file(DiffHunk{Header: "rows", Lines: lines(kind, count, "line")}))
		}
	}
	for _, counts := range [][2]int{{601, 401}, {199, 201}, {401, 601}} {
		replacement := lines("del", counts[0], "old")
		replacement = append(replacement, lines("add", counts[1], "new")...)
		check(fmt.Sprintf("replacement/%d-%d", counts[0], counts[1]), file(DiffHunk{Header: "replacement", Lines: replacement}))
	}
	for _, size := range []int{32768, 32769, 65537} {
		check(fmt.Sprintf("bytes/%d", size), file(DiffHunk{Header: "bytes", Lines: lines("add", 3, strings.Repeat("x", size))}))
	}
	check("single-long-line", file(DiffHunk{Header: "long", Lines: lines("del", 1, strings.Repeat("x", 65537))}))
	check("bytes-across-hunks", file(
		DiffHunk{Header: "first", Lines: lines("ctx", 1, strings.Repeat("x", 32768))},
		DiffHunk{Header: "second", Lines: append(lines("ctx", 1, strings.Repeat("y", 32768)), lines("ctx", 1, "z")...)},
	))
	pair := lines("ctx", 1, "before")
	pair = append(pair, lines("del", 1, strings.Repeat("d", 40000))...)
	pair = append(pair, lines("add", 1, strings.Repeat("a", 40000))...)
	pair = append(pair, lines("ctx", 1, "after")...)
	check("oversized-split-pair", file(DiffHunk{Header: "pair", Lines: pair}))
	mixed := lines("ctx", 1, "before")
	mixed = append(mixed, lines("del", 401, "old")...)
	mixed = append(mixed, lines("add", 201, "new")...)
	mixed = append(mixed, lines("ctx", 1, "after")...)
	check("mixed-multiple-headers", file(
		DiffHunk{Header: "first", Lines: mixed},
		DiffHunk{Header: "empty"},
		DiffHunk{Header: "last", Lines: lines("ctx", 201, "tail")},
	))
	check("empty", file())
	check("empty-hunk", file(DiffHunk{Header: "empty"}))
	check("binary", DiffFile{Path: "image.png", IsBinary: true})
}

func TestProgressiveDiffIncludesEveryFileWithoutBodies(t *testing.T) {
	var diff strings.Builder
	for i := 0; i < 350; i++ {
		fmt.Fprintf(&diff, "diff --git a/f%d b/f%d\n--- a/f%d\n+++ b/f%d\n@@ -0,0 +1 @@\n+hello\n", i, i, i, i)
	}
	var out bytes.Buffer
	if err := DiffViewer(diff.String(), "task", nil, "inline").Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `data-diff-path="f349"`) || strings.Contains(out.String(), "<tr") {
		t.Fatal("manifest must contain all files without eagerly rendering rows")
	}
	if strings.Contains(out.String(), `class="diff-file-card `) {
		t.Fatal("initial response still contains file cards")
	}
	if out.Len() > 256*1024 {
		t.Fatalf("350-file index response is too large: %d bytes", out.Len())
	}
	t.Logf("350-file initial HTML: %d bytes, no file cards", out.Len())
	if _, ok := DiffRenderMetaByIndex(diff.String(), 349); !ok {
		t.Fatal("file after former cap is inaccessible")
	}
}

func TestDiffFileRevisionScopesComments(t *testing.T) {
	f := DiffFile{Path: "a"}
	revision := DiffFileRevision(f, nil)
	if revision != DiffFileRevision(f, []models.ReviewComment{{FilePath: "b", CommentText: "other"}}) {
		t.Fatal("unrelated review invalidated file")
	}
	if revision == DiffFileRevision(f, []models.ReviewComment{{FilePath: "a", CommentText: "review"}}) {
		t.Fatal("review did not invalidate file")
	}
}

func TestChunkReviewAtBoundary(t *testing.T) {
	file := DiffFile{Path: "review.go", Hunks: []DiffHunk{{Header: "@@ -0,0 +1,401 @@"}}}
	for i := 1; i <= 401; i++ {
		file.Hunks[0].Lines = append(file.Hunks[0].Lines, DiffLine{Type: "add", Content: "line", NewNum: i})
	}
	comments := []models.ReviewComment{{ID: "boundary-review", FilePath: file.Path, LineNumber: 201, LineType: "new", CommentText: "Keep this review"}}
	for _, view := range []string{"inline", "split"} {
		chunks := DiffFileChunks(file, view)
		for index := range chunks {
			var out bytes.Buffer
			if err := DiffChunk(chunks, 0, view, "task", comments, index, DiffFileRevision(file, comments)).Render(context.Background(), &out); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "boundary-review") != (index == 1) {
				t.Fatalf("%s: review attached to wrong chunk %d", view, index)
			}
		}
	}
}

func TestDiffChunkContainingLine(t *testing.T) {
	file := DiffFile{Path: "large", Hunks: []DiffHunk{{Header: "replacement"}}}
	for i := 1; i <= 1000; i++ {
		file.Hunks[0].Lines = append(file.Hunks[0].Lines, DiffLine{Type: "del", OldNum: i}, DiffLine{Type: "add", NewNum: i})
	}
	for _, view := range []string{"inline", "split"} {
		chunks := DiffFileChunks(file, view)
		expected := 4
		if view == "split" {
			expected = 2
		}
		for _, anchor := range [][2]int{{401, 0}, {0, 401}, {1, 401}, {401, 9999}} {
			index, found := DiffChunkContainingLine(chunks, anchor[0], anchor[1])
			if !found || index != expected {
				t.Fatalf("%s anchor %v: got %d,%t want %d", view, anchor, index, found, expected)
			}
		}
		if _, found := DiffChunkContainingLine(chunks, 0, 9999); found {
			t.Fatal("missing line matched")
		}
		if _, found := DiffChunkContainingLine(chunks, 0, 0); found {
			t.Fatal("empty anchor matched")
		}
	}
}

func TestDiffCodeRevisionExcludesReviewAnnotations(t *testing.T) {
	file := ParseDiffOutput("diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -0,0 +1 @@\n+code\n")[0]
	before := progressiveDiffMetas([]DiffFile{file}, nil)[0]
	for _, text := range []string{"new comment", "edited comment"} {
		after := progressiveDiffMetas([]DiffFile{file}, []models.ReviewComment{{FilePath: "a", CommentText: text}})[0]
		if before.CodeRevision != after.CodeRevision {
			t.Fatal("review changed chunk identity")
		}
		if before.Revision == after.Revision {
			t.Fatal("review no longer invalidates displayed card")
		}
		var output bytes.Buffer
		if err := diffViewerWithReviewContent([]DiffFileRenderMeta{after}, 0, "task", nil, "inline", "viewer-revision").Render(context.Background(), &output); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), `data-code-revision="`+before.CodeRevision+`"`) {
			t.Fatal("file index omitted code identity")
		}
	}
	file.Hunks[0].Lines[0].Content = "different code"
	if DiffCodeRevision(file) == before.CodeRevision {
		t.Fatal("code changes must invalidate chunks")
	}
}

func TestDiffFileTooLarge(t *testing.T) {
	file := func(lines int, content string) DiffFile {
		hunk := DiffHunk{}
		for i := 0; i < lines; i++ {
			hunk.Lines = append(hunk.Lines, DiffLine{Type: "add", Content: content})
		}
		return DiffFile{Path: "f", Hunks: []DiffHunk{hunk}}
	}
	if DiffFileTooLarge(file(gitdiff.MaxFileLines, "x")) {
		t.Fatal("line limit should be inclusive")
	}
	if !DiffFileTooLarge(file(gitdiff.MaxFileLines+1, "x")) {
		t.Fatal("over line limit not detected")
	}
	if DiffFileTooLarge(file(1, strings.Repeat("x", gitdiff.MaxFileBytes))) {
		t.Fatal("byte limit should be inclusive")
	}
	if !DiffFileTooLarge(file(1, strings.Repeat("x", gitdiff.MaxFileBytes+1))) {
		t.Fatal("over byte limit not detected")
	}
}

func TestProgressiveDiffMetasOrderByPathAndKeepSourceIndex(t *testing.T) {
	var diff strings.Builder
	for _, path := range []string{"httpapi/plan.go", "store/holds.go", "httpapi/hold_test.go"} {
		fmt.Fprintf(&diff, "diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -0,0 +1 @@\n+%[1]s\n", path)
	}
	metas := progressiveDiffMetas(ParseDiffOutput(diff.String()), nil)
	want := []string{"httpapi/hold_test.go", "httpapi/plan.go", "store/holds.go"}
	if len(metas) != len(want) {
		t.Fatalf("got %d files, want %d", len(metas), len(want))
	}
	for i, meta := range metas {
		if meta.File.Path != want[i] {
			t.Fatalf("position %d got %q, want %q", i, meta.File.Path, want[i])
		}
		lazy, ok := DiffRenderMetaByIndex(diff.String(), meta.Index)
		if !ok || lazy.File.Path != meta.File.Path {
			t.Fatalf("lazy index %d resolved %q, want %q", meta.Index, lazy.File.Path, meta.File.Path)
		}
	}
}

func TestDiffViewerMarksOversizedFiles(t *testing.T) {
	diff := "diff --git a/small.txt b/small.txt\n--- a/small.txt\n+++ b/small.txt\n@@ -0,0 +1 @@\n+ok\n" +
		"diff --git a/huge.txt b/huge.txt\n--- a/huge.txt\n+++ b/huge.txt\n@@ -0,0 +1,50001 @@\n" + strings.Repeat("+x\n", gitdiff.MaxFileLines+1)
	metas := progressiveDiffMetas(ParseDiffOutput(diff), nil)
	if !metas[0].TooLarge || metas[1].TooLarge {
		t.Fatal("wrong too-large flags")
	}
	var output strings.Builder
	if err := diffViewerWithReviewContent(metas, 0, "task", nil, "inline", "rev").Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Count(output.String(), `data-diff-too-large="true"`) != 1 {
		t.Fatal("expected one too-large marker")
	}
}

func TestOversizedDiffFileRevisionTracksContent(t *testing.T) {
	file := DiffFile{Path: "huge.txt", Hunks: []DiffHunk{{Header: "@@", Lines: make([]DiffLine, gitdiff.MaxFileLines+1)}}}
	for i := range file.Hunks[0].Lines {
		file.Hunks[0].Lines[i] = DiffLine{Type: "add", Content: "x", NewNum: i + 1}
	}
	meta := progressiveDiffMetas([]DiffFile{file}, nil)[0]
	if meta.CodeRevision != DiffCodeRevision(file) {
		t.Fatal("page and chunk handler disagree on revision")
	}
	withComment := progressiveDiffMetas([]DiffFile{file}, []models.ReviewComment{{FilePath: "huge.txt", CommentText: "c"}})[0]
	if withComment.CodeRevision != meta.CodeRevision || withComment.Revision == meta.Revision {
		t.Fatal("review comments must change only the card revision")
	}
	changed := file
	changed.Hunks = []DiffHunk{{Header: "@@", Lines: append([]DiffLine(nil), file.Hunks[0].Lines...)}}
	changed.Hunks[0].Lines[7].Content = "y"
	if DiffCodeRevision(changed) == meta.CodeRevision {
		t.Fatal("content change kept the same revision")
	}
}

func TestDiffChunkRowCountsMatchRenderedRows(t *testing.T) {
	file := DiffFile{Path: "rows.go", Hunks: []DiffHunk{{Header: "@@ -1,250 +1,237 @@"}}}
	for i := 1; i <= 250; i++ {
		file.Hunks[0].Lines = append(file.Hunks[0].Lines, DiffLine{Type: "del", Content: "old", OldNum: i})
	}
	for i := 1; i <= 237; i++ {
		file.Hunks[0].Lines = append(file.Hunks[0].Lines, DiffLine{Type: "add", Content: "new", NewNum: i})
	}
	for _, view := range []string{"inline", "split"} {
		chunks := DiffFileChunks(file, view)
		counts := strings.Split(diffChunkRowCounts(chunks, view), ",")
		if len(counts) != len(chunks) || len(chunks) < 2 {
			t.Fatalf("%s: %d counts for %d chunks", view, len(counts), len(chunks))
		}
		for index := range chunks {
			var out bytes.Buffer
			if err := DiffChunk(chunks, 0, view, "task", nil, index, "").Render(context.Background(), &out); err != nil {
				t.Fatal(err)
			}
			rows := strings.Count(out.String(), "<tr")
			if fmt.Sprint(rows) != counts[index] {
				t.Fatalf("%s chunk %d: rendered %d rows, reported %s", view, index, rows, counts[index])
			}
		}
	}
}

func TestParseDiffOutputMarksLimitedFilesTooLarge(t *testing.T) {
	tracked := "diff --git a/huge.txt b/huge.txt\n--- a/huge.txt\n+++ b/huge.txt\n@@ -0,0 +1,20001 @@\n" + strings.Repeat("+x\n", gitdiff.MaxFileLines+1)
	for _, file := range ParseDiffOutput(gitdiff.Limit(tracked + "diff --git a/b.go b/b.go\nnew file mode 100644\n" + gitdiff.TooLargeMarker + "\n")) {
		if !DiffFileTooLarge(file) {
			t.Fatalf("%s not marked too large", file.Path)
		}
		if file.Path == "huge.txt" && diffStatCounts(file).Adds != gitdiff.MaxFileLines+1 {
			t.Fatalf("huge.txt adds = %d, want %d", diffStatCounts(file).Adds, gitdiff.MaxFileLines+1)
		}
	}
}
