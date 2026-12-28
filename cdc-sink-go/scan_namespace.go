package main

import (
	"encoding/json"
	"strings"
)

// extractDestNamespace reads destination.connection_config.namespace or destination.config.namespace.
func extractDestNamespace(destRaw string) string {
	destRaw = strings.TrimSpace(destRaw)
	if destRaw == "" || destRaw == "{}" || destRaw == "null" {
		return ""
	}
	var d struct {
		ConnectionConfig map[string]any `json:"connection_config"`
		Config           map[string]any `json:"config"`
		Namespace        string         `json:"namespace"`
	}
	if err := json.Unmarshal([]byte(destRaw), &d); err != nil {
		return ""
	}
	for _, m := range []map[string]any{d.ConnectionConfig, d.Config} {
		if v, ok := m["namespace"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return strings.TrimSpace(d.Namespace)
}
