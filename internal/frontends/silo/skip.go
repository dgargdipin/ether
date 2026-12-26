package silo

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type skipSettings struct {
	introMode              string
	autoIntro, autoCredits bool
	autoRecap              bool
}

func (s skipSettings) seekIntro() bool {
	return s.introMode == "always" || (s.autoIntro && s.introMode != "never")
}

func (i *instance) introSkipMode(r *http.Request, viewer *frontend.Viewer) (string, error) {
	setting, err := i.effectiveSetting(r, viewer, "playback.intro_skip_mode")
	if err != nil {
		return "", err
	}
	var mode string
	if err := json.Unmarshal(setting.value, &mode); err != nil {
		return "", err
	}
	switch mode {
	case "never", "ask", "always":
		return mode, nil
	default:
		return "", errors.New("invalid intro skip mode")
	}
}

func (i *instance) skipSettings(r *http.Request, viewer *frontend.Viewer) (skipSettings, error) {
	mode, err := i.introSkipMode(r, viewer)
	if err != nil {
		return skipSettings{}, err
	}
	settings := skipSettings{introMode: mode}
	for _, flag := range []struct {
		key    string
		target *bool
	}{
		{"playback.auto_skip_intro", &settings.autoIntro},
		{"playback.auto_skip_credits", &settings.autoCredits},
		{"playback.auto_skip_recap", &settings.autoRecap},
	} {
		setting, err := i.effectiveSetting(r, viewer, flag.key)
		if err != nil {
			return skipSettings{}, err
		}
		var enabled *bool
		if err := json.Unmarshal(setting.value, &enabled); err != nil {
			return skipSettings{}, err
		}
		if enabled == nil {
			return skipSettings{}, errors.New("invalid auto skip setting")
		}
		*flag.target = *enabled
	}
	return settings, nil
}

func (i *instance) subtitleSyncMS(r *http.Request, viewer *frontend.Viewer) int {
	const key = "player.subtitle_sync_ms"
	setting, err := i.effectiveSetting(r, viewer, key)
	if err != nil {
		return 0
	}
	value, err := settingInteger(setting.value)
	definition := settingDefinitions[key]
	if err != nil || value < int64(definition.minimum) || value > int64(definition.maximum) {
		return 0
	}
	return int(value)
}

type fileTimeline struct {
	duration     time.Duration
	fileMarkers  []frontend.Marker
	titleMarkers []frontend.Marker
}

func countProbedFiles(versions []frontend.Version) int {
	count := 0
	for _, version := range versions {
		if !version.Media.Estimated && version.Media.Duration > 0 {
			count++
		}
	}
	return count
}

func newFileTimeline(version frontend.Version, titleMarkers []frontend.Marker, singleFile bool) fileTimeline {
	if version.Media.Estimated || version.Media.Duration <= 0 {
		return fileTimeline{}
	}
	timeline := fileTimeline{duration: version.Media.Duration}
	if len(version.Markers) > 0 {
		timeline.fileMarkers = timeline.validMarkers(version.Markers)
	} else if singleFile {
		timeline.titleMarkers = timeline.validMarkers(titleMarkers)
	}
	return timeline
}

func (f fileTimeline) validMarkers(markers []frontend.Marker) []frontend.Marker {
	var valid []frontend.Marker
	for _, marker := range markers {
		switch marker.Type {
		case "intro", "credits", "recap", "preview":
		default:
			continue
		}
		if marker.Start >= 0 && marker.End > marker.Start && marker.End <= f.duration {
			valid = append(valid, marker)
		}
	}
	return valid
}

func (f fileTimeline) markers() []frontend.Marker {
	if f.fileMarkers != nil {
		return f.fileMarkers
	}
	return f.titleMarkers
}

func (f fileTimeline) segments(hideIntro bool) []any {
	markers := f.markers()
	out := make([]any, 0, len(markers))
	for _, marker := range markers {
		if hideIntro && marker.Type == "intro" {
			continue
		}
		out = append(out, map[string]any{"kind": marker.Type, "start_seconds": marker.Start.Seconds(), "end_seconds": marker.End.Seconds()})
	}
	return out
}

func (i *instance) hideIntroMarker(r *http.Request, viewer *frontend.Viewer) bool {
	mode, err := i.introSkipMode(r, viewer)
	return err != nil || mode == "never"
}

func attachWatchMarkers(item map[string]any, segments []any) {
	for _, raw := range segments {
		segment, _ := raw.(map[string]any)
		kind, _ := segment["kind"].(string)
		switch kind {
		case "intro", "credits", "recap", "preview":
		default:
			continue
		}
		if _, exists := item[kind]; exists {
			continue
		}
		item[kind] = map[string]any{"start_seconds": segment["start_seconds"], "end_seconds": segment["end_seconds"]}
	}
}

func (i *instance) skipIntroAtStart(r *http.Request, viewer *frontend.Viewer, scope frontend.VersionScope, key frontend.RatingKey, versionHandle string, position time.Duration) time.Duration {
	settings, err := i.skipSettings(r, viewer)
	if err != nil || (!settings.seekIntro() && !settings.autoCredits && !settings.autoRecap) || i.host.Experience == nil {
		return position
	}
	detail, err := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: key, OmitArtwork: true})
	if err != nil {
		return position
	}
	scope.Viewer, scope.Device = viewer, device(r)
	versions, err := i.listedSourceVersions(r, scope, detail)
	if err != nil {
		return position
	}
	if versionHandle == "" {
		if len(versions) == 1 {
			return settings.seekPastMarkers(position, newFileTimeline(versions[0], detail.Markers, true).markers())
		}
		return position
	}
	if i.host.VersionHandles == nil {
		return position
	}
	target, err := i.host.VersionHandles.Resolve(r.Context(), scope, versionHandle)
	if err != nil {
		if listed, ok := i.host.VersionHandles.(frontend.ListedVersionHandles); ok {
			target, err = listed.ResolveListed(r.Context(), scope, key, versionHandle)
		}
	}
	if err != nil || target.Item != key || target.Release == "" {
		return position
	}
	for _, version := range versions {
		if version.ID == target.Release {
			timeline := newFileTimeline(version, detail.Markers, countProbedFiles(versions) == 1)
			return settings.seekPastMarkers(position, timeline.markers())
		}
	}
	return position
}

// A detail-source offer has no version handle. Its measured duration is
// available on the admitted plan, after the source has been matched.
func (i *instance) skipDetailSourceAtStart(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, media frontend.MediaInfo, position time.Duration) time.Duration {
	settings, err := i.skipSettings(r, scope.Viewer)
	if err != nil || (!settings.seekIntro() && !settings.autoCredits && !settings.autoRecap) || i.host.Experience == nil {
		return position
	}
	detail, err := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: scope.Viewer, Device: scope.Device, Key: key})
	if err != nil {
		return position
	}
	listed, err := i.listedSourceVersions(r, scope, detail)
	if err != nil {
		return position
	}
	timeline := newFileTimeline(frontend.Version{Media: media}, detail.Markers, countProbedFiles(listed) == 0)
	return settings.seekPastMarkers(position, timeline.markers())
}

func (s skipSettings) seekPastMarkers(position time.Duration, markers []frontend.Marker) time.Duration {
	for range len(markers) {
		previous := position
		for _, marker := range markers {
			enabled := marker.Type == "intro" && s.seekIntro() || marker.Type == "credits" && s.autoCredits || marker.Type == "recap" && s.autoRecap
			if enabled && position >= marker.Start && position < marker.End {
				position = marker.End
			}
		}
		if position == previous {
			break
		}
	}
	return position
}
