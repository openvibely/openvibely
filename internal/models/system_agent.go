package models

import "slices"

// SystemAgentLegacyKeys lists older identities in upgrade preference order.
func SystemAgentLegacyKeys(kind string) []string {
	switch kind {
	case AgentSystemKindMemoryCurator:
		return []string{"memory", "memory_consolidator"}
	}
	return nil
}

// IsLegacySystemAgent only matches global records. Older system-created
// profiles sometimes predate both key and system_kind.
func (a *Agent) IsLegacySystemAgent(kind string) bool {
	if a.Scope != AgentScopeGlobal || a.ProjectID != "" {
		return false
	}
	// A conflicting kind must never override another built-in's current key.
	switch a.Key {
	case AgentSystemKindMemoryCurator, AgentSystemKindSkillCurator, AgentSystemKindGoal:
		return false
	}
	keys := SystemAgentLegacyKeys(kind)
	if len(keys) == 0 {
		return false
	}
	if a.SystemKind != "" {
		if !slices.Contains(keys, a.SystemKind) && a.SystemKind != kind {
			return false
		}
		if slices.Contains(keys, a.Key) && a.Key == a.SystemKind {
			return true
		}
	}
	if a.CreatedBy != AgentCreatedBySystem {
		return false
	}
	if slices.Contains(keys, a.Key) || slices.Contains(keys, a.SystemKind) || a.SystemKind == kind {
		return true
	}
	return a.Key == "" && kind == AgentSystemKindMemoryCurator &&
		(a.Name == "System: Memory Curator" || a.Name == "System: Memory" || a.Name == "System: Memory Consolidator")
}
