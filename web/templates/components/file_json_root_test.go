package components

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

var fileJSONValueRe = regexp.MustCompile(`<div class="file-json-value">(.*?)</div>`)
var fileJSONSummaryRe = regexp.MustCompile(`<summary>(.*?)</summary>`)
var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// collapseHTMLWhitespace approximates summary innerText, which folds HTML whitespace.
func collapseHTMLWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func extractJSONSummaries(t *testing.T, raw string) []string {
	t.Helper()
	var buf bytes.Buffer
	if err := FilePreview("keys.json", "json", raw, "/files/keys.json").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render FilePreview: %v", err)
	}
	matches := fileJSONSummaryRe.FindAllStringSubmatch(buf.String(), -1)
	summaries := make([]string, 0, len(matches))
	for _, m := range matches {
		summaries = append(summaries, htmlTagRe.ReplaceAllString(m[1], ""))
	}
	return summaries
}

func extractJSONValueRows(t *testing.T, raw string) []string {
	t.Helper()
	var buf bytes.Buffer
	if err := FilePreview("flag.json", "json", raw, "/files/flag.json").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render FilePreview: %v", err)
	}
	matches := fileJSONValueRe.FindAllStringSubmatch(buf.String(), -1)
	rows := make([]string, 0, len(matches))
	for _, m := range matches {
		rows = append(rows, htmlTagRe.ReplaceAllString(m[1], ""))
	}
	return rows
}

func TestFilePreviewStandaloneJSONValuesHaveNoLeadingColon(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "true", raw: "true", want: "true"},
		{name: "false", raw: "false", want: "false"},
		{name: "null", raw: "null", want: "null"},
		{name: "string", raw: `"ready"`, want: `&#34;ready&#34;`},
		{name: "large_integer", raw: "12345678901234567890", want: "12345678901234567890"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := extractJSONValueRows(t, tc.raw)
			if len(rows) != 1 {
				t.Fatalf("got %d rows %q, want 1", len(rows), rows)
			}
			if rows[0] != tc.want {
				t.Fatalf("row = %q, want %q", rows[0], tc.want)
			}
			// Unescape HTML quotes and verify the displayed row parses as valid JSON.
			unescaped := strings.ReplaceAll(rows[0], "&#34;", `"`)
			dec := json.NewDecoder(strings.NewReader(unescaped))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err != nil {
				t.Fatalf("displayed row %q is not valid JSON: %v", unescaped, err)
			}
		})
	}
}

func TestFilePreviewJSONObjectKeyHeadingsDifferByTrailingSpace(t *testing.T) {
	raw := `{"prod":{"enabled":true},"prod ":{"enabled":false}}`
	summaries := extractJSONSummaries(t, raw)
	if len(summaries) < 2 {
		t.Fatalf("got %d summaries %q, want at least 2", len(summaries), summaries)
	}
	// Only check direct children of the root object.
	childSummaries := summaries[len(summaries)-2:]
	if collapseHTMLWhitespace(childSummaries[0]) == collapseHTMLWhitespace(childSummaries[1]) {
		t.Fatalf("child headings collapse to identical visible text: %q and %q", childSummaries[0], childSummaries[1])
	}
	if childSummaries[0] == childSummaries[1] {
		t.Fatalf("child headings are identical: %q", childSummaries[0])
	}
}

func TestFilePreviewNestedJSONLeavesKeepSeparator(t *testing.T) {
	// Empty-key object member renders a JSON-quoted empty key before the value.
	objRows := extractJSONValueRows(t, `{"":true}`)
	if len(objRows) != 1 || objRows[0] != "&#34;&#34;: true" {
		t.Fatalf("empty-key object row = %q, want %q", objRows, "&#34;&#34;: true")
	}

	// Array element must still render "0: 42"
	arrRows := extractJSONValueRows(t, "[42]")
	if len(arrRows) != 1 || arrRows[0] != "0: 42" {
		t.Fatalf("array element row = %q, want %q", arrRows, "[0]: 42")
	}
}
