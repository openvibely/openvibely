package templates

import _ "embed"

//go:embed model_name_sort.js
var modelNameSortJS string

// WithModelNameSort provides the shared comparator in the model menu script's scope.
func WithModelNameSort(script string) string {
	return "(function () {\n" + modelNameSortJS + "\n" + script + "\n})();"
}
