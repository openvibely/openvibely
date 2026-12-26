package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreateGitHubTreeMixedContent(t *testing.T) {
	changes := []githubBranchChange{
		{Path: "main.go", Mode: "100644", Content: []byte("Ω🙂\r\n\"\t<>&\u2028")},
		{Path: "a.sh", Mode: "100755", Content: []byte("#!/bin/sh\n")},
		{Path: "empty", Mode: "100644"},
		{Path: "bin", Mode: "100644", Content: []byte{0xff}},
		{Path: "nul", Mode: "100644", Content: []byte{'a', 0, 'b'}},
		{Path: "link", Mode: "120000", Content: []byte("main.go")},
		{Path: "big", Mode: "100644", Content: []byte(strings.Repeat("a", githubTreeInlineFileBytes+1))},
		{Path: "removed", Mode: "100644", Delete: true},
	}
	var calls atomic.Int32
	tree := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/git/blobs") {
			calls.Add(1)
			content := decodeBlobContent(t, b)
			for _, c := range changes[3:7] {
				if content == string(c.Content) {
					io.WriteString(w, `{"sha":"`+c.Path+`"}`)
					return
				}
			}
			t.Errorf("unexpected blob (%d bytes)", len(content))
			w.WriteHeader(400)
			return
		}
		tree <- b
		io.WriteString(w, `{"sha":"tree"}`)
	}))
	defer server.Close()
	svc := newTreeTestGitHubService(server.URL)
	sha, err := svc.createGitHubTree(t.Context(), "token", &GitHubRepoRef{Owner: "o", Name: "r"}, "base", changes)
	require.NoError(t, err)
	require.Equal(t, "tree", sha)
	require.EqualValues(t, 4, calls.Load())
	entries := decodeTreePayload(t, <-tree)
	require.Len(t, entries, len(changes))
	for i, c := range changes {
		entry := entries[i]
		require.Equal(t, c.Path, entry["path"])
		require.Equal(t, c.Mode, entry["mode"])
		switch {
		case c.Delete:
			require.Contains(t, entry, "sha")
			require.Nil(t, entry["sha"])
			require.NotContains(t, entry, "content")
		case i < 3:
			require.Equal(t, string(c.Content), entry["content"])
			require.NotContains(t, entry, "sha")
		default:
			require.Equal(t, c.Path, entry["sha"])
			require.NotContains(t, entry, "content")
		}
	}
}

func TestInlineTreeContentChargesEncodedBytes(t *testing.T) {
	c := githubBranchChange{Mode: "100644", Content: []byte("<&")}
	_, cost := inlineTreeContent(c, 13)
	require.Zero(t, cost)
	text, cost := inlineTreeContent(c, 14)
	require.Equal(t, "<&", text)
	require.Equal(t, 14, cost)
}

func TestCreateGitHubTreeRetriesOnlyExplicitSizeRejection(t *testing.T) {
	for _, mode := range []string{"413", "dropped", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			var trees, blobs atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/git/blobs") {
					blobs.Add(1)
					io.WriteString(w, `{"sha":"blob"}`)
					return
				}
				if trees.Add(1) == 1 {
					if !strings.Contains(string(b), `"content":"hello"`) {
						t.Error("expected inline text")
					}
					switch mode {
					case "413":
						w.WriteHeader(http.StatusRequestEntityTooLarge)
					case "dropped":
						panic(http.ErrAbortHandler)
					case "forbidden":
						w.WriteHeader(http.StatusForbidden)
					}
					return
				}
				if strings.Contains(string(b), `"content"`) || strings.Count(string(b), `"sha":"blob"`) != 2 {
					t.Errorf("unexpected fallback payload %s", b)
				}
				io.WriteString(w, `{"sha":"tree"}`)
			}))
			defer server.Close()
			svc := newTreeTestGitHubService(server.URL)
			sha, err := svc.createGitHubTree(t.Context(), "token", &GitHubRepoRef{Owner: "o", Name: "r"}, "base", []githubBranchChange{
				{Path: "text", Mode: "100644", Content: []byte("hello")},
				{Path: "binary", Mode: "100644", Content: []byte{0xff}},
			})
			if mode == "413" {
				require.NoError(t, err)
				require.Equal(t, "tree", sha)
				require.EqualValues(t, 2, blobs.Load())
				require.EqualValues(t, 2, trees.Load())
			} else {
				require.Error(t, err)
				require.Empty(t, sha)
				require.EqualValues(t, 1, blobs.Load())
				require.EqualValues(t, 1, trees.Load())
			}
		})
	}
}
