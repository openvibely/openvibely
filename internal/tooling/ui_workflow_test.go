package tooling_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestUIWorkflowRouting(t *testing.T) {
	type step struct {
		Uses, Run, If string
		With          map[string]string
	}
	type job struct {
		Name, If string
		Runner   string `yaml:"runs-on"`
		Needs    []string
		Strategy map[string]any
		Env      map[string]string
		Steps    []step
	}
	var workflow struct{ Jobs map[string]job }
	source := readFile(t, filepath.Join(repoRoot(t), ".github", "workflows", "test.yml"))
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		t.Fatal(err)
	}
	jobs := workflow.Jobs
	levels := map[string]string{
		"ui-logic":      "UI — JavaScript Logic",
		"ui-components": "UI — Components",
		"ui-e2e":        "UI — E2E",
	}
	if _, ok := jobs["ui-performance"]; ok {
		t.Error("UI performance tests run locally only")
	}
	nativeSteps := 0
	producers := []string{"ui-components", "ui-e2e"}
	notify := jobs["notify-openvibely"]
	if len(notify.Needs) != len(jobs)-1 || !strings.Contains(notify.If, "failure()") ||
		!strings.Contains(source, "JOB_RESULTS: ${{ toJSON(needs) }}") ||
		!strings.Contains(source, "jobs: ($results | map_values(.result))") {
		t.Error("main failure notification must report all job results")
	}
	for id, j := range jobs {
		if id != "notify-openvibely" && !slices.Contains(notify.Needs, id) {
			t.Errorf("missing notification dependency %s", id)
		}
		name, ui := levels[id]
		runs := 0
		if id == "native-linux" {
			name = "Native — Linux Desktop"
		}
		if name != "" && (j.Name != name || j.Runner != "ubuntu-latest" || len(j.Needs) != 0 || j.Strategy != nil || j.If != "") {
			t.Errorf("%s must be an independent Linux job", id)
		}
		validated := false
		for _, s := range j.Steps {
			if strings.Contains(s.Run, "TestNativeLinux(WindowControls|ComposerPNGDrop)") {
				nativeSteps++
				if id != "native-linux" {
					t.Errorf("native desktop step in %s", id)
				}
			}
			if (ui || id == "native-linux") && strings.HasPrefix(s.Uses, "codecov/") {
				t.Errorf("unexpected direct Codecov upload in %s", id)
			}
			if s.Run == "scripts/check-browser-tests.sh" {
				validated = true
			}
			if strings.Contains(s.Run, "make test-ui") {
				runs++
				if !ui || runs > 1 || !validated || s.Run != "make test-"+id || s.If != "" {
					t.Errorf("unexpected UI routing in %s: %s", id, s.Run)
				}
				delete(levels, id)
			}
		}
	}
	if nativeSteps != 1 {
		t.Errorf("expected one Linux desktop step, got %d", nativeSteps)
	}
	if len(levels) != 0 {
		t.Errorf("missing UI targets: %v", levels)
	}
	coverage := jobs["ui-coverage"]
	if !slices.Equal(coverage.Needs, producers) || coverage.If != "${{ !cancelled() }}" {
		t.Fatal("coverage must collect both profiles even after test failures")
	}
	for _, id := range producers {
		level := strings.TrimPrefix(id, "ui-")
		uploads := 0
		for _, s := range jobs[id].Steps {
			if strings.HasPrefix(s.Uses, "actions/upload-artifact@") {
				uploads++
				if jobs[id].Env["UI_COVERAGE_DIR"] != "." ||
					s.With["name"] != "handler-"+id ||
					s.With["path"] != "coverage.handler-ui."+level+".out" ||
					s.With["if-no-files-found"] != "error" ||
					!strings.Contains(s.If, "!cancelled()") {
					t.Errorf("invalid profile upload in %s", id)
				}
			}
		}
		if uploads != 1 {
			t.Errorf("%s has %d profile uploads", id, uploads)
		}
	}
	var stages []string
	for _, s := range coverage.Steps {
		switch {
		case strings.HasPrefix(s.Uses, "actions/download-artifact@"):
			if s.With["pattern"] != "handler-ui-*" ||
				s.With["path"] != "profiles" ||
				s.With["merge-multiple"] != "true" {
				t.Error("handler profiles must share the merger input directory")
			}
			stages = append(stages, "download")
		case strings.Contains(s.Run, "merge_ui_coverage.py"):
			stages = append(stages, strings.Split(strings.TrimSpace(s.Run), "\n")...)
		case strings.HasPrefix(s.Uses, "codecov/codecov-action@"):
			if s.With["disable_search"] != "true" {
				t.Error("disable automatic coverage discovery")
			}
			stages = append(stages, s.With["files"])
		}
	}
	want := []string{
		"download",
		"python3 scripts/merge_ui_coverage.py profiles --ci > coverage.handler-ui.out",
		"./scripts/filter-coverage.sh coverage.handler-ui.out coverage.handler-ui.filtered.out",
		"coverage.handler-ui.filtered.out",
	}
	if !slices.Equal(stages, want) {
		t.Errorf("unexpected coverage pipeline: %v", stages)
	}
}
