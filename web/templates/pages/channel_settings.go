package pages

import _ "embed"

//go:embed channel_permissions.js
var channelPermissionsJS string

//go:embed x_settings.js
var xSettingsJS string

//go:embed channel_access.js
var channelAccessJS string

func channelPageTitle(v []string) string {
	if len(v) > 0 {
		return v[0]
	}
	return "Permissions"
}

func channelHeading(view string) string {
	if view == "Access" {
		return "Permissions"
	}
	return view
}
