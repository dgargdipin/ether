package transcode

import (
	"maps"
	"net/http"
	urlpath "path"
	"reflect"
	"slices"
	"strings"
	"time"
)

// A public session ID survives seek and track restarts, but its bytes do not.
// Scope every advertised HLS media resource to the concrete session instance.
// The prefix lives in the filename so relative URLs and frontend route shapes
// (including Plex's base/rung directories) keep working.
func (s *Session) scopeMediaName(name string) string {
	if s.isDASH() || s.mediaGeneration == "" {
		return name
	}
	dir, file := urlpath.Split(name)
	return dir + "g-" + s.mediaGeneration + "-" + file
}

func splitMediaGeneration(name string) (generation, file string, ok bool) {
	if len(name) < 36 || !strings.HasPrefix(name, "g-") || name[34] != '-' {
		return "", "", false
	}
	generation = name[2:34]
	for _, c := range generation {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", "", false
		}
	}
	file = name[35:]
	return generation, file, file != ""
}

// HLSMediaGenerationFromName returns the generation of a scoped media name.
func HLSMediaGenerationFromName(name string) string {
	generation, _, _ := splitMediaGeneration(name)
	return generation
}

// HLSRenditionPlaylistName binds a variant URL to this presentation.
func (s *Session) HLSRenditionPlaylistName() string {
	return s.scopeMediaName("index.m3u8")
}

// IsScopedRenditionPlaylistName reports whether name addresses a generated variant playlist.
func IsScopedRenditionPlaylistName(name string) bool {
	_, file, ok := splitMediaGeneration(name)
	return ok && file == "index.m3u8"
}

// IsScopedSegmentName reports whether name addresses a generated HLS resource.
func IsScopedSegmentName(name string) bool {
	if _, _, scoped := splitMediaGeneration(name); !scoped {
		return false
	}
	_, ok := ParseSegmentName(name)
	return ok
}

// CheckHLSMediaGeneration lets the broker reject an obsolete segment before
// looking up a rendition that may have disappeared in the replacement.
func (s *Session) CheckHLSMediaGeneration(w http.ResponseWriter, r *http.Request, playlist string) bool {
	return s.checkMediaGeneration(w, r, playlist)
}

func (s *Session) acceptMediaGeneration(w http.ResponseWriter, r *http.Request) bool {
	return s.checkMediaGeneration(w, r, "")
}

func (s *Session) checkMediaGeneration(w http.ResponseWriter, r *http.Request, playlist string) bool {
	if s.isDASH() || s.mediaGeneration == "" {
		return true
	}
	generation, _, ok := splitMediaGeneration(urlpath.Base(r.URL.Path))
	if !ok || generation != s.mediaGeneration {
		// Never let a delayed range request for old bytes reach a new producer.
		if playlist != "" {
			w.Header().Add("Link", "<"+playlist+">; rel=alternate; type=application/vnd.apple.mpegurl")
		}
		w.Header().Set("Cache-Control", "no-store")
		if ok && s.fixedVelaQuality() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return false
		}
		w.Header().Set("X-Ether-Playback-Error", "media_generation_expired")
		http.Error(w, "media generation expired", http.StatusGone)
		return false
	}
	return true
}

// HLSMediaGeneration identifies the presentation already given to the client.
func (s *Session) HLSMediaGeneration() string { return s.mediaGeneration }

// HLSMediaPresentation retains only the identity and clock of a retired
// producer. It does not keep the encoder or its media files alive.
type HLSMediaPresentation struct {
	source, container string
	base              time.Duration
	plan              Timeline
	rungs             []rung
}

func (s *Session) HLSMediaPresentation() *HLSMediaPresentation {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.liveInput || s.isDASH() || s.plan.Total() == 0 || s.openingSource == "" {
		return nil
	}
	plan := *s.plan
	plan.durs = slices.Clone(plan.durs)
	plan.starts = slices.Clone(plan.starts)
	plan.modes = slices.Clone(plan.modes)
	plan.clamps = maps.Clone(plan.clamps)
	return &HLSMediaPresentation{s.openingSource, s.container, s.base, plan, slices.Clone(s.rungs)}
}

// AliasHLSMedia rewrites an authorized old-generation request for an
// equivalent rendition on the same clock. Both handlers still validate the
// current generation before serving it.
func (s *Session) AliasHLSMedia(r *http.Request, old *HLSMediaPresentation, id string) *http.Request {
	dir, name := urlpath.Split(r.URL.Path)
	_, file, ok := splitMediaGeneration(name)
	if !ok || old == nil || fmp4InitVersion(file) != 0 {
		return nil
	}
	if value := r.Header.Get("Range"); value != "" && value != "bytes=0-" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.rungTrack(id)
	if s.closed || s.liveInput || s.plan.Total() == 0 || old.source != s.openingSource ||
		old.container != s.container || old.base != s.base ||
		t < 0 || !s.allowsFixedVelaTrack(t) || s.failedRungs[t] || !s.rungWithinAdaptiveCapLocked(t) {
		return nil
	}
	i := slices.IndexFunc(old.rungs, func(r rung) bool { return r.id == id })
	if i < 0 {
		return nil
	}
	a, b := old.rungs[i], s.rungs[t]
	ad, bd := a.decision, b.decision
	ad.Reason, ad.ReasonCode, bd.Reason, bd.ReasonCode = "", "", "", ""
	if a.width != b.width || a.height != b.height || a.codecs != b.codecs ||
		a.adaptiveAudio != b.adaptiveAudio || !reflect.DeepEqual(ad, bd) {
		return nil
	}
	if n, segment := ParseSegmentName(file); segment && n != InitSegment {
		if n < 0 || n >= old.plan.Total() || n >= s.plan.Total() ||
			old.plan.Plan(n) != s.plan.Plan(n) || old.plan.ClampKbps(n) != s.plan.ClampKbps(n) {
			return nil
		}
	} else if !slices.Equal(old.plan.durs, s.plan.durs) || !slices.Equal(old.plan.modes, s.plan.modes) ||
		!maps.Equal(old.plan.clamps, s.plan.clamps) {
		return nil
	}

	aliased := r.Clone(r.Context())
	aliased.URL.Path = dir + s.scopeMediaName(file)
	aliased.URL.RawPath = ""
	return aliased
}
