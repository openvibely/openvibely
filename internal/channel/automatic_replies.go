package channel

// AutomaticReplies reports the listener setting for this exact generation.
// Unknown (e.g. during reconnect) must not be used as evidence of a disabled reply.
func (m *Manager) AutomaticReplies(o Origin) (enabled, known bool) {
	if m == nil {
		return false, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slots[o.ConnectionID]
	if s == nil || s.ctx.Err() != nil || s.runtime == nil || s.conn.Provider != o.Provider || s.conn.Account != o.Account || s.conn.Scope != o.Scope || s.conn.Revision != o.Revision {
		return false, false
	}
	if settings, ok := s.runtime.(interface{ AutomaticRepliesEnabled() bool }); ok {
		return settings.AutomaticRepliesEnabled(), true
	}
	return true, true
}
