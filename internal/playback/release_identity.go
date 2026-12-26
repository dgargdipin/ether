package playback

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const debridPayloadPrefix = "ETHER-DEBRID/1\n"

type skipSubtitleTitleScanKey struct{}

func withSkipSubtitleTitleScan(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipSubtitleTitleScanKey{}, true)
}

func skipSubtitleTitleScan(ctx context.Context) bool {
	v, _ := ctx.Value(skipSubtitleTitleScanKey{}).(bool)
	return v
}

func seasonSplitOrderMatches(target *core.ReleaseTarget, order core.EpisodeOrder) bool {
	return target == nil || !target.SeasonSplit || target.EpisodeOrder.Normalized() == order.Normalized()
}

// payloadMatchesTitle verifies that a cached or resumed debrid payload's
// chosen file path matches the requested episode.
func payloadMatchesTitle(nzb []byte, title *core.Title) bool {
	if title == nil || title.Type != core.TypeEpisode || !bytes.HasPrefix(nzb, []byte(debridPayloadPrefix)) {
		return true
	}
	var p struct {
		OnDemand  bool                `json:"onDemand"`
		Path      string              `json:"path"`
		Target    *core.ReleaseTarget `json:"target"`
		InfoHash  string              `json:"infoHash"`
		ReleaseID string              `json:"releaseId"`
	}
	if err := json.Unmarshal(nzb[len(debridPayloadPrefix):], &p); err != nil || p.Path == "" {
		return true
	}
	if p.Target != nil && p.Target.OwnerOverride && p.Target.ExactFile != "" {
		return p.ReleaseID == core.SourceOverrideReleaseID(p.InfoHash, title.Key, p.Target.ExactFile) &&
			p.Target.MatchesExactFile(p.Path)
	}
	if !seasonSplitOrderMatches(p.Target, title.EpisodeOrder) {
		return false
	}
	season, episode := title.Season, title.Episode
	if episode <= 0 {
		return true
	}
	origSeason, origEpisode := season, episode
	absolute := playbackAbsoluteEpisode(title, season, episode)
	var valid bool
	season, episode, valid = targetEpisodeNumbers(p.Target, season, episode)
	if !valid {
		return false
	}
	if season == 0 {
		if p.Target == nil || p.Target.Season != 0 || p.Target.Episode != episode {
			return false
		}
		if !releaseparse.SpecialMatches(p.Path, title.Title, p.Target.SpecialTitles, p.Target.ShowTitles) {
			return false
		}
		actual := episode
		if p.Target.AddonSpecialEpisode > 0 {
			actual = p.Target.AddonSpecialEpisode
		}
		info := releaseparse.Parse(path.Base(strings.ReplaceAll(p.Path, "\\", "/")))
		return releaseparse.EpisodeMatches(info, 0, actual) || (len(info.Seasons) == 0 && len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && releaseparse.SpecialTitleEvidence(path.Base(strings.ReplaceAll(p.Path, "\\", "/")), title.Title, p.Target.ShowTitles...))
	}
	normPath := strings.ReplaceAll(p.Path, "\\", "/")
	baseInfo := releaseparse.Parse(path.Base(normPath))
	fullInfo := releaseparse.Parse(strings.ReplaceAll(normPath, "/", " "))
	if p.OnDemand && !title.IsAnime() && len(baseInfo.Seasons) > 0 && len(baseInfo.Episodes) > 0 &&
		addonEpisodeSeriesConflict(baseInfo.Title, title, p.Target) {
		return false
	}
	// The file's own season, else the one its nearest season folder
	// names: in a range pack "Show.S01-S05/S02/..." the whole path reads
	// as seasons 1 to 5 and would accept another season's file.
	folderSeasons := releaseparse.FolderSeasons(normPath)
	if len(baseInfo.Seasons) == 0 && len(folderSeasons) > 0 {
		baseInfo.Seasons = folderSeasons
		fullInfo.Seasons = folderSeasons
	}
	matchesEpisode := func(info core.ReleaseInfo) bool {
		req := broadcastSearchRequest(title)
		if match, targeted := releaseparse.BroadcastFileMatch(info, p.Target); targeted {
			return match && p.Target.AirDate == req.Released.UTC().Format(time.DateOnly)
		}
		if date, reason := releaseparse.BroadcastMatch(core.Release{Info: info}, req); !date.IsZero() {
			return reason == ""
		}
		if releaseparse.AbsoluteConflict(info, absolute) {
			return false
		}
		anime := p.Target != nil && p.Target.Anime
		if releaseparse.EpisodeMatchesReleaseNumbering(info, season, episode, absolute, anime) {
			return true
		}
		if p.Target != nil && p.Target.CanonicalSeason == origSeason && p.Target.CanonicalEpisode == origEpisode {
			if releaseparse.EpisodeMatches(info, origSeason, origEpisode) {
				return true
			}
			for _, n := range p.Target.Aliases {
				if releaseparse.EpisodeMatches(info, n.Season, n.Episode) {
					return true
				}
			}
		}
		if season > 0 && !info.FullSeason && releaseparse.EpisodeMatchesAirDate(info, cmp.Or(title.EpisodeAirDate, title.Released)) {
			if len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 {
				return true
			}
			if season > 1 && absolute <= 0 && len(info.Seasons) == 0 && len(info.AbsoluteEpisodes) == 0 && len(info.Episodes) == 1 && info.Episodes[0] > episode {
				return true
			}
		}
		return false
	}
	if len(baseInfo.Episodes) > 0 || len(baseInfo.AbsoluteEpisodes) > 0 || baseInfo.AirDate != "" {
		return matchesEpisode(baseInfo)
	}
	if len(fullInfo.Episodes) > 0 || len(fullInfo.AbsoluteEpisodes) > 0 || fullInfo.AirDate != "" {
		return matchesEpisode(fullInfo)
	}
	// A classic "Season 1/05 - Title.mkv" carries no episode Parse reads,
	// but its season folder still has to be the wanted season.
	if len(baseInfo.Seasons) > 0 {
		return slices.Contains(baseInfo.Seasons, season) || slices.Contains(baseInfo.Seasons, origSeason) ||
			p.Target != nil && slices.ContainsFunc(p.Target.Aliases, func(n core.EpisodeNumber) bool { return slices.Contains(baseInfo.Seasons, n.Season) })
	}
	return true
}

