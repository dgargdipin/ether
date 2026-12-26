package plex

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// TrackPreferences is optional. Selections are stream slice positions; saved
// show choices match language/flags so they survive changes in release order.
type TrackPreferences = frontend.PlaybackTrackPreferences
type MarkerProvider = frontend.MarkerRanges

func (s *Server) trackScope(ctx context.Context, key frontend.RatingKey) frontend.TrackScope {
	return s.trackScopeWithShow(ctx, key, 0)
}

func (s *Server) trackScopeWithShow(ctx context.Context, key, showHint frontend.RatingKey) frontend.TrackScope {
	scope, _ := reqmemo.Do(ctx, "plex:track-scope:"+key.String()+":"+FromContext(ctx).ClientID, func() (frontend.TrackScope, error) {
		return s.readTrackScope(ctx, key, showHint), nil
	})
	return scope
}

func (s *Server) readTrackScope(ctx context.Context, key, showHint frontend.RatingKey) frontend.TrackScope {
	scope := frontend.TrackScope{Device: FromContext(ctx).ClientID}
	wanted := frontend.TypeMovie
	switch key.Kind() {
	case frontend.KindShow:
		wanted = frontend.TypeShow
		scope.Series = key.String()
	case frontend.KindSeason, frontend.KindEpisode:
		wanted = frontend.TypeShow
		show := key.Parent()
		if key.Kind() == frontend.KindEpisode {
			show = show.Parent()
		}
		if show == 0 {
			show = showHint
		}
		parents, _ := ctx.Value(streamEpisodeParentsKey{}).(map[frontend.RatingKey]frontend.RatingKey)
		if _, covered := parents[key]; show == 0 && !covered {
			if local, ok := s.catalog().(frontend.StoredTitleLookup); ok {
				if title, err := local.StoredTitle(ctx, key); err == nil && title != nil {
					show = titleShow(title)
				}
			}
		}
		if show != 0 {
			scope.Series = show.String()
		}
	}
	for _, section := range s.getSectionsCtx(ctx) {
		if section.Type == wanted {
			scope.Library = strconv.Itoa(section.ID)
			break
		}
	}
	return scope
}

type streamEpisodeParentsKey struct{}

func (s *Server) trackPreferences() frontend.TrackPreferenceSelector {
	return s.exp().NewTrackPreferenceSelector(frontend.TrackPreferenceSelectorOptions{Source: s.svc().trackPrefs, GetTitle: func(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
		if s.catalog() == nil {
			return nil, frontend.ErrNotAvailable
		}
		if key.Kind() == frontend.KindEpisode {
			if parents, ok := ctx.Value(streamEpisodeParentsKey{}).(map[frontend.RatingKey]frontend.RatingKey); ok {
				if show, found := parents[key]; found {
					return &frontend.Title{Key: key, ShowKey: show}, nil
				}
			}
			if local, ok := s.catalog().(frontend.StoredTitleLookup); ok {
				return local.StoredTitle(ctx, key)
			}
			return s.catalog().Get(ctx, key)
		}
		return &frontend.Title{Key: key, Language: s.showLanguage(ctx, key)}, nil
	}})
}
func (s *Server) preferredSelection(ctx context.Context, u *frontend.Viewer, key frontend.RatingKey, info frontend.MediaInfo, original string, sel selection) selection {
	if s.svc().trackPrefs == nil || u == nil || (sel.audioSet && sel.subtitleSet) {
		return sel
	}
	start := time.Now()
	pr := FromContext(ctx)
	selected, err := s.trackPreferences().SelectScoped(ctx, u, key, info, original, s.trackScope(ctx, key), frontend.TrackSelection{Audio: sel.audio, AudioSet: sel.audioSet, Subtitle: sel.subtitle, SubtitleSet: sel.subtitleSet}, func(err error) {
		s.warnStreamPreferences(ctx, pr, "scoped stream preferences unavailable", start, err)
		pr.requireEnrichment(key)
	})
	if err != nil {
		s.warnStreamPreferences(ctx, pr, "stream preferences unavailable", start, err)
		pr.requireEnrichment(key)
		return sel
	}
	sel.audio, sel.audioSet = selected.Audio, selected.AudioSet
	sel.subtitle, sel.subtitleSet = selected.Subtitle, selected.SubtitleSet
	return sel
}

