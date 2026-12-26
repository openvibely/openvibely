package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestScopedFilesRuntimeRejectsEscapesAndHonorsPermissions(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	if rt == nil {
		t.Fatal("expected runtime tools")
	}

	if err := os.WriteFile(filepath.Join(repo, "docs", "guide.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	readInput, _ := json.Marshal(map[string]string{"file_path": "guide.md"})
	out, handled, isErr, err := rt.Executor(context.Background(), "read_file", readInput)
	if err != nil || isErr || !handled || !strings.Contains(out, "hello") {
		t.Fatalf("read failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}

	writeInput, _ := json.Marshal(map[string]string{"file_path": "guide.md", "content": "updated"})
	_, handled, isErr, err = rt.Executor(context.Background(), "write_file", writeInput)
	if !handled || !isErr || err == nil {
		t.Fatalf("expected write permission error handled=%v isErr=%v err=%v", handled, isErr, err)
	}

	escapeInput, _ := json.Marshal(map[string]string{"file_path": "../outside.md"})
	_, handled, isErr, err = rt.Executor(context.Background(), "read_file", escapeInput)
	if !handled || !isErr || err == nil {
		t.Fatalf("expected escape error handled=%v isErr=%v err=%v", handled, isErr, err)
	}
}

func TestScopedFilesRuntimeWriteEditListDeleteAndExplicitScopes(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{
			{Directory: "docs", Permissions: []string{"read_write_delete"}},
			{Directory: "notes", Permissions: []string{"read"}},
		},
		SkipDefaultTools: true,
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	if rt == nil || !rt.SkipDefaultTools || rt.Metadata == nil {
		t.Fatalf("expected runtime with metadata and skip-default flag: %#v", rt)
	}
	if allowed, override := rt.Filter("write_file"); !allowed || !override {
		t.Fatalf("expected write_file to be exposed by filter")
	}
	if allowed, override := rt.Filter("send_message"); allowed || !override {
		t.Fatalf("expected unrelated tool to be filtered out")
	}

	out, handled, isErr, err := rt.Executor(context.Background(), "write_file", json.RawMessage(`{"file_path":"guide.md","content":"alpha beta alpha"}`))
	if err != nil || isErr || !handled || !strings.Contains(out, "Successfully wrote") {
		t.Fatalf("write failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	out, handled, isErr, err = rt.Executor(context.Background(), "edit_file", json.RawMessage(`{"file_path":"guide.md","old_string":"alpha","new_string":"gamma","replace_all":true}`))
	if err != nil || isErr || !handled || !strings.Contains(out, "Successfully edited") {
		t.Fatalf("edit failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	data, err := os.ReadFile(filepath.Join(repo, "docs", "guide.md"))
	if err != nil || string(data) != "gamma beta gamma" {
		t.Fatalf("edited content mismatch data=%q err=%v", string(data), err)
	}

	if err := os.WriteFile(filepath.Join(repo, "notes", "readonly.md"), []byte("note"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, handled, isErr, err = rt.Executor(context.Background(), "read_file", json.RawMessage(`{"file_path":"notes/readonly.md"}`))
	if err != nil || isErr || !handled || !strings.Contains(out, "note") {
		t.Fatalf("explicit read scope failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	_, handled, isErr, err = rt.Executor(context.Background(), "write_file", json.RawMessage(`{"file_path":"notes/readonly.md","content":"denied"}`))
	if !handled || !isErr || err == nil || !strings.Contains(err.Error(), "does not permit") {
		t.Fatalf("expected explicit read-only scope write denial handled=%v isErr=%v err=%v", handled, isErr, err)
	}

	out, handled, isErr, err = rt.Executor(context.Background(), "list_files", json.RawMessage(`{"path":".","recursive":true,"pattern":"*.md"}`))
	if err != nil || isErr || !handled || !strings.Contains(out, "guide.md") {
		t.Fatalf("list failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	out, handled, isErr, err = rt.Executor(context.Background(), "grep_search", json.RawMessage(`{"pattern":"gamma","include":"*.md"}`))
	if err != nil || isErr || !handled || !strings.Contains(out, "guide.md:1: gamma beta gamma") {
		t.Fatalf("grep failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}

	out, handled, isErr, err = rt.Executor(context.Background(), "grep_search", json.RawMessage(`{"pattern":"gamma","include":"*.md["}`))
	if !handled || !isErr || err == nil || !strings.Contains(err.Error(), "invalid include") || out != "" {
		t.Fatalf("invalid grep include handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}

	out, handled, isErr, err = rt.Executor(context.Background(), "delete_file", json.RawMessage(`{"file_path":"guide.md"}`))
	if err != nil || isErr || !handled || !strings.Contains(out, "Deleted guide.md") {
		t.Fatalf("delete failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "docs", "guide.md")); !os.IsNotExist(statErr) {
		t.Fatalf("deleted file still exists or unexpected stat error: %v", statErr)
	}

	session, ok := rt.Metadata.(*scopedFilesToolSession)
	if !ok {
		t.Fatalf("metadata type = %T", rt.Metadata)
	}
	for _, rel := range []string{"guide.md"} {
		if _, touched := session.touched[rel]; !touched {
			t.Fatalf("expected %s to be recorded as touched: %#v", rel, session.touched)
		}
	}
	out, handled, isErr, err = rt.Executor(context.Background(), "unknown", nil)
	if err != nil || !handled || !isErr || !strings.Contains(out, "not available") {
		t.Fatalf("unknown tool contract changed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
}

func TestScopedFilesRuntimeEditPreservesMemoryFileModeAndCleansTempFiles(t *testing.T) {
	repo := t.TempDir()
	memoryDir := filepath.Join(repo, ".openvibely", "memories")
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		t.Fatalf("create memory scope: %v", err)
	}
	path := filepath.Join(memoryDir, "topic.md")
	if err := os.WriteFile(path, []byte("before"), 0o600); err != nil {
		t.Fatalf("seed memory file: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("set memory file mode: %v", err)
	}

	_, rt, err := buildScopedFilesRuntimeTools(testOrgContext(t), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: ".openvibely/memories", Permissions: []string{"read_write"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	if _, _, _, err := rt.Executor(context.Background(), "read_file", json.RawMessage(`{"file_path":"topic.md"}`)); err != nil {
		t.Fatal(err)
	}
	out, handled, isErr, err := rt.Executor(context.Background(), "edit_file", json.RawMessage(`{"file_path":"topic.md","old_string":"before","new_string":"after"}`))
	if err != nil || isErr || !handled {
		t.Fatalf("edit failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "after" {
		t.Fatalf("edited memory file = %q, err=%v", data, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat edited memory file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o644 {
		t.Fatalf("edited memory file mode = %04o, want 0644", mode)
	}
	entries, err := os.ReadDir(memoryDir)
	if err != nil {
		t.Fatalf("read memory directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "topic.md" {
		t.Fatalf("unexpected memory directory entries after edit: %v", entries)
	}
}

func TestScopedFilesRuntimeReadFileCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	session := &scopedFilesToolSession{}
	out, handled, isErr, err := session.execute(ctx, "read_file", json.RawMessage(`{"file_path":"missing"}`))
	if out != "" || !handled || !isErr || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation before path resolution, got %q handled=%v isErr=%v err=%v", out, handled, isErr, err)
	}
}

func TestScopedFilesRuntimeReadFileRejectsDirectory(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(t.Context(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "docs", "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	_, handled, isErr, err := rt.Executor(t.Context(), "read_file", json.RawMessage(`{"file_path":"folder"}`))
	if !handled || !isErr || err == nil || !strings.Contains(err.Error(), "Only regular files") {
		t.Fatalf("expected regular file check, got handled=%v isErr=%v err=%v", handled, isErr, err)
	}
}

func TestScopedFilesRuntimeReadFileUsesCompactLinePrefixes(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "lines.txt"), []byte("  first\nsecond\nthird\nfourth\nfifth\nsixth\nseventh\neighth\nninth\nlast\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, handled, isErr, err := rt.Executor(context.Background(), "read_file", json.RawMessage(`{"file_path":"lines.txt","limit":10}`))
	if err != nil || isErr || !handled {
		t.Fatalf("read failed handled=%v isErr=%v err=%v", handled, isErr, err)
	}
	if !strings.HasPrefix(out, "1\t  first\n") || !strings.Contains(out, "10\tlast\n") {
		t.Fatalf("compact single/double-digit line prefixes or source indentation lost: %q", out)
	}
	if strings.Contains(out, "     1\t") || strings.Contains(out, "    10\t") {
		t.Fatalf("read output retains fixed-width line-number padding: %q", out)
	}

	if err := os.WriteFile(filepath.Join(repo, "docs", "wide.txt"), []byte(strings.Repeat("\n", 99999)+"  wide\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, handled, isErr, err = rt.Executor(context.Background(), "read_file", json.RawMessage(`{"file_path":"wide.txt","offset":99999,"limit":1}`))
	if err != nil || isErr || !handled {
		t.Fatalf("wide read failed handled=%v isErr=%v err=%v", handled, isErr, err)
	}
	if !strings.HasPrefix(out, "100000\t  wide\n") {
		t.Fatalf("wide line prefix or source indentation changed: %q", out)
	}
}

func TestScopedFilesRuntimeNestedExplicitScopeRoutesWriteAndRead(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "docs", "configs", "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "configs", "secrets", "token.md"), []byte("wrong-scope"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{
			{Directory: "docs", Permissions: []string{"read_write"}},
			{Directory: "configs/secrets", Permissions: []string{"read_write"}},
		},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}

	writeInput, _ := json.Marshal(map[string]string{"file_path": "configs/secrets/token.md", "content": "nested-secret"})
	out, handled, isErr, err := rt.Executor(context.Background(), "write_file", writeInput)
	if err != nil || isErr || !handled {
		t.Fatalf("write failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	if !strings.Contains(out, "to token.md") {
		t.Fatalf("write reported path outside nested scope root: %q", out)
	}
	data, err := os.ReadFile(filepath.Join(repo, "configs", "secrets", "token.md"))
	if err != nil {
		t.Fatalf("read nested target: %v", err)
	}
	if string(data) != "nested-secret" {
		t.Fatalf("nested scope target content = %q", data)
	}
	data, err = os.ReadFile(filepath.Join(repo, "docs", "configs", "secrets", "token.md"))
	if err != nil {
		t.Fatalf("read fallback target: %v", err)
	}
	if string(data) != "wrong-scope" {
		t.Fatalf("write routed through fallback docs scope, content = %q", data)
	}

	if err := os.WriteFile(filepath.Join(repo, "configs", "secrets", "token.md"), []byte("authoritative"), 0o644); err != nil {
		t.Fatal(err)
	}
	readInput, _ := json.Marshal(map[string]string{"file_path": "configs/secrets/token.md"})
	out, handled, isErr, err = rt.Executor(context.Background(), "read_file", readInput)
	if err != nil || isErr || !handled {
		t.Fatalf("read failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	if !strings.Contains(out, "authoritative") || strings.Contains(out, "wrong-scope") {
		t.Fatalf("read did not use nested scope root: %q", out)
	}
}

func TestScopedFilesRuntimeNestedExplicitScopeRoutesEditFile(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "docs", "configs", "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "configs", "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "configs", "secrets", "name.txt"), []byte("wrong old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "configs", "secrets", "name.txt"), []byte("right old"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{
			{Directory: "docs", Permissions: []string{"read_write"}},
			{Directory: "configs/secrets", Permissions: []string{"read_write"}},
		},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}

	editInput, _ := json.Marshal(map[string]any{"file_path": "configs/secrets/name.txt", "old_string": "right old", "new_string": "right new"})
	out, handled, isErr, err := rt.Executor(context.Background(), "edit_file", editInput)
	if err != nil || isErr || !handled {
		t.Fatalf("edit failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	if !strings.Contains(out, "name.txt") || strings.Contains(out, "configs/secrets/name.txt") {
		t.Fatalf("edit reported path outside nested scope root: %q", out)
	}
	data, err := os.ReadFile(filepath.Join(repo, "configs", "secrets", "name.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "right new" {
		t.Fatalf("nested file content = %q", data)
	}
	data, err = os.ReadFile(filepath.Join(repo, "docs", "configs", "secrets", "name.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "wrong old" {
		t.Fatalf("fallback file was edited: %q", data)
	}
}

func TestScopedFilesRuntimeParentAndChildScopesUseLongestExplicitPrefix(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{
			{Directory: "configs", Permissions: []string{"read"}},
			{Directory: "configs/secrets", Permissions: []string{"read_write"}},
		},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}

	writeInput, _ := json.Marshal(map[string]string{"file_path": "configs/secrets/token.md", "content": "nested"})
	out, handled, isErr, err := rt.Executor(context.Background(), "write_file", writeInput)
	if err != nil || isErr || !handled {
		t.Fatalf("write should choose nested scope over read-only parent handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	if !strings.Contains(out, "to token.md") {
		t.Fatalf("write reported parent-relative path instead of nested-relative path: %q", out)
	}
	data, err := os.ReadFile(filepath.Join(repo, "configs", "secrets", "token.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "nested" {
		t.Fatalf("nested file content = %q", data)
	}
}

func TestScopedFilesRuntimeExplicitNestedScopePermissionDeniedUsesSelectedScope(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{
			{Directory: "configs", Permissions: []string{"read_write"}},
			{Directory: "configs/secrets", Permissions: []string{"read"}},
		},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}

	writeInput, _ := json.Marshal(map[string]string{"file_path": "configs/secrets/token.md", "content": "blocked"})
	_, handled, isErr, err := rt.Executor(context.Background(), "write_file", writeInput)
	if !handled || !isErr || err == nil {
		t.Fatalf("expected selected nested scope write permission error handled=%v isErr=%v err=%v", handled, isErr, err)
	}
	if !strings.Contains(err.Error(), "configs/secrets") {
		t.Fatalf("permission error did not name nested scope: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "configs", "secrets", "token.md")); !os.IsNotExist(statErr) {
		t.Fatalf("write should not create file through writable parent, stat err=%v", statErr)
	}
}

func TestScopedFilesRuntimeUnprefixedPathUsesFirstPermittedScope(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{
			{Directory: "docs", Permissions: []string{"read_write"}},
			{Directory: "configs/secrets", Permissions: []string{"read_write"}},
		},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}

	writeInput, _ := json.Marshal(map[string]string{"file_path": "note.md", "content": "fallback"})
	_, handled, isErr, err := rt.Executor(context.Background(), "write_file", writeInput)
	if err != nil || isErr || !handled {
		t.Fatalf("fallback write failed handled=%v isErr=%v err=%v", handled, isErr, err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "docs", "note.md"))
	if err != nil {
		t.Fatalf("read first scope target: %v", err)
	}
	if string(data) != "fallback" {
		t.Fatalf("first scope target content = %q", data)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "configs", "secrets", "note.md")); !os.IsNotExist(statErr) {
		t.Fatalf("fallback should not use later nested scope, stat err=%v", statErr)
	}
}

func TestScopedFilesRuntimeExplicitNestedScopeRejectsSymlinkEscape(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "configs/secrets", Permissions: []string{"read_write"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "configs", "secrets", "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	writeInput, _ := json.Marshal(map[string]string{"file_path": "configs/secrets/link/token.md", "content": "escaped"})
	_, handled, isErr, err := rt.Executor(context.Background(), "write_file", writeInput)
	if !handled || !isErr || err == nil {
		t.Fatalf("expected symlink escape error handled=%v isErr=%v err=%v", handled, isErr, err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "token.md")); !os.IsNotExist(statErr) {
		t.Fatalf("write escaped through symlink, stat err=%v", statErr)
	}
}

func TestScopedFilesRuntimeRejectsAbsoluteConfiguredDirectory(t *testing.T) {
	_, _, err := buildScopedFilesRuntimeTools(context.Background(), "p1", t.TempDir(), models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: filepath.Join(string(filepath.Separator), "tmp"), Permissions: []string{"read"}}},
	})
	if err == nil {
		t.Fatal("expected absolute directory to be rejected")
	}
}

func TestScopedFilesRuntimeGrepSkipsSymlinkEscapes(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("top-secret-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "docs", Permissions: []string{"read"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(repo, "docs", "secret.md")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	grepInput, _ := json.Marshal(map[string]string{"pattern": "top-secret-token"})
	out, handled, isErr, err := rt.Executor(context.Background(), "grep_search", grepInput)
	if err != nil || isErr || !handled {
		t.Fatalf("grep failed handled=%v isErr=%v err=%v out=%q", handled, isErr, err, out)
	}
	if strings.Contains(out, "top-secret-token") || strings.Contains(out, "secret.md") {
		t.Fatalf("grep leaked symlink target: %q", out)
	}
}

func TestScopedFilesRuntimeManagedMemoryStillRedactsSecretLikeContent(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(testOrgContext(t), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: ".openvibely/memories", Permissions: []string{"read_write"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	const secret = "api_key=abcdefghijklmnop"
	path := filepath.Join(repo, ".openvibely", "memories", "topic.md")
	if _, _, _, err := rt.Executor(context.Background(), "write_file", json.RawMessage(`{"file_path":"topic.md","content":"`+secret+`\nname=demo\n"}`)); err != nil {
		t.Fatalf("write_file: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "abcdefghijklmnop") || !strings.Contains(string(data), "[REDACTED]") {
		t.Fatalf("managed memory write was not redacted: got %q, err=%v", data, err)
	}
}

func TestScopedFilesRuntimeOrdinaryScopePreservesSecretLikeContent(t *testing.T) {
	repo := t.TempDir()
	_, rt, err := buildScopedFilesRuntimeTools(context.Background(), "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "config", Permissions: []string{"read_write"}}},
	})
	if err != nil {
		t.Fatalf("build scoped runtime: %v", err)
	}
	const secret = "api_key=abcdefghijklmnop"
	path := filepath.Join(repo, "config", "app.env")
	if _, _, _, err := rt.Executor(context.Background(), "write_file", json.RawMessage(`{"file_path":"app.env","content":"`+secret+`\nname=demo\n"}`)); err != nil {
		t.Fatalf("write_file: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != secret+"\nname=demo\n" {
		t.Fatalf("write_file altered secret-looking content: got %q, err=%v", data, err)
	}
	if _, _, _, err := rt.Executor(context.Background(), "edit_file", json.RawMessage(`{"file_path":"app.env","old_string":"name=demo","new_string":"name=prod"}`)); err != nil {
		t.Fatalf("edit_file: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != secret+"\nname=prod\n" {
		t.Fatalf("edit_file altered unrelated secret-looking content: got %q, err=%v", data, err)
	}
}

func TestScopedFilesRuntimeManagedMemoryDirectoryAliasRedacts(t *testing.T) {
	repo := t.TempDir()
	store := filepath.Join(repo, ".openvibely", "memories")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store, filepath.Join(repo, "notes")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	ctx := testOrgContext(t)
	_, rt, err := buildScopedFilesRuntimeTools(ctx, "p1", repo, models.AgentToolConfig{
		ScopedFiles: []models.ScopedFilesConfig{{Directory: "notes", Permissions: []string{"read_write"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(tool, input, want string) {
		t.Helper()
		if _, _, _, err := rt.Executor(ctx, tool, json.RawMessage(input)); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		data, err := os.ReadFile(filepath.Join(store, "nested", "topic.md"))
		if err != nil || string(data) != want {
			t.Fatalf("%s: got %q, want %q, err=%v", tool, data, want, err)
		}
	}
	check("write_file", `{"file_path":"nested/topic.md","content":"api_key=abcdefghijklmnop\nname=demo"}`, "[REDACTED]\nname=demo")
	check("edit_file", `{"file_path":"nested/topic.md","old_string":"name=demo","new_string":"api_key=ponmlkjihgfedcba"}`, "[REDACTED]\n[REDACTED]")
}
