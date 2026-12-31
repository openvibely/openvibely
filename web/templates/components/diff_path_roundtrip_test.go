package components

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/gitdiff"
)

func TestParseDiffOutput_CapturedPathsPreserveWhitespace(t *testing.T) {
	for _, name := range []string{" leading.txt", "trailing.txt ", "tab\tfile.txt\t", "résumé.txt"} {
		for kind, content := range map[string]string{"text": "content\n", "empty": "", "binary": "\x00data"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				dir := t.TempDir()
				runGit := func(args ...string) {
					t.Helper()
					cmd := exec.Command("git", args...)
					cmd.Dir = dir
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
				}
				runGit("init", "-q")
				runGit("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "initial")
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
					t.Fatal(err)
				}
				check := func() {
					t.Helper()
					files := ParseDiffOutput(gitdiff.Capture(dir))
					if len(files) != 1 {
						t.Fatalf("got %d files, want 1", len(files))
					}
					if files[0].Path != name {
						t.Errorf("path = %q, want %q", files[0].Path, name)
					}
				}
				check() // Synthetic untracked diff.
				runGit("add", "--", name)
				check() // Native Git headers can include a tab delimiter.
			})
		}
	}
}

func TestParseDiffOutput_MnemonicPrefixRoundtripRendersStandardPath(t *testing.T) {
	checkCapturedDiffRoundtrip(t, "diff.mnemonicPrefix", "true")
}

func TestParseDiffOutput_ForcedColorRoundtripRendersStandardPath(t *testing.T) {
	checkCapturedDiffRoundtrip(t, "color.diff", "always")
}

func checkCapturedDiffRoundtrip(t *testing.T, key, value string) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", key, value)
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "file.txt"), []byte("old\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "--", "src/file.txt")
	runGit("-c", "commit.gpgsign=false", "commit", "-qm", "initial")
	if err := os.WriteFile(filepath.Join(dir, "src", "file.txt"), []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}

	diff := gitdiff.Capture(dir)
	out, err := exec.Command("git", "-C", dir, "config", "--local", "--get", key).Output()
	if err != nil || strings.TrimSpace(string(out)) != value {
		t.Errorf("expected %s to remain %q, got %q, err %v", key, value, out, err)
	}
	files := ParseDiffOutput(diff)
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1; diff %q", len(files), diff)
	}
	if files[0].Path != "src/file.txt" || files[0].OldPath != "src/file.txt" {
		t.Errorf("paths = (%q, %q), want (src/file.txt, src/file.txt)", files[0].OldPath, files[0].Path)
	}
	if files[0].Status != "modified" || len(files[0].Hunks) != 1 {
		t.Fatalf("expected one modified file with one hunk, got %+v", files[0])
	}
	lines := files[0].Hunks[0].Lines
	if len(lines) != 2 || lines[0].Type != "del" || lines[0].Content != "old" || lines[1].Type != "add" || lines[1].Content != "new" {
		t.Fatalf("expected -old and +new, got %+v", lines)
	}

	for _, view := range []string{"inline", "split"} {
		var buf bytes.Buffer
		if err := DiffChunk(files, 0, view, "task", nil, 0, "").Render(context.Background(), &buf); err != nil {
			t.Fatalf("render %s: %v", view, err)
		}
		html := buf.String()
		if !strings.Contains(html, ">src/file.txt<") {
			t.Errorf("%s heading missing src/file.txt", view)
		}
		if !strings.Contains(html, ">old<") || !strings.Contains(html, ">new<") {
			t.Errorf("%s missing changed lines", view)
		}
		if !strings.Contains(html, `data-copy-path="src/file.txt"`) {
			t.Errorf("%s data-copy-path missing src/file.txt", view)
		}
		if strings.Contains(html, "w/src/file.txt") || strings.Contains(html, "c/src/file.txt") {
			t.Errorf("%s render contains mnemonic prefix", view)
		}
	}
}