const playbackIdentityFailureTTL = 5 * time.Minute

type playbackIdentityKey struct {
	title   core.RatingKey
	order   core.EpisodeOrder
	release string
	name    string
	target  [sha256.Size]byte
}

type playbackIdentityFailure struct {
	until time.Time
	err   error
}

type playbackIdentityFailures struct {
	mu    sync.Mutex
	cache *lru.Cache[playbackIdentityKey, playbackIdentityFailure]
}

func identityFailureKey(title *core.Title, rel core.Release) playbackIdentityKey {
	// The same pack or release ID can be resolved to a different file target.
	target, _ := json.Marshal(rel.Target)
	return playbackIdentityKey{title.Key, title.EpisodeOrder.Normalized(), rel.ID, rel.Name, sha256.Sum256(target)}
}

func (m *Manager) rememberPlaybackIdentityFailure(key playbackIdentityKey, err error) {
	if !key.title.Valid() || key.release == "" {
		return
	}
	failures := &m.identityFailures
	failures.mu.Lock()
	defer failures.mu.Unlock()
	if failures.cache == nil {
		failures.cache = lru.New(lru.Options[playbackIdentityKey, playbackIdentityFailure]{MaxEntries: 4096})
	}
	failures.cache.Add(key, playbackIdentityFailure{m.now().Add(playbackIdentityFailureTTL), err})
}

