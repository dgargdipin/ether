package extend

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ResolvePluginRowTitle names a plugin list or shelf from its declared label.
// Labels may refer to the plugin's translations with "$t:key".
func ResolvePluginRowTitle(id, label string, resolve func(string) (string, bool)) string {
	label = strings.TrimSpace(label)
	if key, localized := strings.CutPrefix(label, "$t:"); localized {
		label = ""
		if resolve != nil && key != "" {
			if value, ok := resolve(key); ok {
				label = strings.TrimSpace(value)
			}
		}
	}
	isPluginID := strings.HasPrefix(label, "plugin:") && strings.IndexFunc(label, unicode.IsSpace) < 0
	if label != "" && !strings.HasPrefix(label, "$t:") && !isPluginID {
		return label
	}

	key, _, _ := strings.Cut(strings.TrimSpace(id), "?")
	if last := strings.LastIndexAny(key, "/:"); last >= 0 {
		key = key[last+1:]
	}
	words := strings.FieldsFunc(key, func(r rune) bool {
		return r == '-' || r == '_' || unicode.IsSpace(r)
	})
	if len(words) == 0 {
		return ""
	}
	title := strings.Join(words, " ")
	first, size := utf8.DecodeRuneInString(title)
	return string(unicode.ToUpper(first)) + title[size:]
}
