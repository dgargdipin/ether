package config

import "slices"

var sourcePreferences = []string{"", "auto", "usenet", "debrid", "iptv"}

func ValidSourcePreference(value string) bool {
	return slices.Contains(sourcePreferences, value)
}

// ResolverSourceOrderSchema describes the source-order fields of the resolver
// settings section for API and MCP clients.
func ResolverSourceOrderSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"sourcePreference": map[string]any{
				"type":        "string",
				"enum":        slices.Clone(sourcePreferences),
				"description": "IPTV first tries an IPTV video-on-demand copy first when quality is equal.",
			},
			"sourceAlwaysFirst": map[string]any{
				"type":        "boolean",
				"description": "Available with usenet or debrid. Use false with auto or iptv.",
			},
		},
	}
}
