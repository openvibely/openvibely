package components

import (
	"strings"
	"testing"
)

func TestFileJSONPreviewSurrogates(t *testing.T) {
	for _, src := range []string{
		`{"label":"A\ud83d","other":"A�"}`,
		`"\uDE00"`,
		`"\ud83dx"`,
		`"\uD83D\u0041"`,
		`["\ud83d"]`,
		`{"\ud83d":1}`,
		`"\\\ud83d"`,
	} {
		if _, ok := fileJSONPreview(src); ok {
			t.Errorf("expected source fallback for %s", src)
		}
	}

	for _, tc := range []struct{ src, want string }{
		{`"\uD83D\ude00"`, `"😀"`},
		{`"\\ud83d"`, `"\\ud83d"`},
		{`"�"`, `"�"`},
		{`"\ufffd"`, `"�"`},
	} {
		node, ok := fileJSONPreview(tc.src)
		if !ok || node.Value != tc.want {
			t.Errorf("preview of %s = %q, %v; want %q, true", tc.src, node.Value, ok, tc.want)
		}
	}
}

func TestFileJSONPreviewDepth(t *testing.T) {
	for _, tc := range []struct{ open, close string }{
		{"[", "]"},
		{`{"child":`, "}"},
	} {
		wrap := func(content string) string {
			return strings.Repeat(tc.open, maxJSONPreviewDepth) + content + strings.Repeat(tc.close, maxJSONPreviewDepth)
		}
		if _, ok := fileJSONPreview(wrap("54")); !ok {
			t.Errorf("expected a tree at the depth limit for %q", tc.open)
		}
		if _, ok := fileJSONPreview(wrap(tc.open + "54" + tc.close)); ok {
			t.Errorf("expected source fallback beyond the depth limit for %q", tc.open)
		}
	}
}
