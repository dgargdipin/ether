package frontend

import (
	"regexp"
	"strings"
	"unicode"
)

var escapedReleaseNameByte = regexp.MustCompile(`(?i)%[0-9a-f]{2}`)

// ReleaseDisplayName extracts the source-supplied name for internal playback
// metadata. Version pickers format their own descriptions from media facts.
func ReleaseDisplayName(release Release) string {
	name := release.Name
	if release.DisplayName != nil {
		name = *release.DisplayName
	}
	local := release.Protocol == "local"
	if pluginRef, ok := strings.CutPrefix(release.GUID, "plugin:"); release.Protocol == "direct" && ok {
		// Folder releases can have a custom release title for ranking. Display
		// the actual file's basename from the existing folder reference.
		_, ref, _ := strings.Cut(pluginRef, ":")
		if file, ok := strings.CutPrefix(ref, "file:"); ok {
			name, local = file, true
		}
	}
	name = strings.TrimSpace(name)
	// Reject locators before extracting a basename: their last path segment
	// can itself be a credential. Also reject encoded and query delimiters.
	if strings.ContainsAny(name, "?#=") || escapedReleaseNameByte.MatchString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 ||
		strings.Contains(name, "://") || strings.HasPrefix(name, "//") ||
		(!local && strings.HasPrefix(name, `\\`)) {
		return ""
	}
	if local && len(name) >= 3 && name[1] == ':' && (name[2] == '\\' || name[2] == '/') {
		name = name[2:]
	}
	// Permit a title's colon followed by a space, but reject opaque schemes
	// (such as magnet: or data:) and other colon-bearing locator syntax.
	if strings.ContainsRune(strings.ReplaceAll(name, ": ", ""), ':') {
		return ""
	}
	if sep := strings.LastIndexAny(name, `/\`); sep >= 0 {
		name = strings.TrimSpace(name[sep+1:])
	}
	if name == "." || name == ".." {
		return ""
	}
	return name
}
