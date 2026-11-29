package rolename

import "testing"

func TestKebab(t *testing.T) {
	for input, want := range map[string]string{
		"textMuted":            "text-muted",
		"automationNodeBorder": "automation-node-border",
		"yamlIndentRail":       "yaml-indent-rail",
		"":                     "",
		"background":           "background",
		"TextMuted":            "text-muted",
		"XMLColor":             "x-m-l-color",
		"role2D":               "role2-d",
		"already-kebab":        "already-kebab",
		"ÉColor":               "É-color",
	} {
		t.Run(input, func(t *testing.T) {
			if got := Kebab(input); got != want {
				t.Errorf("Kebab(%q) = %q, want %q", input, got, want)
			}
		})
	}
}