func (m *Manager) checkCandidateIdentity(ctx context.Context, title *core.Title, rel core.Release, payload []byte) error {
	key := identityFailureKey(title, rel)
	failures := &m.identityFailures
	failures.mu.Lock()
	var previous playbackIdentityFailure
	if failures.cache != nil {
		previous, _ = failures.cache.Get(key)
	}
	failures.mu.Unlock()
	if m.now().Before(previous.until) {
		return previous.err
	}

	var reason string
	if len(payload) == 0 {
		// The shared open boundary still runs the catalogue-backed subtitle
		// and movie checks. Fresh descriptors may also supply a missing target.
		if title.Type == core.TypeEpisode {
			if _, dated := releaseparse.ReleaseBroadcastDate(rel, broadcastSearchRequest(title)); dated {
				return nil // open has the catalogue numbering and schedule check
			}
			reason = m.releaseMatchRejection(withSkipSubtitleTitleScan(ctx), rel, title)
			if reason == "torrent_target_identity" {
				return nil
			}
		}
	} else if !payloadMatchesTitle(payload, title) {
		reason = "episode_file"
	}
	err := playbackIdentityError(title, reason)
	if err != nil && ctx.Err() == nil {
		m.rememberPlaybackIdentityFailure(key, err)
	}
	return err
}

func playbackIdentityError(title *core.Title, reason string) error {
	switch {
	case reason == "":
		return nil
	case reason == releaseparse.ReasonAirDateMismatch:
		return fmt.Errorf("%w: %s", core.ErrReleaseIdentity, reason)
	case title != nil && title.Type == core.TypeMovie:
		return core.ErrReleaseIdentity
	default:
		return fmt.Errorf("%w: release does not match requested episode", core.ErrReleaseIdentity)
	}
}

type identityRejectionLogs struct {
	mu   sync.Mutex
	last *lru.Cache[string, time.Time]
}

func (m *Manager) releaseMatchesTitle(ctx context.Context, rel core.Release, title *core.Title) bool {
	return m.releaseMatchRejection(ctx, rel, title) == ""
}

func (m *Manager) releaseMatchRejection(ctx context.Context, rel core.Release, title *core.Title) string {
	reason := m.releaseIdentityRejection(ctx, rel, title)
	if reason != "" && m.log != nil && m.identityLogs.allow(rel.Name, time.Now()) {
		m.log.Info("playback: release identity rejected", "reason", reason, "release", rel.Name, "season", title.Season, "episode", title.Episode)
	}
	return reason
}

func (l *identityRejectionLogs) allow(release string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = lru.New(lru.Options[string, time.Time]{MaxEntries: 4096})
	}
	if last, ok := l.last.Get(release); ok && now.Sub(last) < time.Minute {
		return false
	}
	l.last.Add(release, now)
	return true
}

func broadcastSearchRequest(title *core.Title) core.SearchRequest {
	return core.SearchRequest{
		Type: title.Type, Season: title.Season, Episode: title.Episode,
		Released: cmp.Or(title.EpisodeAirDate, title.Released), Anime: title.IsAnime(),
		Daily: releaseparse.HasBroadcastMetadata(title),
	}
}

func (m *Manager) broadcastReleaseMatch(ctx context.Context, title *core.Title, rel core.Release) (time.Time, string) {
	if validator, ok := m.deps.Resolver.(interface {
		BroadcastReleaseMatch(context.Context, *core.Title, core.Release) (time.Time, string)
	}); ok {
		return validator.BroadcastReleaseMatch(ctx, title, rel)
	}
	return releaseparse.BroadcastMatch(rel, broadcastSearchRequest(title))
}