func (s *Server) warnStreamPreferences(ctx context.Context, pr *Request, msg string, start time.Time, err error) {
	if !reqmemo.PageSnapshot(ctx) {
		s.warnEnrichment(ctx, pr, msg, start, err)
		return
	}
	_, _ = reqmemo.Do(ctx, "plex:track-warning:"+msg, func() (bool, error) {
		s.warnEnrichment(ctx, pr, msg, start, err)
		return true, nil
	})
}

// languageVersionSelection points a per-language version's selected
// audio at its own language's track (the shared releasepolicy picker,
// so the badge and the playback plan never disagree). Any other
// selector leaves the selection unchanged.
func languageVersionSelection(sel selection, info frontend.MediaInfo, selector string) selection {
	if lang := frontend.VersionSlotLanguage(selector); lang != "" {
		if pos := frontend.AudioPositionForLanguage(info, lang); pos >= 0 {
			sel.audio, sel.audioSet, sel.audioStream = pos, true, &info.Streams[pos]
		}
	}
	return sel
}

// mediaTrackSelection keeps startup metadata and the play queue on the
// selection already admitted for the opened add-on file.
func (s *Server) mediaTrackSelection(ctx context.Context, pr *Request, t *frontend.Title, ps *frontend.PlaySession, info frontend.MediaInfo, stored selection) selection {
	sel := resolveSelection(stored, info)
	if ps != nil && ps.Resolution != nil {
		if entry, ok := s.sessionEntryForStart(pr, "", t.Key); ok && entry.playID == ps.ID &&
			entry.matchesSource(ps) {
			if pos := entryAudioPosition(entry); !sel.audioSet && pos >= 0 {
				sel.audio, sel.audioSet, sel.audioStream = pos, true, &entry.info.Streams[pos]
			}
			if !sel.subtitleSet && ps.Resolution.Release.IsAddonHTTPStream() {
				sel.subtitle, sel.subtitleSet, sel.subtitleStream = -1, true, nil
				if pos := entry.subtitle; pos >= 0 && pos < len(entry.info.Streams) {
					sel.subtitle, sel.subtitleStream = pos, &entry.info.Streams[pos]
				}
			}
			sel = resolveSelection(sel, info)
		}
	}
	sel = s.audioFallbackSelection(ctx, pr, ps, info, sel)
	// A session opened for a per-language version shows that
	// language's track selected unless a track was already chosen.
	if ps != nil && ps.Resolution != nil && !sel.audioSet {
		sel = languageVersionSelection(sel, info, ps.Resolution.VersionSelector)
	}
	return s.preferredSelection(ctx, pr.User, t.Key, info, t.Language, sel)
}

func (s *Server) audioFallbackSelection(ctx context.Context, pr *Request, ps *frontend.PlaySession, info frontend.MediaInfo, sel selection) selection {
	if ps == nil || ps.AudioFallback == nil {
		return sel
	}
	for pos, stream := range info.Streams {
		switch stream.Type {
		case "audio":
			if !sel.audioSet && stream.Index == ps.AudioFallback.Audio {
				sel.audio, sel.audioSet, sel.audioStream = pos, true, &info.Streams[pos]
			}
		case "subtitle":
			if !sel.subtitleSet && stream.Index == ps.AudioFallback.Subtitle && !s.rememberedSubtitleOff(ctx, pr, ps.Key) {
				sel.subtitle, sel.subtitleSet, sel.subtitleStream = pos, true, &info.Streams[pos]
			}
		}
	}
	return sel
}

// rememberedSubtitleOff reports a viewer who turned subtitles off for key's
// title. An unavailable store reads as no remembered choice.
func (s *Server) rememberedSubtitleOff(ctx context.Context, pr *Request, key frontend.RatingKey) bool {
	if s.svc().trackPrefs == nil || pr == nil || pr.User == nil {
		return false
	}
	off, err := s.svc().trackPrefs.SubtitleOff(ctx, pr.User.ID, key)
	if err != nil {
		s.log.Warn("remembered subtitle choice unavailable", "error", err)
	}
	return off
}

