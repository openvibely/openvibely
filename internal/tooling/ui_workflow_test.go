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
		ID, Uses, Run, If string
		With              map[string]string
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
			if (id == "ui-logic" || id == "native-linux") && strings.HasPrefix(s.Uses, "codecov/") {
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
	if _, ok := jobs["ui-coverage"]; ok {
		t.Error("UI coverage belongs in the producing jobs")
	}
	for _, id := range producers {
		profile := "coverage.handler-ui." + strings.TrimPrefix(id, "ui-")
		filtered := profile + ".filtered.out"
		var stages []string
		for _, s := range jobs[id].Steps {
			switch {
			case s.Run == "make test-"+id:
				stages = append(stages, "test")
			case strings.Contains(s.Run, "filter-coverage.sh"):
				if jobs[id].Env["UI_COVERAGE_DIR"] != "." || s.ID != "coverage" ||
					s.If != "${{ !cancelled() && steps.naming.outcome == 'success' }}" ||
					!strings.Contains(s.Run, "./scripts/filter-coverage.sh "+profile+".out "+filtered) {
					t.Errorf("invalid coverage filtering in %s", id)
				}
				stages = append(stages, "filter")
			case strings.HasPrefix(s.Uses, "codecov/codecov-action@"):
				if s.With["files"] != filtered || s.With["disable_search"] != "true" || s.With["name"] != id ||
					s.If != "${{ !cancelled() && steps.coverage.outcome == 'success' }}" {
					t.Errorf("invalid direct Codecov upload in %s", id)
				}
				stages = append(stages, "upload")
			case strings.HasPrefix(s.Uses, "actions/upload-artifact@"), strings.HasPrefix(s.Uses, "actions/download-artifact@"):
				t.Errorf("unexpected artifact transfer in %s", id)
			}
		}
		if !slices.Equal(stages, []string{"test", "filter", "upload"}) {
			t.Errorf("unexpected coverage pipeline in %s: %v", id, stages)
		}
	}
}
