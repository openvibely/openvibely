package agenttools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestLiteralAlternativesParity(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		fast    bool
	}{
		{"alpha|beta", true}, {"α|β|👍", true}, {"yes|y|yes", true},
		{"a|b|c|d|e|f|g|h", true}, {"a|b|c|d|e|f|g|h|i", false},
		{"", false}, {"single", false}, {"|alpha", false}, {"alpha|", false}, {"a||b", false},
		{"(?i)alpha|beta", false}, {"^alpha|beta$", false}, {`a\|b|c`, false}, {"[ab]|c", false},
		{"a|\ufffd", false}, {"a|b.*", false}, {"(?:a|b)", false},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			s := fileSearcher{re: regexp.MustCompile(tc.pattern), literals: literalAlternatives(tc.pattern)}
			if got := s.literals != nil; got != tc.fast {
				t.Fatalf("fast path = %t", got)
			}
			for _, line := range []string{"", "ab", "alpha", "BETA", " a|b", "β", "x👍", "y", "alpha\r", "\xff", "\x80beta", "\ufffd", "🐱"} {
				if got, want := s.match([]byte(line)), s.re.MatchString(line); got != want {
					t.Fatalf("line %q: got %t, want %t", line, got, want)
				}
			}
		})
	}
}

func TestAlternativeSearchFiles(t *testing.T) {
	root := t.TempDir()
	// Match across a buffer boundary and stage matches until the binary check finishes.
	long := strings.Repeat("x", 32*1024-2) + "beta"
	for name, body := range map[string]string{
		"a.go": long + "\nalpha and beta\n\xffalpha",
		"b.go": "alpha\n" + strings.Repeat("x", 50000) + "\x00" + strings.Repeat("y", 50000),
		"c.go": "beta private",
		"d.md": "alpha skipped",
		"e.go": "alpha\nbeta",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := WithFileReadAuthorization(t.Context(), func(_ context.Context, path string) bool { return filepath.Base(path) != "c.go" })
	run := func(p string) string {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"pattern": p, "include": "*.go"})
		got, err := Execute(ctx, root, "grep_search", args)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := run("alpha|beta")
	if want := run("(?:alpha|beta)"); got != want || strings.Count(got, "\n") != 5 || !strings.Contains(got, "e.go:2: beta") {
		t.Fatalf("got %q, want %q", got, want)
	}
	if _, err := Execute(ctx, root, "grep_search", json.RawMessage(`{"pattern":"alpha|beta","path":"missing"}`)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing root error = %v", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Execute(ctx, root, "grep_search", json.RawMessage(`{"pattern":"alpha|beta"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
}

func FuzzLiteralAlternatives(f *testing.F) {
	f.Add("text|symbol", []byte("example text"))
	f.Add("α|β", []byte("α\xff"))
	f.Add("bad|\ufffd", []byte{0xff})
	f.Fuzz(func(t *testing.T, p string, line []byte) {
		literals := literalAlternatives(p)
		if literals == nil {
			return
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return
		}
		s := fileSearcher{re: re, literals: literals}
		if got, want := s.match(line), re.Match(line); got != want {
			t.Fatalf("%q on %q: got %t, want %t", p, line, got, want)
		}
	})
}