func (s *Server) applyStreamPreferences(ctx context.Context, pr *Request, p *playRequest, t *frontend.Title, info frontend.MediaInfo) {
	sel := selection{audio: p.audioSel, audioSet: p.audioSel >= 0, subtitle: p.subSel, subtitleSet: p.subSet}
	sel = s.preferredSelection(ctx, pr.User, p.key, info, t.Language, sel)
	p.audioSel = sel.audio
	p.subSel, p.subSet = sel.subtitle, sel.subtitleSet
	if s.svc().trackPrefs != nil && pr.User != nil {
		prefs := s.trackPreferences()
		scope := s.trackScope(ctx, p.key)
		if pr.ClientID != "" {
			scope.Device = pr.ClientID
		}
		if opts, err := prefs.ScopedLimits(ctx, pr.User, scope, p.opts); err == nil {
			p.opts = opts
		}
	}
}
func audioToggle(value string) *bool {
	switch value {
	case "0", "1":
		on := value == "1"
		return &on
	default:
		return nil
	}
}

func parseAudioProcessing(q url.Values) frontend.AudioProcessing {
	volume, err := strconv.ParseInt(q.Get("audioBoost"), 10, 32)
	if err != nil {
		volume = 0
	}
	return frontend.AudioProcessing{
		PlexBoostDialog: audioToggle(q.Get("boostDialog")),
		Loudness:        audioToggle(q.Get("normalizeLoudness")),
		VolumePercent:   int(max(0, volume)),
	}
}

// Start requests can omit controls already supplied on the decision request.
func (p *playRequest) inheritAudioProcessing(previous frontend.AudioProcessing) {
	if p.audioProcessing.PlexBoostDialog == nil {
		p.audioProcessing.PlexBoostDialog = previous.PlexBoostDialog
	}
	if p.audioProcessing.Loudness == nil {
		p.audioProcessing.Loudness = previous.Loudness
	}
	if p.audioProcessing.VolumePercent == 0 {
		p.audioProcessing.VolumePercent = previous.VolumePercent
	}
}

func (s *Server) applyAudioProcessing(ctx context.Context, pr *Request, p *playRequest, info frontend.MediaInfo) {
	if s.svc().trackPrefs == nil && p.audioProcessing == (frontend.AudioProcessing{}) {
		return
	}
	prefs := s.trackPreferences()
	if prefs == nil || p.audioSel < 0 || p.audioSel >= len(info.Streams) {
		return
	}
	stream := info.Streams[p.audioSel]
	if stream.Type != "audio" || stream.External {
		return
	}
	processing := p.audioProcessing
	if processing.Loudness == nil || *processing.Loudness {
		if measurement, ok := s.videoLoudness(info, p.key, stream); ok {
			processing.Measurement = &measurement
		}
	}
	filters, _ := prefs.AudioFilters(ctx, pr.User, info, frontend.TrackSelection{Audio: p.audioSel}, processing)
	p.opts.AudioFilters = filters
	if len(filters) > 0 && processing.RequestsFilters() {
		// If the original was allowed, also consider keeping its video
		// while encoding the audio. The transport and codec checks still apply.
		p.opts.DirectStream = p.opts.DirectStream || p.opts.DirectPlay
	}
}

