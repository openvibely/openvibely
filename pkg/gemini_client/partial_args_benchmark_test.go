package geminiclient

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

var argumentBenchmarkSink any

// Fixtures are prepared outside the timer; each iteration starts a fresh call.
// Helper excludes path parsing and serialization, Assembler includes both, and
// SSE additionally includes wire decoding through the production stream parser.
func BenchmarkGeminiArguments(b *testing.B) {
	for _, size := range []int{64 << 10, 128 << 10, 256 << 10} {
		for _, fragment := range []int{16, 64, 1024} {
			chunk := strings.Repeat("x", fragment)
			want := strings.Repeat(chunk, size/fragment)
			parts := make([]Part, size/fragment)
			var wire strings.Builder
			for i := range parts {
				more := i+1 < len(parts)
				parts[i] = Part{FunctionCall: &FunctionCall{ID: "call", Name: "write", PartialArgs: []PartialArg{{JSONPath: "$.content", StringValue: &chunk, WillContinue: more}}, WillContinue: more}}
				encoded, err := json.Marshal(parts[i])
				if err != nil {
					b.Fatal(err)
				}
				fmt.Fprintf(&wire, "data: {\"candidates\":[{\"content\":{\"parts\":[%s]}}]}\n\n", encoded)
			}
			wire.WriteString("data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n")
			stream := wire.String()
			label := fmt.Sprintf("%dKiB/%dB", size>>10, fragment)
			b.Run("Helper/"+label, func(b *testing.B) {
				path := []any{"content"}
				var root any
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					root = map[string]any{}
					for i := range parts {
						var err error
						root, err = setArgument(root, path, chunk, i > 0)
						if err != nil {
							b.Fatal(err)
						}
					}
					argumentBenchmarkSink = root
				}
				b.StopTimer()
				// Accept the baseline's string and the revised internal string builder.
				value := root.(map[string]any)["content"]
				if s, ok := value.(fmt.Stringer); ok {
					value = s.String()
				}
				if value != want {
					b.Fatal("incorrect assembled content")
				}
			})
			b.Run("Assembler/"+label, func(b *testing.B) {
				var result turnResult
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					var a callAssembler
					result = turnResult{}
					for _, part := range parts {
						if err := a.add(&result, part); err != nil {
							b.Fatal(err)
						}
					}
					if len(a.pending) != 0 {
						b.Fatal("retained completed call")
					}
					argumentBenchmarkSink = result.parts
				}
				b.StopTimer()
				checkBenchmarkArguments(b, result, want)
			})
			b.Run("SSE/"+label, func(b *testing.B) {
				var result turnResult
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					var a callAssembler
					result = turnResult{}
					if err := parseStreamInto(strings.NewReader(stream), nil, nil, &result, &a); err != nil {
						b.Fatal(err)
					}
					if len(a.pending) != 0 {
						b.Fatal("retained completed call")
					}
					argumentBenchmarkSink = result.parts
				}
				b.StopTimer()
				checkBenchmarkArguments(b, result, want)
			})
		}
	}
}

func checkBenchmarkArguments(b *testing.B, result turnResult, want string) {
	b.Helper()
	if len(result.parts) != 1 {
		b.Fatalf("got %d parts", len(result.parts))
	}
	var args map[string]string
	if err := json.Unmarshal(result.parts[0].FunctionCall.Args, &args); err != nil {
		b.Fatal(err)
	}
	if args["content"] != want {
		b.Fatal("incorrect decoded content")
	}
}

func BenchmarkGeminiCompleteArguments(b *testing.B) {
	part := Part{FunctionCall: &FunctionCall{ID: "call", Name: "write", Args: json.RawMessage(`{"content":"small"}`)}}
	encoded, err := json.Marshal(part)
	if err != nil {
		b.Fatal(err)
	}
	stream := fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"parts\":[%s]},\"finishReason\":\"STOP\"}]}\n\n", encoded)
	for _, mode := range []string{"Assembler", "SSE"} {
		b.Run(mode, func(b *testing.B) {
			var result turnResult
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				var a callAssembler
				result = turnResult{}
				if mode == "Assembler" {
					err = a.add(&result, part)
				} else {
					err = parseStreamInto(strings.NewReader(stream), nil, nil, &result, &a)
				}
				if err != nil {
					b.Fatal(err)
				}
				argumentBenchmarkSink = result.parts
			}
			b.StopTimer()
			checkBenchmarkArguments(b, result, "small")
		})
	}
}