// releaseIdentityRejection applies the same identity constraints to fresh,
// warmed, remembered and failover choices. Unknown filename metadata is not
// proof of identity; it only permits the resolver/file selector to continue.
func (m *Manager) releaseIdentityRejection(ctx context.Context, rel core.Release, title *core.Title) string {
	if title == nil {
		return ""
	}
	if rel.Target != nil && rel.Target.OwnerOverride && rel.Target.ExactFile != "" {
		if rel.Protocol == core.ProtocolTorrent && rel.ID == core.SourceOverrideReleaseID(rel.InfoHash, title.Key, rel.Target.ExactFile) {
			return ""
		}
		return "owner_source_override"
	}
	expected := title.IDs
	if title.Type == core.TypeEpisode {
		expected = title.ShowIDs
	}
	idMatch, idConflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), expected)
	if idConflict {
		return "reported_title_id"
	}
	if title.Type == core.TypeMovie {
		if checker, ok := m.deps.Resolver.(interface {
			MovieReleaseTitleConflicts(context.Context, *core.Title, core.Release) bool
		}); ok && checker.MovieReleaseTitleConflicts(ctx, title, rel) {
			return "movie_title_mismatch"
		}
	}
	if title.Type != core.TypeEpisode {
		return ""
	}
	if rel.Target != nil && rel.Target.CrosswalkPack != nil &&
		rel.Target.EpisodeOrder.Normalized() != title.EpisodeOrder.Normalized() {
		return "episode_order"
	}
	if !seasonSplitOrderMatches(rel.Target, title.EpisodeOrder) {
		if title.EpisodeOrder.Source == core.MetadataTVDB {
			return "tvdb_season_split"
		}
		return "season_split_order"
	}
	season, episode := title.Season, title.Episode
	origSeason, origEpisode := season, episode
	absolute := playbackAbsoluteEpisode(title, season, episode)
	var valid bool
	season, episode, valid = targetEpisodeNumbers(rel.Target, season, episode)
	if !valid {
		return "invalid_target_numbering"
	}
	// Zero season denotes a special only when an episode number is known.
	// Partially hydrated titles still carry usable series/year identity.
	if season == 0 && episode > 0 {
		shows := append([]string{title.ShowTitle, title.ShowOriginalTitle}, title.ShowAlternativeTitles...)
		var siblings []string
		if rel.Target != nil {
			siblings = rel.Target.SpecialTitles
		}
		if !releaseparse.SpecialMatches(rel.Name, title.Title, siblings, shows) {
			return "special_title"
		}
	}
	info := rel.Info
	if len(info.Episodes) == 0 && !info.FullSeason && info.AirDate == "" {
		info = releaseparse.Parse(rel.Name)
	}
	date, reason := m.broadcastReleaseMatch(ctx, title, rel)
	if reason != "" {
		return reason
	}
	daily := !date.IsZero()
	if !daily && rel.Target != nil && rel.Target.SeasonSplit {
		if info.FullSeason {
			return "season_pack_number"
		}
		if info.Cour > 0 || len(info.AbsoluteEpisodes) > 0 ||
			len(info.Seasons) != 1 || info.Seasons[0] != season ||
			len(info.Episodes) != 1 || info.Episodes[0] != episode {
			return "episode_number"
		}
	}
	if !daily && episode > 0 && (len(info.Episodes) > 0 || len(info.AbsoluteEpisodes) > 0 || info.FullSeason || info.AirDate != "") {
		if info.FullSeason {
			if rel.Target != nil && rel.Target.SeasonSplit {
				return "season_pack_number"
			}
			if len(info.Seasons) > 0 {
				found := false
				for _, n := range info.Seasons {
					found = found || n == season
				}
				if !found && rel.Target != nil && rel.Target.CanonicalSeason == origSeason && rel.Target.CanonicalEpisode == origEpisode {
					for _, alias := range rel.Target.Aliases {
						for _, n := range info.Seasons {
							found = found || n == alias.Season
						}
					}
				}
				if !found {
					return "season_pack_number"
				}
			}
		} else {
			matched := releaseparse.EpisodeMatchesReleaseNumbering(info, season, episode, absolute, rel.Target != nil && rel.Target.Anime)
			if !matched && !releaseparse.AbsoluteConflict(info, absolute) && rel.Target != nil && rel.Target.BroadcastDate == "" && rel.Target.CanonicalSeason == origSeason && rel.Target.CanonicalEpisode == origEpisode {
				for _, alias := range rel.Target.Aliases {
					if releaseparse.EpisodeMatches(info, alias.Season, alias.Episode) {
						matched = true
						break
					}
				}
			}
			if !matched && season > 0 && !releaseparse.AbsoluteConflict(info, absolute) && releaseparse.EpisodeMatchesAirDate(info, cmp.Or(title.EpisodeAirDate, title.Released)) {
				if len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 {
					matched = true
				} else if season > 1 && absolute <= 0 && len(info.Seasons) == 0 && len(info.AbsoluteEpisodes) == 0 && len(info.Episodes) == 1 && info.Episodes[0] > episode {
					matched = true
				}
			}
			if !matched {
				return "episode_number"
			}
		}
	}
	if rel.Target != nil && episode > 0 &&
		(rel.Target.Episode != episode || rel.Target.Season != season) {
		return "target_number"
	}
	addonEpisode, lookupConflict := releaseparse.CompareTitleIDs(core.IDs{IMDB: rel.StremioEpisodeIMDb}, title.ShowIDs)
	if lookupConflict {
		return "addon_lookup_id"
	}
	addonEpisode = addonEpisode && season > 0
	if (rel.OpensOnDemand() || addonEpisode) && season > 0 && !title.IsAnime() && addonEpisodeSeriesConflict(info.Title, title, rel.Target) {
		return "addon_series_title"
	}
	year := releaseparse.EpisodeSeriesYear(rel.Name, rel.Info.Year)
	dailyMatch := daily && (releaseparse.TitleMatchesAny(info, title.ShowTitle, title.ShowAlternativeTitles) ||
		releaseparse.TitleMatchesAny(info, title.ShowOriginalTitle, []string{title.ShowEnglishTitle}) ||
		(rel.Target != nil && releaseparse.TitleMatchesAny(info, title.ShowTitle, rel.Target.ShowTitles)))
	if daily && !idMatch && !dailyMatch {
		return "daily_episode_identity"
	}
	if !releaseparse.SeriesYearMatches(year, title.ShowYear) {
		return "series_year"
	}
	if !daily && releaseparse.ExactNumberedEpisode(rel.Name, info, season, episode) {
		if !skipSubtitleTitleScan(ctx) && releaseparse.EpisodeSubtitleConflict(rel.Name, title, func() map[core.RatingKey][]string {
			show := title.EpisodeShowKey()
			catalog, ok := m.deps.Catalog.(interface {
				StoredEpisodeTitles(context.Context, core.RatingKey) (map[core.RatingKey][]string, error)
			})
			if !ok || show == 0 {
				return nil
			}
			titles, err := catalog.StoredEpisodeTitles(ctx, show)
			if err != nil {
				return nil
			}
			return titles
		}) {
			return "subtitle_names_another_episode"
		}
	} else if (season != 0 || episode <= 0) && year == 0 && !idMatch && !dailyMatch && !addonEpisode &&
		!releaseparse.EpisodeTitleMatches(rel.Name, title.Title) {
		return "episode_subtitle"
	}
	// Older torrent descriptors must be resolved again to acquire a current file target.
	if rel.Protocol == core.ProtocolTorrent && title.ShowYear > 0 &&
		(rel.Target == nil || rel.Target.ShowYear != title.ShowYear || rel.Target.EpisodeTitle != title.Title) {
		return "torrent_target_identity"
	}
	return ""
}