func (s *Server) rememberStreamRequest(r *http.Request, user *frontend.Viewer, key frontend.RatingKey) {
	if s.svc().trackPrefs == nil || user == nil {
		return
	}
	for _, kind := range []string{"audio", "subtitle"} {
		q := r.URL.Query()
		v := q.Get(kind + "StreamID")
		if !q.Has(kind + "StreamID") {
			continue
		}
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			if kind == "audio" {
				continue
			}
			id = 0 // A malformed subtitle selector means None.
		}
		if id == -1 {
			if err := s.svc().trackPrefs.ForgetChoice(r.Context(), user.ID, key, kind); err != nil {
				s.log.Warn("reset stream preference", "error", err)
			}
			continue
		}
		var track *frontend.StreamInfo
		if kind == "subtitle" && id == 0 {
		} else {
			pr := FromContext(r.Context())
			binding, rerr := s.resolveIssuedStream(frontend.WithStreamServe(r.Context(), pr.Remote, ""), user, pr.ClientID, id)
			if rerr != nil {
				if !streamMiss(rerr) {
					return
				}
				continue
			}
			if binding.Key != key || binding.Info.Type != kind {
				continue
			}
			if kind == "audio" && binding.Estimated {
				// Pre-probe placeholder audio IDs carry no real track identity
				// and must not persist as a manual preference.
				continue
			}
			track = &binding.Info
		}
		// Timeline telemetry repeats the server-selected stream. Persisting
		// that echo turns a rule choice into a permanent manual veto. The
		// part-selection endpoint is an explicit command, even for the same
		// track, and Off (track == nil) must always be remembered.
		if kind == "subtitle" && r.URL.Path == "/:/timeline" && s.subtitleSelectionEcho(FromContext(r.Context()), key, track) {
			continue
		}
		// A timeline "None" from a client that was only ever sent stream
		// lists without subtitle rows (the pre-playback estimate) is the app's
		// empty menu, not a choice: saving it would veto automatic subtitles
		// for the title. Off sent through the part-selection command stays.
		if kind == "subtitle" && track == nil && r.URL.Path == "/:/timeline" && s.playIDs != nil &&
			!s.playIDs.listedSubtitles(s.playIdentityFor(FromContext(r.Context()), key), s.now()) {
			continue
		}
		// The same holds for audio: a timeline report of the track the
		// server marked selected is that pick repeated, not the viewer's.
		if kind == "audio" && r.URL.Path == "/:/timeline" && s.playIDs != nil &&
			s.playIDs.issuedSelected(s.playIdentityFor(FromContext(r.Context()), key), id, s.now()) {
			continue
		}
		if err = s.svc().trackPrefs.Remember(r.Context(), user.ID, key, kind, track); err != nil {
			s.log.Warn("save stream preference", "error", err)
		}
	}
}
func (s *Server) addProbedStreamFeatures(ctx context.Context, key frontend.RatingKey, info frontend.MediaInfo, m *model.Metadata) {
	if info.Estimated {
		return
	}
	if info.Duration > 0 {
		m.Duration = info.Duration.Milliseconds()
	}
	addMediaChapters(key, info, m)
	ranges, err := s.exp().PlaybackMarkerRanges(ctx, s.markers, key, info)
	if err != nil {
		s.log.Debug("marker provider unavailable", "error", err)
	}

	// PMS lists markers in timeline order and puts final="1" only on the
	// last credits marker (a stinger scene splits credits into several).
	sort.SliceStable(ranges, func(i, j int) bool { return ranges[i].StartMS < ranges[j].StartMS })
	lastCredits := -1
	for i, v := range ranges {
		if v.Type == "credits" {
			lastCredits = i
		}
	}
	id := int64(0)
	for i, v := range ranges {
		if v.Type != "intro" && v.Type != "credits" {
			continue
		}
		id++
		m.Marker = append(m.Marker, model.Marker{ID: id, Type: v.Type, StartTimeOffset: v.StartMS, EndTimeOffset: v.EndMS, Final: model.Ptr(v.Final && i == lastCredits)})
	}
}

func addMediaChapters(key frontend.RatingKey, info frontend.MediaInfo, m *model.Metadata) {
	partID := int64(key)
	if len(m.Media) > 0 && len(m.Media[0].Part) > 0 {
		partID = m.Media[0].Part[0].ID
	}
	for _, media := range m.Media {
		if media.Selected != nil && *media.Selected && len(media.Part) > 0 {
			partID = media.Part[0].ID
			break
		}
	}
	for i, chapter := range info.Chapters {
		c, ok := chapter.OnTimeline(info.Duration)
		if !ok {
			continue
		}
		m.Chapter = append(m.Chapter, model.Chapter{ID: tagID("chapter", strconv.FormatInt(partID, 10)+"/"+strconv.Itoa(i)+"/"+strconv.FormatInt(c.Start.Milliseconds(), 10)+"/"+strconv.FormatInt(c.End.Milliseconds(), 10)), Index: i + 1, Title: c.Title, StartTimeOffset: c.Start.Milliseconds(), EndTimeOffset: c.End.Milliseconds()})
	}
	if len(m.Chapter) > 0 {
		m.ChapterSource = "media"
	}
}

