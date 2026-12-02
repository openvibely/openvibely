package geminiclient

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

var argumentBenchmarkSink any

// Fixtures are prepared outside the timed loop. All three layers receive the
// same fragments; Assembler includes final JSON encoding and SSE includes decoding.
func BenchmarkArgumentAssembly(b *testing.B) {
	for _, size := range []int{64 << 10, 128 << 10, 256 << 10} {
		for _, fragment := range []int{16, 64, 1024} {
			name := fmt.Sprintf("%dKiB/%dB", size>>10, fragment)
			piece := strings.Repeat("x", fragment)
			parts := make([]Part, size/fragment)
			var stream strings.Builder
			for i := range parts {
				more := i+1 < len(parts)
				parts[i] = Part{FunctionCall: &FunctionCall{ID: "call", Name: "write", WillContinue: more, PartialArgs: []PartialArg{{JSONPath: "$.content", StringValue: &piece, WillContinue: more}}}}
				encoded, _ := json.Marshal(parts[i])
				fmt.Fprintf(&stream, "data: {\"candidates\":[{\"content\":{\"parts\":[%s]}}]}\n\n", encoded)
			}
			stream.WriteString("data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n")
			fixture := stream.String()
			b.Run("Helper/"+name, func(b *testing.B) {
				path := []any{"content"}
				b.ReportAllocs()
				for b.Loop() {
					var root any = map[string]any{}
					for i := range parts {
						var err error
						root, err = setArgument(root, path, piece, i > 0)
						if err != nil {
							b.Fatal(err)
						}
					}
					argumentBenchmarkSink = root
				}
				checkArgumentBenchmark(b, size)
			})
			b.Run("Assembler/"+name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var a callAssembler
					var r turnResult
					for _, p := range parts {
						if err := a.add(&r, p); err != nil {
							b.Fatal(err)
						}
					}
					argumentBenchmarkSink = r.parts
				}
				checkArgumentBenchmark(b, size)
			})
			b.Run("SSE/"+name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var a callAssembler
					var r turnResult
					if err := parseStreamInto(strings.NewReader(fixture), nil, nil, &r, &a); err != nil {
						b.Fatal(err)
					}
					argumentBenchmarkSink = r.parts
				}
				checkArgumentBenchmark(b, size)
			})
		}
	}
}

func BenchmarkArgumentComplete(b *testing.B) {
	p := Part{FunctionCall: &FunctionCall{ID: "call", Name: "write", Args: json.RawMessage(`{"content":"hello"}`)}}
	b.ReportAllocs()
	for b.Loop() {
		var a callAssembler
		var r turnResult
		if err := a.add(&r, p); err != nil {
			b.Fatal(err)
		}
		argumentBenchmarkSink = r.parts
	}
}

// B.Loop has stopped the timer before these checks. Accept both the original
// helper's strings and appendable storage so the same benchmark runs at baseline.
func checkArgumentBenchmark(b *testing.B, size int) {
	b.Helper()
	var content string
	switch result := argumentBenchmarkSink.(type) {
	case map[string]any:
		switch v := result["content"].(type) {
		case string:
			content = v
		case interface{ String() string }:
			content = v.String()
		default:
			b.Fatalf("unexpected helper value %T", v)
		}
	case []Part:
		if len(result) != 1 {
			b.Fatalf("got %d calls", len(result))
		}
		var args struct{ Content string }
		if err := json.Unmarshal(result[0].FunctionCall.Args, &args); err != nil {
			b.Fatal(err)
		}
		content = args.Content
	default:
		b.Fatalf("unexpected result %T", result)
	}
	if content != strings.Repeat("x", size) {
		b.Fatal("assembled content differs")
	}
}
