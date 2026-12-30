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
var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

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

func TestFilePreviewNestedJSONLeavesKeepSeparator(t *testing.T) {
	// Empty-key object member must still render ": true"
	objRows := extractJSONValueRows(t, `{"":true}`)
	if len(objRows) != 1 || objRows[0] != ": true" {
		t.Fatalf("empty-key object row = %q, want %q", objRows, ": true")
	}

	// Array element must still render "0: 42"
	arrRows := extractJSONValueRows(t, "[42]")
	if len(arrRows) != 1 || arrRows[0] != "0: 42" {
		t.Fatalf("array element row = %q, want %q", arrRows, "[0]: 42")
	}
}