// SubtitleSource resolves cached OpenSubtitles and synchronized sidecars.
type SubtitleSource = frontend.SubtitleSidecarSource

func showLanguageMemoKey(show frontend.RatingKey) string {
	return "plex:show-language:" + strconv.FormatInt(int64(show), 10)
}

// showLanguage is a series' original language, the default an episode's
// track selection falls back to. A read request asks once per show.
func (s *Server) showLanguage(ctx context.Context, show frontend.RatingKey) string {
	lang, _ := reqmemo.Do(ctx, showLanguageMemoKey(show), func() (string, error) {
		if t, err := s.catalog().Get(ctx, show); err == nil && t != nil {
			return t.Language, nil
		}
		return "", nil
	})
	return lang
}

// resumePagePreloader is an optional playback manager hook that batch-loads
// resume records, probes, and blocklist checks for a list page.
type resumePagePreloader interface {
	PreloadResumes(context.Context, *frontend.User, []frontend.RatingKey) (context.Context, []frontend.RatingKey)
}

// preloadPageStreams preloads playback resumes, show languages, and remembered
// audio/subtitle choices for every title that will emit Stream elements on
// this render (detail items plus light list items with probed/resumed sources).
func (s *Server) preloadPageStreams(ctx context.Context, pr *Request, ts []frontend.Title, o renderOpts) context.Context {
	if pr == nil || pr.User == nil || !o.media {
		return ctx
	}
	var playable []frontend.RatingKey
	for i := range ts {
		if isPlayable(ts[i].Type) {
			playable = append(playable, ts[i].Key)
		}
	}
	var probedKeys []frontend.RatingKey
	if len(playable) > 0 && s.playback() != nil {
		if page, ok := ctx.Value(hubTitlePageKey{}).(hubTitlePage); ok && page.resumes != nil {
			for _, k := range playable {
				if page.resumes[k] {
					probedKeys = append(probedKeys, k)
				}
			}
		} else if pre, ok := s.playback().(resumePagePreloader); ok {
			ctx, probedKeys = pre.PreloadResumes(ctx, pr.User, playable)
		}
		if !reqmemo.PageSnapshot(ctx) && !o.detail && !o.detailEpisodes {
			seen := make(map[frontend.RatingKey]bool, len(probedKeys))
			for _, k := range probedKeys {
				seen[k] = true
			}
			wp, _ := s.playback().(frontend.WarmProber)
			for i := range ts {
				if !isPlayable(ts[i].Type) || seen[ts[i].Key] {
					continue
				}
				if ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, ts[i].Key); ok && ps != nil && !ps.Info.Estimated && len(ps.Info.Streams) > 0 {
					seen[ts[i].Key] = true
					probedKeys = append(probedKeys, ts[i].Key)
					continue
				}
				if wp != nil {
					if _, warm := wp.WarmProbeInfo(pr.User, s.clientCapsForKey(pr, ts[i].Key), ts[i].Key); warm {
						seen[ts[i].Key] = true
						probedKeys = append(probedKeys, ts[i].Key)
					}
				}
			}
		}
	}
	if reqmemo.PageSnapshot(ctx) {
		// A warm probe can appear after preparation or from a version slot.
		// Prime every eligible title so that transition stays in memory.
		o.detail, o.storedOnly = true, true
		parents := make(map[frontend.RatingKey]frontend.RatingKey)
		var episodes []frontend.RatingKey
		for i := range ts {
			if key := ts[i].Key; key.Kind() == frontend.KindEpisode {
				episodes = append(episodes, key)
				if key.Parent().Parent() == 0 {
					parents[key] = titleShow(&ts[i])
				}
			}
		}
		ctx = context.WithValue(ctx, streamEpisodeParentsKey{}, parents)
		if source, ok := s.host.SkipMarkers.(frontend.CachedMarkerPageReader); ok {
			ctx = source.WithCachedMarkerPage(ctx, episodes)
		}
	}
	s.preloadShowLanguages(ctx, pr, ts, o, probedKeys...)
	s.preloadTrackChoices(ctx, pr, ts, o, probedKeys...)
	return ctx
}

