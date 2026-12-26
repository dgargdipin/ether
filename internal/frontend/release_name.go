package frontend

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	escapedReleaseNameByte = regexp.MustCompile(`(?i)%[0-9a-f]{2}`)
	sourceHostname         = regexp.MustCompile(`[[:alnum:]-]+\.[[:alnum:]-]+`)
)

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
	return filterReleaseName(name, local)
}

func filterReleaseName(name string, local bool) string {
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

// VersionReleaseName returns a filtered release name for a version picker.
func VersionReleaseName(release Release) string {
	if release.ID == "" || strings.HasPrefix(release.ID, VersionSelectorPrefix) {
		return ""
	}
	name := ReleaseDisplayName(release)
	for _, origin := range []string{release.Indexer, release.IndexerID, release.PlaybackPluginName} {
		if origin = strings.TrimSpace(origin); origin != "" && strings.Contains(strings.ToLower(name), strings.ToLower(origin)) {
			return ""
		}
	}
	return name
}

// PlayingSourceDisplay returns the labels for a VOD session snapshot.
func PlayingSourceDisplay(session *core.PlaySession) *core.PlaybackSourceDisplay {
	if session == nil || session.Resolution == nil || session.LiveChannel != nil {
		return nil
	}
	return &core.PlaybackSourceDisplay{
		ReleaseID:    session.SourceReleaseID(),
		ReleaseName:  PlayingReleaseName(session),
		SourceOrigin: PlayingSourceOrigin(session),
		SourceKind:   new(session.Resolution.Release.PlaybackSourceKind()),
	}
}

// PlayingReleaseName names the actual file for a pack, and the admitted
// release otherwise. A known but rejected filename stays hidden.
func PlayingReleaseName(session *core.PlaySession) string {
	if session == nil || session.Resolution == nil {
		return ""
	}
	if session.PlaybackSource != nil {
		return session.PlaybackSource.ReleaseName
	}
	release := session.Resolution.Release
	if session.Source != nil && (release.Info.FullSeason || release.UsenetEpisodePack() ||
		(release.Target != nil && release.Target.PackID != "")) {
		file := session.Source.Name()
		if source, ok := session.Source.(interface{ PlaybackFilename() string }); ok {
			file = source.PlaybackFilename()
		}
		if strings.TrimSpace(file) != "" {
			return filterReleaseName(file, release.GrantedLocalFile())
		}
	}
	return ReleaseDisplayName(release)
}

// PlayingSourceOrigin names the service that supplies the active bytes.
func PlayingSourceOrigin(session *core.PlaySession) string {
	if session == nil || session.Resolution == nil {
		return ""
	}
	if session.PlaybackSource != nil {
		return session.PlaybackSource.SourceOrigin
	}
	release := session.Resolution.Release
	if release.Protocol == "local" || (release.Protocol == "direct" && strings.HasPrefix(release.GUID, "local-file:") &&
		!strings.HasSuffix(strings.ToLower(release.Name), ".strm")) {
		return "Local file"
	}
	origin := strings.TrimSpace(session.Origin)
	if release.Protocol == core.ProtocolHTTP || (release.Protocol == "direct" && strings.HasPrefix(release.GUID, "plugin:")) {
		// On a direct release, Origin can fall back to the indexer. Read only
		// what the opened plugin source explicitly reports.
		if source, ok := session.Source.(core.OriginSource); ok {
			origin = strings.TrimSpace(source.Origin())
			if origin != "HTTP" && safeSourceOrigin(origin) {
				return origin
			}
		}
	}
	if release.Protocol == core.ProtocolTorrent {
		if origin != "HTTP" && safeSourceOrigin(origin) {
			return origin
		}
		return "Debrid"
	}
	if (release.Protocol != "direct" && strings.EqualFold(origin, "Usenet")) ||
		(release.Protocol == core.ProtocolUsenet && release.DeliveryOrigin() == "Usenet") {
		return "Usenet"
	}
	if plugin := strings.TrimSpace(release.PlaybackPluginName); safeSourceOrigin(plugin) {
		return plugin
	}
	// A plain add-on stream reads as "HTTP"; the add-on that resolved the
	// link is the indexer the owner configured, so name that instead.
	if release.IsAddonHTTPStream() {
		if addon := strings.TrimSpace(release.Indexer); safeSourceOrigin(addon) {
			return addon
		}
	}
	return ""
}

func safeSourceOrigin(name string) bool {
	return name != "" && !strings.ContainsAny(name, `:/\?#=@`) &&
		!escapedReleaseNameByte.MatchString(name) && !sourceHostname.MatchString(name) &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}
