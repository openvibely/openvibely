//go:build darwin || linux

package agentskills

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSkillReadsRejectPipes(t *testing.T) {
	for _, kind := range []string{"main", "support", "preference", "index"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			main := writeSkill(t, root, "demo", "instructions")
			catalog, err := BuildCatalogContext(t.Context(), "test", root, "")
			if err != nil {
				t.Fatal(err)
			}
			path := main
			input := `{"handle":"demo"}`
			switch kind {
			case "support":
				path = filepath.Join(filepath.Dir(main), "references", "note")
				input = `{"handle":"demo","file_path":"references/note"}`
			case "preference":
				path = filepath.Join(root, SkillsDir, ".preferences", "demo.enabled")
			case "index":
				path = SkillsIndexPath(root)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if kind != "index" {
					out, _, failed, err := SelectedSkillRuntimeTools(catalog).Executor(t.Context(), "skill_view", []byte(input))
					if err != nil || !failed || !strings.Contains(out, "named pipe") {
						t.Errorf("skill_view = %q, %v", out, err)
					}
				}
				fresh, err := BuildCatalogContext(t.Context(), "test", root, "")
				if kind == "index" {
					if err == nil || !strings.Contains(err.Error(), "named pipe") {
						t.Errorf("catalog error = %v", err)
					}
					out, _, failed, err := SkillRuntimeTools(catalog, root, "", nil).Executor(t.Context(), "skills_list", nil)
					if err != nil || !failed || !strings.Contains(out, "named pipe") {
						t.Errorf("skills_list = %q, %v", out, err)
					}
					ReadSkillsIndexMeta(path)
					RenderCatalogMarkdownContext(t.Context(), catalog)
				} else if err != nil || (len(fresh.Entries()) != 0 && kind != "support") {
					t.Errorf("unexpected catalog: %v, %v", fresh, err)
				}
				RenderAvailableSkillsMarkdownContext(t.Context(), root, "")
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("skill read blocked on a named pipe")
			}
		})
	}
}
