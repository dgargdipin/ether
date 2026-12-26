package core

import "strings"

// IsPluginStreamGUID reports whether guid names a plugin's lazy or file
// stream ("plugin:<id>:lazy:<ref>" or "plugin:<id>:file:<ref>"), which the
// plugin opens at play time. Any other GUID, "plugin:123" included, is the
// source's own.
func IsPluginStreamGUID(guid string) bool {
	rest, ok := strings.CutPrefix(guid, "plugin:")
	if !ok {
		return false
	}
	for _, k := range []string{":lazy:", ":file:"} {
		if strings.Index(rest, k) > 0 {
			return true
		}
	}
	return false
}

// IsReservedLocalGUID reports whether guid is one of the forms reserved for
// local files ("local-file:") and retired imported files ("arr-file:").
func IsReservedLocalGUID(guid string) bool {
	return strings.HasPrefix(guid, "local-file:") || strings.HasPrefix(guid, "arr-file:")
}