func addonEpisodeSeriesConflict(name string, title *core.Title, target *core.ReleaseTarget) bool {
	aliases := append([]string{title.ShowOriginalTitle, title.ShowEnglishTitle}, title.ShowAlternativeTitles...)
	if target != nil && len(target.ShowTitles) > 0 {
		aliases = append(aliases, target.ShowTitles...)
	}
	return releaseparse.SeriesTitleConflicts(name, title.ShowTitle, title.Countries, aliases)
}

// rememberedReleaseMatchesTitle delegates to current resolver identity rules
// when supported, including its owner-pin exemption.
func (m *Manager) rememberedReleaseMatchesTitle(ctx context.Context, rel core.Release, title *core.Title) bool {
	if checker, ok := m.deps.Resolver.(interface {
		RememberedReleaseAllowed(context.Context, *core.Title, core.Release) bool
	}); ok {
		return checker.RememberedReleaseAllowed(ctx, title, rel)
	}
	return m.releaseMatchesTitle(ctx, rel, title)
}

// Use the same known absolute number as the resolver, including season one's
// natural count. Unknown later-season counts provide no fallback evidence.
func playbackAbsoluteEpisode(title *core.Title, season, episode int) int {
	if title.AbsoluteEpisode > 0 {
		return title.AbsoluteEpisode
	}
	if season == 1 {
		return episode
	}
	return 0
}

