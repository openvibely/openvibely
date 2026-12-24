package components

import "testing"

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
