package mediabrowser

import (
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// subtitleListShown remembers, per viewer and title, whether the last item
// detail or PlaybackInfo source Ether sent listed subtitle tracks. Jellyfin
// Web posts its subtitle menu's value with PlaybackInfo; on a release that
// was not probed when the detail page rendered, that menu is hidden and
// holds "-1". Ether may probe the release in the background before the
// viewer presses Play, so its own media facts cannot tell whether the client
// ever saw a list: only what was sent can.
type subtitleListShown struct {
	mu sync.Mutex
	m  map[string]subtitleListEntry
}

type subtitleListEntry struct {
	listed   bool
	estimate estimatedMenu
	play     pagePlay
	at       time.Time
}

// estimatedMenu holds what the menus of a page sent before the file was read
// post back on Play when they offered nothing to choose from.
type estimatedMenu struct {
	source      string
	audio       int  // the only audio track, -1 when there was none or a choice
	noSubtitles bool // no subtitle was listed, so the menu holds Off
}

// pagePlay is the running play started from the page, with the tracks its
// player reported first. A later change is the viewer's own.
type pagePlay struct {
	id              string
	reported        bool
	audio, subtitle int
}

const (
	subtitleListTTL = 12 * time.Hour
	subtitleListCap = 4096
)

func subtitleListKey(v *frontend.Viewer, key frontend.RatingKey, deviceID string) string {
	return strconv.FormatInt(v.ID, 10) + ":" + strconv.FormatInt(int64(key), 10) + ":" + deviceID
}

// note records what a page reply listed. sources is the reply's MediaSources.
func (s *subtitleListShown) note(v *frontend.Viewer, key frontend.RatingKey, deviceID string, sources any, estimated bool, now time.Time) {
	entry := subtitleListEntry{listed: sourcesListSubtitles(sources), at: now}
	if estimated {
		entry.estimate = estimatedMenus(sources)
	}
	s.put(v, key, deviceID, entry, now)
}

// notePlay records a started play. The app keeps showing the page it started
// from, so that page's menus still apply once the play stops. Until then an
// index comes from the player's own menu, which has the real tracks. A track
// chosen for or during the play forgets the page.
func (s *subtitleListShown) notePlay(v *frontend.Viewer, key frontend.RatingKey, deviceID string, sources any, playID string, chosen bool, now time.Time) {
	entry := subtitleListEntry{listed: sourcesListSubtitles(sources), play: pagePlay{id: playID}, at: now}
	if !chosen {
		entry.estimate = s.recent(v, key, deviceID, now).estimate
	}
	s.put(v, key, deviceID, entry, now)
}

// report follows the play's track reports until it stops.
func (s *subtitleListShown) report(v *frontend.Viewer, key frontend.RatingKey, deviceID, playID string, audio, subtitle *int, stopped bool, now time.Time) {
	e := s.recent(v, key, deviceID, now)
	if playID == "" || e.play.id != playID || e.estimate.source == "" {
		return
	}
	if stopped {
		// Stop reports carry no tracks.
		e.play, e.at = pagePlay{}, now
		s.put(v, key, deviceID, e, now)
		return
	}
	seen := pagePlay{id: playID, reported: true, audio: -2, subtitle: -2}
	if audio != nil {
		seen.audio = *audio
	}
	if subtitle != nil {
		seen.subtitle = *subtitle
	}
	if seen == e.play {
		return
	}
	if e.play.reported {
		e.estimate = estimatedMenu{}
	}
	e.play = seen
	s.put(v, key, deviceID, e, now)
}

func (s *subtitleListShown) put(v *frontend.Viewer, key frontend.RatingKey, deviceID string, entry subtitleListEntry, now time.Time) {
	if s == nil || v == nil || key == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := subtitleListKey(v, key, deviceID)
	if s.m == nil {
		s.m = map[string]subtitleListEntry{}
	}
	if _, ok := s.m[k]; !ok && len(s.m) >= subtitleListCap {
		s.evictLocked(now)
	}
	s.m[k] = entry
}

// repeats reports which posted values only repeat what the estimated page's
// menus held for source.
func (e subtitleListEntry) repeats(source string, audio, subtitle int) (bool, bool) {
	if e.play.id != "" || e.estimate.source == "" || !sameVersionHandle(e.estimate.source, source) {
		return false, false
	}
	return e.estimate.audio >= 0 && audio == e.estimate.audio, e.estimate.noSubtitles && subtitle < 0
}

// estimatedMenus reads the page's first source, the one its menus show.
func estimatedMenus(sources any) estimatedMenu {
	list, _ := sources.([]any)
	if len(list) == 0 {
		return estimatedMenu{}
	}
	source, _ := list[0].(map[string]any)
	if source["SupportsProbing"] != false {
		return estimatedMenu{}
	}
	menu := estimatedMenu{audio: -1, noSubtitles: !sourcesListSubtitles(source)}
	menu.source, _ = source["Id"].(string)
	streams, _ := source["MediaStreams"].([]any)
	tracks := 0
	for _, raw := range streams {
		if stream, _ := raw.(map[string]any); stream["Type"] == "Audio" {
			tracks++
			if n, ok := jellyfinInt(stream["Index"]); ok {
				menu.audio = n
			}
		}
	}
	if tracks > 1 {
		menu.audio = -1
	}
	return menu
}

// evictLocked makes room at the cap: expired entries go first, then the
// oldest one. Everyone else keeps what they were shown.
func (s *subtitleListShown) evictLocked(now time.Time) {
	for k, e := range s.m {
		if now.Sub(e.at) > subtitleListTTL {
			delete(s.m, k)
		}
	}
	if len(s.m) < subtitleListCap {
		return
	}
	oldest, at := "", time.Time{}
	for k, e := range s.m {
		if oldest == "" || e.at.Before(at) {
			oldest, at = k, e.at
		}
	}
	delete(s.m, oldest)
}

// recent returns what this device was last sent for key.
func (s *subtitleListShown) recent(v *frontend.Viewer, key frontend.RatingKey, deviceID string, now time.Time) subtitleListEntry {
	if s == nil || v == nil || key == 0 {
		return subtitleListEntry{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.m[subtitleListKey(v, key, deviceID)]
	if now.Sub(e.at) > subtitleListTTL {
		return subtitleListEntry{}
	}
	return e
}

func sourcesListSubtitles(sources any) bool {
	var list []map[string]any
	switch v := sources.(type) {
	case []any:
		for _, s := range v {
			if m, ok := s.(map[string]any); ok {
				list = append(list, m)
			}
		}
	case []map[string]any:
		list = v
	case map[string]any:
		list = []map[string]any{v}
	}
	for _, src := range list {
		switch streams := src["MediaStreams"].(type) {
		case []any:
			for _, st := range streams {
				if m, ok := st.(map[string]any); ok && m["Type"] == "Subtitle" {
					return true
				}
			}
		case []map[string]any:
			for _, m := range streams {
				if m["Type"] == "Subtitle" {
					return true
				}
			}
		}
	}
	return false
}
