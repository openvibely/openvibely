package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

var legacyThinkingClose = regexp.MustCompile(`(?m)^[\t ]*\[/Thinking\][\t ]*\r?(?:\n|$)`)
var legacyToolClose = regexp.MustCompile(`(?m)^[\t ]*\[/Tool\][\t ]*\r?(?:\n|$)`)

func TestFindCloseLineMatchesRegexp(t *testing.T) {
	inputs := []string{
		"", "[/Tool]", "[/Tool]\n", "x[/Tool]\n[/Tool]", " \t[/Tool] \t\r\nrest", "[/Tool]x\n[/Tool]\r",
		"a\n  [/Tool]  \nb", "[/Tool]\r\r\n[/Tool]\n", "a\n[/Tool] y\n\t[/Tool]", "\n\n[/Tool]",
		"[/Thinking]\n", "text\n [/Thinking]\t\nmore", "x [/Thinking]\n", "[/Thinking]\r", "é\n[/Thinking]",
		"a\r\n[/Tool]\r\n", "[/Tool][/Tool]\n", "\t\t\n[/Tool]", "abc [/Tool]\n  [/Tool]",
	}
	for _, in := range inputs {
		for marker, re := range map[string]*regexp.Regexp{"[/Tool]": legacyToolClose, "[/Thinking]": legacyThinkingClose} {
			want := re.FindStringIndex(in)
			got := findCloseLine(in, marker)
			if fmt.Sprint(want) != fmt.Sprint(got) {
				t.Errorf("%q %s: got %v want %v", in, marker, got, want)
			}
		}
	}
}

func legacyDisplayRecords(items []DisplayItem) [][]byte {
	var out [][]byte
	for _, item := range items {
		raw, _ := json.Marshal(item)
		out = append(out, raw)
	}
	return out
}

func sampleDisplayOutput() string {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "Some text <b>&</b> \u2028 line %d\n[Thinking]\nthinking %d\n[/Thinking]\n[Using tool: read_file | path/%d]\n[Tool read_file done]\n%s\n[/Tool]\n", i, i, i, strings.Repeat("code line \"quoted\"\n", 50))
	}
	b.WriteString("[Compaction done | 12]\n\xff tail")
	return b.String()
}

func TestDisplayRecordsMatchesMarshal(t *testing.T) {
	items := ParseDisplay(sampleDisplayOutput())
	items = append(items, DisplayItem{Type: "text", Text: "bad \xff utf8 \x00"})
	records, err := DisplayRecords(items)
	if err != nil {
		t.Fatal(err)
	}
	want := legacyDisplayRecords(items)
	for i := range want {
		if !bytes.Equal(records[i].Payload, want[i]) {
			t.Fatalf("item %d: got %s want %s", i, records[i].Payload, want[i])
		}
	}
}

func BenchmarkParseDisplayRecords(b *testing.B) {
	out := sampleDisplayOutput()
	b.SetBytes(int64(len(out)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := DisplayRecords(ParseDisplay(out)); err != nil {
			b.Fatal(err)
		}
	}
}

func TestFindDisplayControlsMatchesRegexp(t *testing.T) {
	inputs := []string{
		"", "[Thinking]", "[Thinking]\n", " \t[Thinking] \r\nx", "a[Thinking]\n[Thinking]\n",
		"[Using tool: a | b]\n[Tool a done]\nout\n[/Tool]\n", "[Tool a error]\r", "[Tool a done]\r\r\n",
		"[Compaction started]\n[Compaction done | 5]\n[Compaction failed]", "[x] [Thinking]\n",
		"\n\n  [Using tool: x]  \n", "[Using tool: ]\n", "[[Thinking]\n", "é [Thinking]\n[Thinking]",
		"[Thinking]\n[Thinking]\n", "line\r\n[Thinking]\r\n", sampleDisplayOutput(),
	}
	for _, in := range inputs {
		want := displayControl.FindAllStringSubmatchIndex(in, -1)
		got := findDisplayControls(in)
		if fmt.Sprint(want) != fmt.Sprint(got) {
			t.Errorf("%q: got %v want %v", in, got, want)
		}
	}
}

func BenchmarkParseDisplayMarkdownControls(b *testing.B) {
	for _, tc := range []struct {
		name, chunk string
		count       int
	}{
		{"plain", "hello, world\n", 20},
		{"inline100", "`text`\n[Using tool: shell]\n", 100},
		{"inline1000", "`text`\n[Using tool: shell]\n", 1000},
		{"inline5000", "`text`\n[Using tool: shell]\n", 5000},
		{"fenced", "```\n[Using tool: example]\n```\n[Using tool: shell]\n", 1000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			input := strings.Repeat(tc.chunk, tc.count)
			b.ReportAllocs()
			for b.Loop() {
				ParseDisplay(input)
			}
		})
	}
}

