package core

import "strings"

// PluginCatalogueSourceID identifies a catalogue within a plugin's media kind.
func PluginCatalogueSourceID(plugin, kind, catalogue string) string {
	return "plugin:" + plugin + ":" + kind + ":" + catalogue
}

// PluginCatalogueSourceKey returns the catalogue key only for the owning kind.
func PluginCatalogueSourceKey(id, plugin, kind string) (string, bool) {
	key, ok := strings.CutPrefix(id, PluginCatalogueSourceID(plugin, kind, ""))
	return key, ok && key != "" && !strings.Contains(key, ":")
}
