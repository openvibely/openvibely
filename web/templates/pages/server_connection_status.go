package pages

// ServerConnectionState contains only the fields needed to update connection controls.
type ServerConnectionState struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Enabled    bool   `json:"enabled"`
	Label      string `json:"label"`
	BadgeClass string `json:"badge_class"`
}

func ServerConnectionStates(servers []SavedServer) []ServerConnectionState {
	result := make([]ServerConnectionState, 0, len(servers))
	for _, s := range servers {
		result = append(result, ServerConnectionState{s.ID, s.Status, s.Enabled, serverStatusLabel(s), serverStatusClass(s)})
	}
	return result
}
func serverCanDisconnect(s SavedServer) bool {
	if s.AuthType == "ov_account" {
		return s.Enabled
	}
	return s.Status == ServerStatusConnected || s.Status == ServerStatusOffline || s.Status == ServerStatusExpired
}
func serverCanReconnect(s SavedServer) bool {
	if s.AuthType == "ov_account" {
		return !s.Enabled || s.Status != ServerStatusConnected
	}
	return s.Status == ServerStatusOffline
}
