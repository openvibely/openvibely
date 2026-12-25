package pages

import (
	_ "embed"

	templateui "github.com/openvibely/openvibely/web/templates"
)

//go:embed provider_settings.js
var providerSettingsSource string

var providerSettingsJS = templateui.WithModelNameSort(providerSettingsSource)