// preloadShowLanguages resolves, in one batch, the series of every episode
// whose streams this render selects without a language of its own. A list
// of episodes from distinct shows otherwise loaded each show on its own
// (On Deck: hundreds). Stored-only renders keep the lookup in the mirror.
func (s *Server) preloadShowLanguages(ctx context.Context, pr *Request, ts []frontend.Title, o renderOpts, probedKeys ...frontend.RatingKey) {
	if !reqmemo.Active(ctx) || s.svc().trackPrefs == nil || s.catalog() == nil || pr == nil || pr.User == nil || !o.media || (!o.detail && !o.detailEpisodes && len(probedKeys) == 0) {
		return
	}
	var readParents func(context.Context, []frontend.RatingKey) (map[frontend.RatingKey]frontend.Title, error)
	if o.storedOnly {
		if resolver, ok := s.catalog().(frontend.StoredShowParentResolver); ok {
			readParents = resolver.ResolveStoredShowParents
		} else if reader, ok := s.catalog().(frontend.CachedTitleBatchReader); ok {
			readParents = reader.CachedGetMany
		}
	} else if resolver, ok := s.catalog().(frontend.ShowParentResolver); ok {
		readParents = resolver.ResolveShowParents
	}
	if readParents == nil {
		return
	}
	var allowed map[frontend.RatingKey]bool
	if !o.detail && !o.detailEpisodes {
		allowed = make(map[frontend.RatingKey]bool, len(probedKeys))
		for _, k := range probedKeys {
			allowed[k] = true
		}
	}
	seen := map[frontend.RatingKey]bool{}
	var shows []frontend.RatingKey
	for i := range ts {
		if ts[i].Type != frontend.TypeEpisode || ts[i].Language != "" || titleShow(&ts[i]) == 0 {
			continue
		}
		if allowed != nil && !allowed[ts[i].Key] {
			continue
		}
		show := titleShow(&ts[i])
		if !seen[show] {
			seen[show] = true
			shows = append(shows, show)
		}
	}
	if len(shows) == 0 || (!o.storedOnly && len(shows) < 2) {
		return
	}
	got, err := readParents(ctx, shows)
	if err != nil && !o.storedOnly {
		return
	}
	for _, key := range shows {
		title, found := got[key]
		if !found && !o.storedOnly {
			continue
		}
		lang := title.Language
		_, _ = reqmemo.Do(ctx, showLanguageMemoKey(key), func() (string, error) { return lang, nil })
	}
}

// preloadTrackChoices keeps detailed or probed list rendering from reading
// each title's remembered audio and subtitle choices separately.
func (s *Server) preloadTrackChoices(ctx context.Context, pr *Request, ts []frontend.Title, o renderOpts, probedKeys ...frontend.RatingKey) {
	if s.svc().trackPrefs == nil || pr == nil || pr.User == nil || !o.media {
		return
	}
	var keys []frontend.RatingKey
	if o.detail || o.detailEpisodes {
		keys = make([]frontend.RatingKey, 0, len(ts))
		for _, t := range ts {
			keys = append(keys, t.Key)
		}
	} else if len(probedKeys) > 0 {
		keys = probedKeys
	}
	if len(keys) == 0 {
		return
	}
	start := time.Now()
	if scopes, ok := s.svc().trackPrefs.(frontend.PlaybackPreferenceScopePreloader); ok {
		page := make([]frontend.PlaybackPreferenceScope, 0, len(keys))
		selected := make(map[frontend.RatingKey]bool, len(keys))
		for _, key := range keys {
			selected[key] = true
		}
		for _, title := range ts {
			if selected[title.Key] && isPlayable(title.Type) {
				scope := s.trackScopeWithShow(ctx, title.Key, titleShow(&title))
				page = append(page, frontend.PlaybackPreferenceScope(scope))
			}
		}
		if err := scopes.PreloadScopes(ctx, pr.User.ID, page); err != nil {
			s.warnEnrichment(ctx, pr, "preload scoped stream preferences", start, err)
		}
	}
	start = time.Now()
	if err := s.svc().trackPrefs.PreloadChoices(ctx, pr.User.ID, keys); err != nil {
		s.warnEnrichment(ctx, pr, "preload stream preferences", start, err)
	}
}