// An owner pin is checked at use time so warm entries, persisted resume picks
// and old alternates cannot bypass a pin installed after they were created.
func (m *Manager) ownerPinAllows(s *session, releaseID string) bool {
	return m.ownerPinAllowsRequest(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.prefer}, releaseID)
}

func (m *Manager) ownerPinAllowsRequest(req core.ResolveRequest, releaseID string) bool {
	if pins, ok := m.deps.Resolver.(interface {
		PinnedReleaseID(core.ResolveRequest) string
	}); ok {
		id := pins.PinnedReleaseID(req)
		return id == "" || id == releaseID
	}
	return true
}

// HasPlaybackPin reports the owner's release selection for title visibility.
func (m *Manager) HasPlaybackPin(key core.RatingKey) bool {
	pins, ok := m.deps.Resolver.(interface{ HasPlaybackPin(core.RatingKey) bool })
	return ok && pins.HasPlaybackPin(key)
}

func pinnedOpenError(rel core.Release, err error) error {
	reason := OwnerError(err)
	if errors.Is(err, core.ErrNotAvailable) && reason == core.ErrNotAvailable.Error() {
		reason = "the media file could not be opened"
	}
	return &core.PinnedReleaseError{Release: OwnerError(errors.New(rel.Name)), Reason: reason}
}

func (m *Manager) notePinnedFailure(ctx context.Context, s *session, rel core.Release, err error) bool {
	pins, ok := m.deps.Resolver.(interface {
		NotePinnedOpenFailure(context.Context, core.ResolveRequest, string, string)
	})
	if ok && ctx.Err() == nil && !core.IsBackgroundAnalysis(ctx) && core.IndexerPurpose(ctx) != core.IndexerPurposeDetail {
		pins.NotePinnedOpenFailure(ctx, core.ResolveRequest{Title: s.title, Client: s.caps}, rel.ID, OwnerError(err))
	}
	return ok
}

// preferredRelease is the owner's preferred release (a pin with fallback)
// that applies to this session, and whether it may be tried now. Unlike a
// strict pin it never forbids another release; it only orders the first try.
func (m *Manager) preferredRelease(s *session) (string, bool) {
	if s == nil {
		return "", false
	}
	return m.preferredReleaseRequest(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.preferenceSelector()})
}

func (m *Manager) preferredReleaseRequest(req core.ResolveRequest) (string, bool) {
	if pins, ok := m.deps.Resolver.(interface {
		PreferredRelease(core.ResolveRequest) (string, bool)
	}); ok && req.Title != nil {
		return pins.PreferredRelease(req)
	}
	return "", false
}

// notePreferredOpenFailure reports to the resolver that releaseID, the
// preferred release (preferred) that this Play's resolution selected, failed
// to open, so the pin no longer reads as playing. A cancelled open, a closing
// session, an exact pick, an offline download, a provisional probe outcome,
// a detail-page probe and a background analysis report nothing. A failure markBad handled already shows on the pin
// through the blocklist. A rejection for this title, or content that is not
// this title, is a rejection; anything else is unavailable.
func (m *Manager) notePreferredOpenFailure(ctx context.Context, s *session, preferred, releaseID string, err error) {
	if preferred == "" || releaseID != preferred || s.exact || s.offlineOriginal != nil || ctx.Err() != nil || m.ctx.Err() != nil ||
		core.IndexerPurpose(ctx) == core.IndexerPurposeDetail || core.IsBackgroundAnalysis(ctx) ||
		errors.Is(err, context.Canceled) || errors.Is(err, errRuntimeMismatchDeferred) || errors.Is(err, frontend.ErrTrackSourceUnavailable) {
		return
	}
	rejected := errors.Is(err, core.ErrWrongContent)
	if permanentSourceFailure(err) {
		if !errors.Is(err, core.ErrReleaseRejected) || m.releaseBlockedLocally(releaseID) {
			return
		}
		rejected = true
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if id, _ := m.preferredRelease(s); !closed && id == releaseID {
		reason := OwnerError(err)
		m.log.InfoContext(ctx, "preferred pin failed to open", "session", s.id, "release", releaseID, "reason", reason)
		m.recordTimelineContext(ctx, s, TimelineEvent{Kind: "source_selection", Level: "warn", Message: "Preferred pin could not open", Detail: reason})
	}
	if pins, ok := m.deps.Resolver.(interface {
		NotePreferredOpenFailure(context.Context, core.ResolveRequest, string, string, bool)
	}); ok && !closed {
		pins.NotePreferredOpenFailure(ctx, core.ResolveRequest{Title: s.title, Client: s.caps}, releaseID, OwnerError(err), rejected)
	}
}

// preferenceSelector is the selector the owner's preference is looked up with:
// an Auto start that opened its release by id (bound as Auto) is still Auto,
// not an explicit pick of that release.
func (s *session) preferenceSelector() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.binding == core.SourceBindingAuto {
		return ""
	}
	return s.prefer
}

