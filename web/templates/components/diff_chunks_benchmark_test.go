package components

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

var diffChunksSink []DiffFile

func chunkFixture(n int, kind string) DiffFile {
	h := DiffHunk{Header: "@@ generated @@", Lines: make([]DiffLine, n)}
	old, next := 0, 0
	for i := range h.Lines {
		typ := kind
		if kind == "mixed" {
			switch i % 700 {
			case 0, 699:
				typ = "ctx"
			default:
				if i%700 < 401 {
					typ = "del"
				} else {
					typ = "add"
				}
			}
		}
		line := DiffLine{Type: typ, Content: "a short generated source line"}
		if typ != "add" {
			old++
			line.OldNum = old
		}
		if typ != "del" {
			next++
			line.NewNum = next
		}
		h.Lines[i] = line
	}
	return DiffFile{Path: "generated.txt", Hunks: []DiffHunk{h}}
}

func BenchmarkDiffFileChunks(b *testing.B) {
	for _, kind := range []string{"add", "mixed"} {
		for _, n := range []int{1000, 10000, 50000} {
			file := chunkFixture(n, kind)
			for _, view := range []string{"inline", "split"} {
				b.Run(fmt.Sprintf("%s/%d/%s", kind, n, view), func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						diffChunksSink = DiffFileChunks(file, view)
					}
				})
			}
		}
	}
}

func TestDiffChunksMatchOriginal(t *testing.T) {
	fixtures := map[string]DiffFile{"empty": {}, "binary": {Path: "image", IsBinary: true}, "empty-hunk": {Hunks: []DiffHunk{{Header: "empty"}}}}
	for _, kind := range []string{"add", "del", "ctx", "mixed"} {
		for _, n := range []int{199, 200, 201, 1401} {
			fixtures[fmt.Sprintf("%s/%d", kind, n)] = chunkFixture(n, kind)
		}
	}
	for _, size := range []int{32768, 32769, 65537} {
		f := chunkFixture(3, "add")
		for i := range f.Hunks[0].Lines {
			f.Hunks[0].Lines[i].Content = strings.Repeat("x", size)
		}
		fixtures[fmt.Sprintf("bytes/%d", size)] = f
	}
	moreAdds := chunkFixture(199, "del")
	moreAdds.Hunks[0].Lines = append(moreAdds.Hunks[0].Lines, chunkFixture(201, "add").Hunks[0].Lines...)
	fixtures["more-adds-than-deletes"] = moreAdds
	acrossHunks := chunkFixture(1, "ctx")
	acrossHunks.Hunks[0].Lines[0].Content = strings.Repeat("x", 32768)
	second := DiffHunk{Header: "second", Lines: []DiffLine{
		{Type: "ctx", Content: strings.Repeat("y", 32768), OldNum: 2, NewNum: 2},
		{Type: "ctx", Content: "z", OldNum: 3, NewNum: 3},
	}}
	acrossHunks.Hunks = append(acrossHunks.Hunks, second)
	fixtures["bytes-across-hunks"] = acrossHunks
	f := chunkFixture(1401, "mixed")
	f.Hunks = append(f.Hunks, DiffHunk{Header: "empty"}, chunkFixture(201, "ctx").Hunks[0])
	f.Hunks[2].Header = "second header"
	fixtures["headers"] = f
	// A replacement pair itself crosses the byte boundary and must remain intact.
	f = chunkFixture(3, "ctx")
	f.Hunks[0].Lines[1] = DiffLine{Type: "del", OldNum: 2, Content: strings.Repeat("d", 40000)}
	f.Hunks[0].Lines[2] = DiffLine{Type: "add", NewNum: 2, Content: strings.Repeat("a", 40000)}
	fixtures["large-pair"] = f
	for name, file := range fixtures {
		for _, view := range []string{"inline", "split"} {
			t.Run(name+"/"+view, func(t *testing.T) {
				want, got := referenceDiffFileChunks(file, view), DiffFileChunks(file, view)
				if !reflect.DeepEqual(got, want) {
					t.Fatal("chunk content, metadata, boundaries or alignment changed")
				}
				if diffChunkRowCounts(got, view) != diffChunkRowCounts(want, view) {
					t.Fatal("row counts changed")
				}
			})
		}
	}
}
