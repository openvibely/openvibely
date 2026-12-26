package agentskills

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSkillReadCancellation(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "demo", "instructions")
	catalog, err := BuildCatalogContext(t.Context(), "test", root, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := BuildCatalogContext(ctx, "test", root, ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := BuildAgentCatalogContext(ctx, "test", root, "", "demo"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	rt := SkillRuntimeTools(catalog, root, "", nil)
	for _, name := range []string{"skill_view", "skills_list"} {
		out, _, failed, err := rt.Executor(ctx, name, []byte(`{"handle":"demo"}`))
		if err != nil || !failed || !strings.Contains(out, context.Canceled.Error()) {
			t.Fatalf("%s returned %q, %v", name, out, err)
		}
	}
}

func TestSkillListDeadline(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "demo", "instructions")
	synctest.Test(t, func(t *testing.T) {
		rt := FilteredSkillRuntimeTools(NewCatalog("test", nil), root, "", nil, func(string) bool { time.Sleep(31 * time.Second); return true })
		out, _, failed, err := rt.Executor(t.Context(), "skills_list", nil)
		if err != nil || !failed || !strings.Contains(out, "timed out after 30s") {
			t.Fatalf("skills_list returned %q, %v", out, err)
		}
	})
}

func TestSkillListUsesSingleScanForHandles(t *testing.T) {
	global, project := t.TempDir(), t.TempDir()
	writeSkill(t, global, "demo", "instructions")
	writeSkill(t, global, "other", "instructions")
	writeDisabledSkill(t, project, "demo")
	calls := 0
	rt := FilteredSkillRuntimeTools(NewCatalog("test", nil), global, project, nil, func(string) bool { calls++; return true })
	out, _, failed, err := rt.Executor(t.Context(), "skills_list", nil)
	if err != nil || failed || calls != 3 || strings.Contains(out, "standalone:demo") || !strings.Contains(out, "standalone:other") {
		t.Fatalf("skills_list returned %q, %v after %d checks", out, err, calls)
	}
}