// notePreferenceLocked records the session's preference and, when the
// session plays another release, that it fell back from it for good.
// Callers hold s.mu.
func (s *session) notePreferenceLocked(pref, playing string) {
	if s.preference != pref {
		s.preference, s.preferenceFailed = pref, false
	}
	if s.preference != "" && playing != "" && playing != s.preference {
		s.preferenceFailed = true
		if !slices.Contains(s.tried, s.preference) {
			s.tried = append(s.tried, s.preference)
		}
	}
}

// untriedPreference is the eligible preferred release this session has not
// tried yet, or "". While it is set, warm and remembered sources and cached
// alternates give way so a Resolve tries the preference first. A preference
// the session tried, or fell back from, stays tried for the whole session.
func (m *Manager) untriedPreference(s *session, tried []string) string {
	id, eligible := m.preferredRelease(s)
	if id == "" || !eligible || slices.Contains(tried, id) {
		return ""
	}
	s.mu.Lock()
	done := slices.Contains(s.tried, id) || (s.preferenceFailed && s.preference == id)
	s.mu.Unlock()
	if done {
		return ""
	}
	return id
}

// preferenceGate orders stored sources around the preferred release: while it
// is untried only it may be used, and while it is inside its failure window it
// is not reused from warm, resume or cached alternates.
type preferenceGate struct{ untried, failed string }

func (g preferenceGate) blocks(releaseID string) bool {
	return (g.untried != "" && releaseID != g.untried) || (g.failed != "" && releaseID == g.failed)
}

func (m *Manager) preferenceGate(s *session, tried []string) preferenceGate {
	if id, eligible := m.preferredRelease(s); id != "" && !eligible {
		return preferenceGate{failed: id}
	}
	return preferenceGate{untried: m.untriedPreference(s, tried)}
}

// preferenceAllows reports whether releaseID may be used without first
// trying an eligible, untried preferred release, and is not a preference
// inside its failure window.
func (m *Manager) preferenceAllows(s *session, releaseID string, tried []string) bool {
	return !m.preferenceGate(s, tried).blocks(releaseID)
}

// ownerChoiceCovers reports whether this release plays under an owner pin.
func (m *Manager) ownerChoiceCovers(s *session, releaseID string) bool {
	if !m.ownerPinAllows(s, "") {
		return m.ownerPinAllows(s, releaseID)
	}
	id, _ := m.preferredRelease(s)
	return id != "" && id == releaseID
}

// Alternate file numbers are valid only for the canonical episode the resolver
// explicitly attached them to. Plain targets retain the existing checks.
func targetEpisodeNumbers(target *core.ReleaseTarget, season, episode int) (int, int, bool) {
	if target != nil && target.SeasonSplit &&
		(target.CanonicalSeason != 1 || target.CanonicalEpisode <= 1 || target.Season <= 1) {
		return season, episode, false
	}
	if target == nil || target.CanonicalEpisode <= 0 {
		return season, episode, true
	}
	if target.CanonicalSeason != season || target.CanonicalEpisode != episode || target.Episode <= 0 {
		return season, episode, false
	}
	return target.Season, target.Episode, true
}
