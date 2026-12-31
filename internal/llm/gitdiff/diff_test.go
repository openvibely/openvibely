package gitdiff

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCaptureGitDiff_NonGitDir(t *testing.T) {

	tmpDir := t.TempDir()
	result := Capture(tmpDir)
	if result != "" {
		t.Errorf("expected empty diff for non-git dir, got %q", result)
	}
}

func TestCaptureGitDiff_GitRepoWithChanges(t *testing.T) {
	tmpDir := t.TempDir()

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpDir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	runGit("init")

	if err := os.WriteFile(filepath.Join(tmpDir, "hello.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.go")
	runGit("commit", "-m", "initial")

	result := Capture(tmpDir)

	if strings.Contains(result, "diff --git") {
		t.Errorf("expected no diff before changes, got %q", result)
	}

	if err := os.WriteFile(filepath.Join(tmpDir, "hello.go"), []byte("package main\n\nimport \"fmt\"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	result = Capture(tmpDir)
	if !strings.Contains(result, "diff --git") {
		t.Errorf("expected diff after changes, got %q", result)
	}
	if !strings.Contains(result, "+import \"fmt\"") {
		t.Errorf("expected diff to contain added import, got %q", result)
	}
}

func TestCaptureGitDiff_ForcedColorBeforeFirstCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("old\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"config", "color.diff", "always"}, {"add", "file.txt"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	// Escape sequences in the file itself are part of the patch.
	const content = "\x1b[31mnew\x1b[0m\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	diff := Capture(dir)
	if !strings.HasPrefix(diff, "diff --git a/file.txt b/file.txt\n") || !strings.Contains(diff, "\n-old\n+"+content) {
		t.Errorf("expected plain patch headers and literal escapes in content, got %q", diff)
	}
}

func TestCaptureGitDiff_MnemonicPrefixUsesStandardHeaders(t *testing.T) {
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	write := func(t *testing.T, dir, rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// newRepo creates a repo with the given git config, committed src/file.txt
	// ("old"), and a committed w/src/file.txt and b/file.txt when requested.
	newRepo := func(t *testing.T, config ...string) string {
		t.Helper()
		dir := t.TempDir()
		runGit(t, dir, "init", "-q")
		for i := 0; i+1 < len(config); i += 2 {
			runGit(t, dir, "config", config[i], config[i+1])
		}
		write(t, dir, "src/file.txt", "old\n")
		write(t, dir, "w/src/file.txt", "old\n")
		write(t, dir, "b/file.txt", "old\n")
		write(t, dir, "bin.dat", "\x00old")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "-c", "commit.gpgsign=false", "commit", "-qm", "initial")
		return dir
	}

	t.Run("mnemonicPrefix unstaged", func(t *testing.T) {
		dir := newRepo(t, "diff.mnemonicPrefix", "true")
		write(t, dir, "src/file.txt", "new\n")
		result := Capture(dir)
		if !strings.Contains(result, "diff --git a/src/file.txt b/src/file.txt\n") {
			t.Errorf("expected standard a/ and b/ headers with mnemonicPrefix enabled, got %q", result)
		}
		if !strings.Contains(result, "\n--- a/src/file.txt\n+++ b/src/file.txt\n") {
			t.Errorf("expected standard ---/+++ headers, got %q", result)
		}
		assertNoMnemonic(t, result)
	})

	t.Run("mnemonicPrefix staged", func(t *testing.T) {
		dir := newRepo(t, "diff.mnemonicPrefix", "true")
		write(t, dir, "src/file.txt", "new\n")
		runGit(t, dir, "add", "src/file.txt")
		result := Capture(dir)
		if !strings.Contains(result, "diff --git a/src/file.txt b/src/file.txt\n") {
			t.Errorf("expected standard headers for staged change, got %q", result)
		}
		if !strings.Contains(result, "\n--- a/src/file.txt\n+++ b/src/file.txt\n") {
			t.Errorf("expected standard ---/+++ headers for staged change, got %q", result)
		}
		assertNoMnemonic(t, result)
	})

	t.Run("mnemonicPrefix genuine w folder", func(t *testing.T) {
		dir := newRepo(t, "diff.mnemonicPrefix", "true")
		write(t, dir, "w/src/file.txt", "new\n")
		result := Capture(dir)
		if !strings.Contains(result, "diff --git a/w/src/file.txt b/w/src/file.txt\n") {
			t.Errorf("expected genuine w/ folder kept under standard headers, got %q", result)
		}
		if strings.Contains(result, "diff --git a/src/file.txt") {
			t.Errorf("unmodified src/file.txt should not appear, got %q", result)
		}
	})

	t.Run("mnemonicPrefix binary", func(t *testing.T) {
		dir := newRepo(t, "diff.mnemonicPrefix", "true")
		write(t, dir, "bin.dat", "\x00new")
		result := Capture(dir)
		if !strings.Contains(result, "diff --git a/bin.dat b/bin.dat\n") {
			t.Errorf("expected standard headers for binary change, got %q", result)
		}
		if !strings.Contains(result, "Binary files a/bin.dat and b/bin.dat differ") {
			t.Errorf("expected standard binary line, got %q", result)
		}
		assertNoMnemonic(t, result)
	})

	t.Run("mnemonicPrefix untracked", func(t *testing.T) {
		dir := newRepo(t, "diff.mnemonicPrefix", "true")
		write(t, dir, "new.txt", "hello\n")
		result := Capture(dir)
		if !strings.Contains(result, "diff --git a/new.txt b/new.txt\n") {
			t.Errorf("expected standard headers for untracked file, got %q", result)
		}
		assertNoMnemonic(t, result)
	})

	t.Run("noPrefix with real b folder", func(t *testing.T) {
		dir := newRepo(t, "diff.noPrefix", "true")
		write(t, dir, "b/file.txt", "new\n")
		result := Capture(dir)
		if !strings.Contains(result, "diff --git a/b/file.txt b/b/file.txt\n") {
			t.Errorf("expected standard headers with diff.noPrefix=true, got %q", result)
		}
		if !strings.Contains(result, "\n--- a/b/file.txt\n+++ b/b/file.txt\n") {
			t.Errorf("expected standard ---/+++ headers with diff.noPrefix=true, got %q", result)
		}
		out, err := exec.Command("git", "-C", dir, "config", "--get", "diff.noPrefix").Output()
		if err != nil || strings.TrimSpace(string(out)) != "true" {
			t.Errorf("Capture changed git config; diff.noPrefix = %q, err %v", out, err)
		}
	})
}

func assertNoMnemonic(t *testing.T, result string) {
	t.Helper()
	for _, bad := range []string{"diff --git c/", "diff --git w/", "diff --git i/", "diff --git o/", "--- c/", "--- w/", "+++ w/", "+++ c/"} {
		if strings.Contains(result, bad) {
			t.Errorf("expected no mnemonic prefixes (%q) in diff, got %q", bad, result)
		}
	}
}

func TestCaptureGitDiff_EmptyDir(t *testing.T) {
	result := Capture("")
	if result != "" {
		t.Errorf("expected empty result for empty workDir, got %q", result)
	}
}

func TestCaptureGitDiff_UntrackedFiles(t *testing.T) {
	tmpDir := t.TempDir()

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpDir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(tmpDir, "initial.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "initial.go")
	runGit("commit", "-m", "initial")

	if err := os.WriteFile(filepath.Join(tmpDir, "newfile.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	result := Capture(tmpDir)
	if !strings.Contains(result, "newfile.go") {
		t.Errorf("expected untracked file in output, got %q", result)
	}

	if !strings.Contains(result, "diff --git a/newfile.go b/newfile.go") {
		t.Errorf("expected proper diff header for untracked file, got %q", result)
	}
	if !strings.Contains(result, "+++ b/newfile.go") {
		t.Errorf("expected +++ header for untracked file, got %q", result)
	}
	if !strings.Contains(result, "--- /dev/null") {
		t.Errorf("expected --- /dev/null for new file, got %q", result)
	}
	if !strings.Contains(result, "+package main") {
		t.Errorf("expected file content as additions, got %q", result)
	}
}

func TestCaptureGitDiff_UntrackedFilesParseable(t *testing.T) {

	tmpDir := t.TempDir()

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpDir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(tmpDir, "initial.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "initial.go")
	runGit("commit", "-m", "initial")

	if err := os.WriteFile(filepath.Join(tmpDir, "newfile.txt"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmpDir, "docs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "docs", "test.txt"), []byte("doc content\nline 2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(tmpDir, "initial.go"), []byte("package main\n\nfunc init() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	result := Capture(tmpDir)

	if !strings.Contains(result, "initial.go") {
		t.Errorf("expected modified file in diff output")
	}

	if !strings.Contains(result, "diff --git a/newfile.txt b/newfile.txt") {
		t.Errorf("expected diff header for newfile.txt, got:\n%s", result)
	}
	if !strings.Contains(result, "diff --git a/docs/test.txt b/docs/test.txt") {
		t.Errorf("expected diff header for docs/test.txt, got:\n%s", result)
	}

	if !strings.Contains(result, "+hello world") {
		t.Errorf("expected newfile.txt content as additions")
	}
	if !strings.Contains(result, "+doc content") {
		t.Errorf("expected docs/test.txt content as additions")
	}
}

func TestCaptureGitDiff_UntrackedFilesWithSpecialNames(t *testing.T) {
	tmpDir := t.TempDir()

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpDir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	runGit("init")
	runGit("config", "core.quotePath", "true")
	runGit("commit", "--allow-empty", "-m", "initial")

	for _, name := range []string{"résumé.txt", " leading.txt", "trailing.txt ", "tab\tfile.txt"} {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte("AUDIT_CONTENT\n"), 0644); err != nil {
			t.Fatal(err)
		}
		result := Capture(tmpDir)
		if !strings.Contains(result, "+AUDIT_CONTENT") {
			t.Errorf("expected content of untracked file %q in diff, got %q", name, result)
		}
		if strings.Contains(name, "\t") {
			want := `diff --git "a/tab\tfile.txt" "b/tab\tfile.txt"`
			if !strings.Contains(result, want) {
				t.Errorf("expected escaped header %q in diff, got %q", want, result)
			}
		}
		if err := os.Remove(filepath.Join(tmpDir, name)); err != nil {
			t.Fatal(err)
		}
	}
}