// A quoted closer must not turn the remaining notes into an answer (#2020).
func TestParseDisplayThinkingCodeClosers(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		for _, tc := range []struct {
			name, body, closer string
		}{
			{"tilde", "~~~text\n[/Thinking]\n~~~\nMore notes", "[/Thinking]"},
			{"backtick", "```text\n[/Thinking]\n```\nMore notes", "[/Thinking]"},
			{"repeated_indented", "~~~text\n  [/Thinking]\n\t[/Thinking] \t\n[/Thinking]\n~~~\nMore notes", " \t[/Thinking] \t"},
			{"multiple_ranges", "```\n[/Thinking]\n```\n~~~\n[/Thinking]\n~~~\nMore notes", "[/Thinking]"},
			{"inline_span", "`example\n[/Thinking]\n`\nMore notes", "[/Thinking]"},
		} {
			for _, complete := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%q/complete=%t", tc.name, newline, complete), func(t *testing.T) {
					prefix := "[Thinking]" + newline
					body := strings.ReplaceAll(tc.body, "\n", newline)
					want := []DisplayItem{{Type: "thinking", Prefix: prefix, Text: body, Complete: complete}}
					raw := prefix + body
					if complete {
						want[0].Text += newline
						want[0].Suffix = tc.closer + newline
						raw += newline + want[0].Suffix + "Final answer"
						want = append(want, DisplayItem{Type: "text", Text: "Final answer", Complete: true})
					}
					assertDisplayItems(t, raw, want)
				})
			}
		}
	}
}

func TestParseDisplayThinkingParagraphWithLoneBacktick(t *testing.T) {
	const opening = "[Thinking]\n"
	const closer = "[/Thinking]\n"
	const answer = "Run `go test`."
	for _, body := range []string{"Check the ` character.\n\n", "Check the character.\n\n"} {
		assertDisplayItems(t, opening+body+closer+answer, []DisplayItem{
			{Type: "thinking", Prefix: opening, Text: body, Suffix: closer, Complete: true},
			{Type: "text", Text: answer, Complete: true},
		})
		assertDisplayItems(t, opening+body+answer, []DisplayItem{
			{Type: "thinking", Prefix: opening, Text: body + answer, Complete: false},
		})
	}
}

func TestParseDisplayThinkingOrdinaryCloser(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		prefix := "Earlier café" + newline
		opening := " \t[Thinking] \t" + newline
		closer := " \t[/Thinking] \t" + newline
		answer := "Final answer" + newline + "~~~text" + newline + "[/Thinking]" + newline + "~~~"
		assertDisplayItems(t, prefix+opening+closer+answer, []DisplayItem{
			{Type: "text", Text: prefix, Complete: true},
			{Type: "thinking", Prefix: opening, Suffix: closer, Complete: true},
			{Type: "text", Text: answer, Complete: true},
		})
	}
}

func TestParseDisplayToolCloserInsideCode(t *testing.T) {
	// Tool output may contain an unclosed fence; its boundary remains independent.
	raw := "[Tool shell done]\n~~~text\n[/Tool]\nFinal answer"
	assertDisplayItems(t, raw, []DisplayItem{
		{Type: "tool_result", Name: "shell", Status: "done", Prefix: "[Tool shell done]\n", Text: "~~~text\n", Suffix: "[/Tool]\n", Complete: true, Encoded: true},
		{Type: "text", Text: "Final answer", Complete: true},
	})
}

func assertDisplayItems(t *testing.T, raw string, want []DisplayItem) {
	t.Helper()
	got := ParseDisplay(raw)
	if len(got) != len(want) {
		t.Fatalf("got %d items, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("item %d: got %#v, want %#v", i, got[i], want[i])
		}
	}
	if text := DisplayText(got); text != raw {
		t.Errorf("round trip: got %q, want %q", text, raw)
	}
}
