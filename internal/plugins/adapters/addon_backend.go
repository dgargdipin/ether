package adapters

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/stremio"
)

// An installed add-on's streams are searched like every other indexer: an
// IndexerKindAddon row in the indexer list names the add-on, and
// addonBackend is its newznab.Backend, so it gets the search cache, daily
// budgets, rate-limit pauses, rescue, de-duplication and events every
// indexer gets. Plain Stremio add-ons and Ether source plugins share this
// one path; the protocol work (ids, stream decoding) is internal/stremio's.

const (
	// skipWarnInterval throttles the skipped-streams warning per add-on.
	skipWarnInterval = time.Hour
	maxAddonResults  = 250
)

// Backend returns the search backend of an add-on indexer row
// (newznab.Options.Backend). Backends are kept per row so throttling state
// survives between searches.
func (s *StreamSources) Backend(ix config.Indexer) (newznab.Backend, error) {
	if !ix.IsAddon() || ix.Plugin == "" {
		return nil, fmt.Errorf("indexer %q: not an installed add-on", ix.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backends == nil {
		s.backends = map[string]*addonBackend{}
	}
	key := ix.ID + "\x00" + ix.Plugin
	b := s.backends[key]
	if b == nil {
		b = &addonBackend{s: s, plugin: ix.Plugin, instance: ix.ID}
		s.backends[key] = b
	}
	return b, nil
}

// SetAnimeIDs wires the anime id mapping used for add-ons that look anime
// up by Kitsu, MAL, AniList or AniDB ids.
func (s *StreamSources) SetAnimeIDs(a stremio.AnimeIDs) {
	s.mu.Lock()
	s.anime = a
	s.mu.Unlock()
}

// SetNZBClient overrides the client that downloads add-on NZBs (tests).
func (s *StreamSources) SetNZBClient(c *http.Client) {
	s.mu.Lock()
	s.nzb = c
	s.mu.Unlock()
}

// SetClientIdentity wires the server-wide request identity lookup used when
// downloading add-on NZBs.
func (s *StreamSources) SetClientIdentity(fn func() config.ClientIdentity) {
	s.mu.Lock()
	s.identity = fn
	s.mu.Unlock()
}

func (s *StreamSources) clientIdentity() config.ClientIdentity {
	s.mu.RLock()
	fn := s.identity
	s.mu.RUnlock()
	if fn == nil {
		return config.ClientIdentity{}
	}
	return fn()
}

type addonBackend struct {
	s        *StreamSources
	plugin   string
	instance string

	mu           sync.Mutex
	lastSkipWarn time.Time
	skipWarned   bool
}

var (
	_ newznab.Backend             = (*addonBackend)(nil)
	_ newznab.PurposeAwareBackend = (*addonBackend)(nil)
)

// SearchDependsOnPurpose implements newznab.PurposeAwareBackend: a hosted
// Ether source plugin is told why Ether searched (hostedSearchPurpose) and
// may answer a detail page differently from Play. An unknown record counts
// as one.
func (b *addonBackend) SearchDependsOnPurpose(ctx context.Context) bool {
	_, rec, err := b.record(ctx)
	return err != nil || (rec.Manifest.Ether != nil && rec.Manifest.Ether.Runtime.Kind == "hosted")
}

func (b *addonBackend) record(ctx context.Context) (*plugins.Manager, plugins.Record, error) {
	b.s.mu.RLock()
	mgr := b.s.mgr
	b.s.mu.RUnlock()
	if mgr == nil {
		return nil, plugins.Record{}, fmt.Errorf("add-on %s: %w", b.plugin, core.ErrSourceUnavailable)
	}
	rec, err := mgr.Get(ctx, b.plugin)
	if err != nil {
		return nil, plugins.Record{}, fmt.Errorf("add-on %s: %w", b.plugin, core.ErrSourceUnavailable)
	}
	return mgr, rec, nil
}

// streamManifest preserves implicit stream support for legacy title sources.
// A category-search source with no title declarations is search-only.
func streamManifest(man plugins.Manifest) stremio.Manifest {
	m := man.Stremio()
	if man.Ether != nil && !m.HasResource(stremio.ResourceStream) {
		if man.SearchOnlySource() {
			return m
		}
		m.Resources = append(append(stremio.Resources(nil), m.Resources...), stremio.Resource{Name: stremio.ResourceStream, Short: true})
		if len(m.Types) == 0 {
			m.Types = []string{stremio.TypeMovie, stremio.TypeSeries}
		}
	}
	return m
}

// keepRefusal names the Keep policy that refuses rec, or "": Keep never
// opens a tunnel, and half of a declared one search per window is none.
func keepRefusal(mgr *plugins.Manager, rec plugins.Record) string {
	if mgr.UsesTunnel(rec) {
		return core.KeepCoverageTunnel
	}
	if lim := parseLimits(rec.Manifest); lim.SearchPerHour == 1 || lim.Searches == 1 || lim.DailySearches == 1 {
		return core.KeepCoverageSourceLimit
	}
	return ""
}

// skipKeep reports a Keep policy refusal of rec and records its kind.
func skipKeep(ctx context.Context, mgr *plugins.Manager, rec plugins.Record) bool {
	kind := keepRefusal(mgr, rec)
	if kind != "" {
		core.NoteKeepPolicy(ctx, kind)
	}
	return kind != ""
}

// SkipKeep excludes policy refusals before any search accounting.
func (b *addonBackend) SkipKeep(ctx context.Context) bool {
	mgr, rec, err := b.record(ctx)
	return err == nil && skipKeep(ctx, mgr, rec)
}

// Search implements newznab.Backend.
func (b *addonBackend) Search(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	mgr, rec, err := b.record(ctx)
	if err != nil {
		return nil, err
	}
	if !rec.Enabled || !rec.Manifest.HasCapability(plugins.CapStreamSource) || (core.KeepWork(ctx) && skipKeep(ctx, mgr, rec)) {
		return nil, nil
	}
	if rec.Manifest.SourceScope() == "own" && (req.Category == "" || req.SourceLibrary != rec.ID) {
		return nil, nil
	}
	if req.Category != "" {
		return b.categorySearch(ctx, mgr, rec, req, reserve)
	}
	if seasonReq, look, ok := b.seasonLook(ctx, rec, req); ok {
		return b.seasonSearch(ctx, mgr, rec, req, seasonReq, look, reserve)
	}
	b.s.mu.RLock()
	anime := b.s.anime
	specials := b.s.specials
	b.s.mu.RUnlock()
	looks := stremio.LookupStreamList(ctx, streamManifest(rec.Manifest), req, anime, specials)
	if len(looks) == 0 {
		return nil, nil
	}
	var merged []core.Release
	seen := map[string]bool{}
	var totalNoHash, totalAmbiguous int
	var firstErr error
	incomplete := false
	addonFailed := false
	succeeded := 0
	for _, look := range looks {
		if len(merged) >= maxAddonResults {
			break
		}
		if err := b.s.spendSearch(ctx, rec, reserve); err != nil {
			if succeeded > 0 {
				incomplete = true
				if firstErr == nil {
					firstErr = err
				}
				slog.Default().Warn("add-on stream lookup skipped", "addon", b.plugin, "kind", look.Type, "id", look.ID, "err", err)
				break
			}
			return nil, err
		}
		call := plugins.Request{Method: http.MethodGet, Path: look.Route()}
		if rec.Manifest.Ether != nil {
			// Ether source plugins may read search hints; third-party add-ons
			// get exactly the Stremio request.
			call.Query = searchHintsForLookup(req, look)
			call.SearchPurpose = hostedSearchPurpose(ctx, rec)
		}
		resp, err := mgr.Call(ctx, rec.ID, call)
		if err != nil {
			if ctx.Err() != nil {
				b.s.noteFailure(rec.ID)
				return nil, err
			}
			incomplete = true
			addonFailed = true
			if firstErr == nil {
				firstErr = err
			}
			slog.Default().Warn("add-on stream lookup failed", "addon", b.plugin, "kind", look.Type, "id", look.ID, "err", err)
			continue
		}
		if resp.Status < 200 || resp.Status > 299 {
			he := &stremio.HTTPError{Status: resp.Status, RetryAfter: header(resp.Headers, "Retry-After")}
			if he.RateLimited() {
				rl := &newznab.RateLimitError{RetryAfter: he.RetryAfter, Err: he}
				if succeeded > 0 {
					incomplete = true
					addonFailed = true
					if firstErr == nil {
						firstErr = rl
					}
					newznab.NoteBackendRateLimit(ctx, rl)
					slog.Default().Warn("add-on stream lookup rate-limited", "addon", b.plugin, "kind", look.Type, "id", look.ID, "err", he)
					break
				}
				b.s.noteFailure(rec.ID)
				return nil, rl
			}
			incomplete = true
			addonFailed = true
			if firstErr == nil {
				firstErr = he
			}
			slog.Default().Warn("add-on stream lookup failed", "addon", b.plugin, "kind", look.Type, "id", look.ID, "err", he)
			continue
		}
		var answer stremio.StreamAnswer
		if err := json.Unmarshal(resp.Body, &answer); err != nil {
			jerr := errors.New("the add-on answered with invalid stream JSON")
			incomplete = true
			addonFailed = true
			if firstErr == nil {
				firstErr = jerr
			}
			slog.Default().Warn("add-on stream lookup failed", "addon", b.plugin, "kind", look.Type, "id", look.ID, "err", jerr)
			continue
		}
		succeeded++
		incomplete = answer.NotePartial(ctx) || incomplete
		rels, noHash, ambiguous := b.convert(ctx, rec, req, look, answer.Streams)
		totalNoHash += noHash
		totalAmbiguous += ambiguous
		for _, rel := range rels {
			if seen[rel.GUID] {
				continue
			}
			seen[rel.GUID] = true
			merged = append(merged, rel)
			if len(merged) >= maxAddonResults {
				break
			}
		}
	}
	if incomplete {
		core.NoteSearchIncomplete(ctx)
	}
	if len(merged) == 0 && firstErr != nil {
		if addonFailed {
			b.s.noteFailure(rec.ID)
		}
		return nil, firstErr
	}
	if addonFailed {
		b.s.noteFailure(rec.ID)
	}
	b.logSkipped(totalNoHash, totalAmbiguous)
	return merged, nil
}

// AnswersSeason implements newznab.SeasonBackend.
func (b *addonBackend) AnswersSeason(ctx context.Context) bool {
	_, rec, err := b.record(ctx)
	return err == nil && rec.Enabled && !rec.Manifest.SearchOnlySource() && rec.Manifest.AnswersSeason()
}

// ReadsSeason implements newznab.SeasonBackend.
func (b *addonBackend) ReadsSeason(ctx context.Context, req core.SearchRequest) bool {
	_, rec, err := b.record(ctx)
	if err != nil || !rec.Enabled || !rec.Manifest.HasCapability(plugins.CapStreamSource) {
		return false
	}
	_, _, ok := b.seasonLook(ctx, rec, req)
	return ok
}

// seasonLook is the season lookup a search inside a console season lookup
// reads instead of asking itself, for a plugin that answers whole seasons:
// only the pack search, or an episode its own lookup would ask by the
// season's own numbering with no other numbering to ask as well.
func (b *addonBackend) seasonLook(ctx context.Context, rec plugins.Record, req core.SearchRequest) (core.SearchRequest, stremio.Lookup, bool) {
	if core.SeasonLookupFrom(ctx) == nil || !rec.Manifest.AnswersSeason() || req.Type != core.TypeEpisode || req.Category != "" {
		return req, stremio.Lookup{}, false
	}
	b.s.mu.RLock()
	anime := b.s.anime
	specials := b.s.specials
	b.s.mu.RUnlock()
	looks := stremio.LookupStreamList(ctx, streamManifest(rec.Manifest), req, anime, specials)
	if len(looks) != 1 || looks[0].Season != req.Season || (req.Episode > 0 && looks[0].Episode != req.Episode) {
		return req, stremio.Lookup{}, false
	}
	seasonReq := req
	seasonReq.Episode = 0
	look, ok := stremio.LookupStreams(ctx, streamManifest(rec.Manifest), seasonReq, anime, specials)
	return seasonReq, look, ok
}

// seasonSearch answers a search inside a console season lookup for a plugin
// that answers whole seasons: the plugin is asked once for the season (look,
// with the season hint and no episode hint) and every search of the lookup
// reads that answer. The pack lookup converts it as it always has. An
// episode row converts each stream as the episode's own answer would be
// converted and keeps the releases that name this episode; the resolver then
// checks them like any other result. A failed season lookup fails every
// search of the source that reads it, but is counted once, by the search
// that made the call; nothing falls back to asking per episode. Only that
// call passes the source's pause and ramp-up check (a probe after a pause
// is the call itself); the searches that read its answer do not. Calls for
// different seasons in one lookup take that check one after another.
func (b *addonBackend) seasonSearch(ctx context.Context, mgr *plugins.Manager, rec plugins.Record, req, seasonReq core.SearchRequest, look stremio.Lookup, reserve func(context.Context, string) error) ([]core.Release, error) {
	lookup := core.SeasonLookupFrom(ctx)
	asked := false
	answer, err := lookup.Answer(ctx, b.instance+"\x00"+look.Route(), func() (any, error) {
		asked = true
		done, err := lookup.Turn(ctx, b.instance)
		if err != nil {
			return nil, err
		}
		defer done()
		var answer stremio.StreamAnswer
		err = newznab.GuardSeasonRequest(ctx, func(ctx context.Context) (int, error) {
			var err error
			answer, err = b.seasonStreams(ctx, mgr, rec, seasonReq, look, reserve)
			return len(answer.Streams), err
		})
		return answer, err
	})
	if err != nil {
		if asked || ctx.Err() != nil {
			return nil, err
		}
		core.NoteSearchIncomplete(ctx)
		return nil, newznab.SharedFailure(err)
	}
	got, _ := answer.(stremio.StreamAnswer)
	streams := got.Streams
	var out []core.Release
	seen := map[string]bool{}
	keep := func(rel core.Release) {
		if !seen[rel.GUID] && len(out) < maxAddonResults {
			seen[rel.GUID] = true
			out = append(out, rel)
		}
	}
	got.NotePartial(ctx)
	if req.Episode <= 0 {
		rels, noHash, ambiguous := b.convert(ctx, rec, req, look, streams)
		for _, rel := range rels {
			// Only a torrent or NZB pack can be targeted to every episode.
			if rel.Info.FullSeason && (rel.Protocol == core.ProtocolTorrent || rel.Protocol == core.ProtocolUsenet) {
				keep(rel)
			}
		}
		b.logSkipped(noHash, ambiguous)
		return out, nil
	}
	look.Episode, look.Packs = req.Episode, false
	// One stream at a time, so the conversion's result cap applies to this
	// episode's releases rather than to the whole season.
	for i := range streams {
		if len(out) == maxAddonResults {
			break
		}
		named, file := seasonStreamNames(rec, streams[i])
		rels, _, _ := b.convert(ctx, rec, req, look, streams[i:i+1])
		for _, rel := range rels {
			info := releaseparse.Parse(rel.Name)
			if named && (!seasonTitleMatches(info, req) || !seasonTitleMatches(releaseparse.Parse(file), req)) {
				// A file takes the requested title when converted; one
				// whose release or file name names another show is not
				// this show's.
				continue
			}
			// A stream that names its own file plays that file: the
			// file's episode decides, not a wider release name.
			if file != "" {
				if fi := releaseparse.Parse(file); len(fi.Episodes) > 0 || len(fi.AbsoluteEpisodes) > 0 || fi.FullSeason {
					info = fi
					// The row carries the file's episode identity,
					// which the resolver checks, not the release name's.
					rel.Info = withEpisodeIdentity(rel.Info, fi)
				}
			}
			if !info.FullSeason && releaseparse.EpisodeMatchesRequest(info, req) {
				lookup.NoteDerived(rel.GUID)
				keep(rel)
			}
		}
	}
	return out, nil
}

// withEpisodeIdentity is info with file's episode identity: its seasons and
// air date (when it names them), episodes, absolute episodes, pack flag and
// cour.
func withEpisodeIdentity(info, file core.ReleaseInfo) core.ReleaseInfo {
	if len(file.Seasons) > 0 {
		info.Seasons = file.Seasons
	}
	if file.AirDate != "" {
		info.AirDate = file.AirDate
	}
	info.Episodes, info.AbsoluteEpisodes = file.Episodes, file.AbsoluteEpisodes
	info.FullSeason, info.Cour, info.CourRelative = file.FullSeason, file.Cour, file.CourRelative
	return info
}

// reNumberingWord is a word of a parsed title that only numbers an episode.
var reNumberingWord = regexp.MustCompile(`(?i)^(?:s?\d+(?:[ex]\d+)*|e\d+|ep|episode)$`)

// seasonStreamNames reads what a season answer's stream says it plays: file
// is the base name of its local or remote file, or of its filename hint
// when that names a video file; named reports a local or remote file, whose conversion takes the
// requested title.
func seasonStreamNames(rec plugins.Record, st stremio.Stream) (named bool, file string) {
	var eb etherStream
	if rec.Manifest.Ether != nil {
		eb = st.PluginMetadata()
	}
	if f := strings.TrimSpace(eb.File); f != "" {
		return true, f[strings.LastIndexAny(f, `/\`)+1:]
	}
	// A filename hint decides only when it names the media file itself, not
	// an NZB, torrent or archive.
	hint := strings.TrimSpace(st.BehaviorHints.Filename)
	hint = hint[strings.LastIndexAny(hint, `/\`)+1:]
	if eb.Lazy || !nzb.IsVideoExt(hint[strings.LastIndexByte(hint, '.')+1:]) {
		return false, ""
	}
	return false, hint
}

// seasonTitleMatches reports a name naming no show (only numbers, as in
// "S01E02.mkv" or "02.mkv") or one of the requested show's titles.
func seasonTitleMatches(info core.ReleaseInfo, req core.SearchRequest) bool {
	if !slices.ContainsFunc(strings.Fields(info.Title), func(w string) bool { return !reNumberingWord.MatchString(w) }) {
		return true
	}
	for _, t := range append([]string{req.Title, req.OriginalTitle, req.EnglishTitle}, req.AlternativeTitles...) {
		if t != "" && releaseparse.TitleMatches(info, t) {
			return true
		}
	}
	return false
}

// seasonStreams asks the plugin for a season once.
func (b *addonBackend) seasonStreams(ctx context.Context, mgr *plugins.Manager, rec plugins.Record, req core.SearchRequest, look stremio.Lookup, reserve func(context.Context, string) error) (stremio.StreamAnswer, error) {
	if err := b.s.spendSearch(ctx, rec, reserve); err != nil {
		return stremio.StreamAnswer{}, err
	}
	resp, err := mgr.Call(ctx, rec.ID, plugins.Request{Method: http.MethodGet, Path: look.Route(), Query: searchHintsForLookup(req, look), SearchPurpose: hostedSearchPurpose(ctx, rec)})
	if err == nil && (resp.Status < 200 || resp.Status > 299) {
		he := &stremio.HTTPError{Status: resp.Status, RetryAfter: header(resp.Headers, "Retry-After")}
		if he.RateLimited() {
			err = &newznab.RateLimitError{RetryAfter: he.RetryAfter, Err: he}
		} else {
			err = he
		}
	}
	var answer stremio.StreamAnswer
	if err == nil && json.Unmarshal(resp.Body, &answer) != nil {
		err = errors.New("the add-on answered with invalid stream JSON")
	}
	if err != nil {
		b.s.noteFailure(rec.ID)
		if ctx.Err() == nil {
			slog.Default().Warn("add-on season lookup failed", "addon", b.plugin, "kind", look.Type, "id", look.ID, "err", err)
		}
		return stremio.StreamAnswer{}, err
	}
	return answer, nil
}

type etherStream = stremio.PluginStreamMetadata

// directStreamName prefers the release name, then the stream title. File
// streams can fall back to the file's basename, and lazy streams to Name.
func directStreamName(st stremio.Stream, eb etherStream) string {
	file := strings.TrimSpace(eb.File)
	fallback := strings.TrimSpace(st.Name)
	if file != "" {
		fallback = file[strings.LastIndexAny(file, `/\`)+1:]
	}
	return cmp.Or(strings.TrimSpace(eb.ReleaseName), strings.TrimSpace(st.Title), fallback)
}

func directAddonRelease(name string, size int64, cat int, guid string, languages []string) core.Release {
	rel := core.Release{Name: name, Size: size, Category: cat, Info: releaseparse.Parse(name), Protocol: "direct", GUID: guid}
	rel.Info.Languages = stremio.MergeStreamLanguages(rel.Info.Languages, languages)
	return rel
}

func (s *StreamSources) addonFileIdentity(ctx context.Context, rec plugins.Record, file string) (string, int64, error) {
	if rec.Manifest.RuntimeKind() == "remote" {
		f, err := s.validateRemoteFile(ctx, rec.ID, file)
		return f.full, 0, err
	}
	resolved, info, err := s.validateLocalFile(ctx, rec.ID, file)
	if err != nil {
		return "", 0, err
	}
	return resolved, info.Size(), nil
}

// convert turns an answer into releases in the add-on's order. Ordinary
// streams go through stremio.Convert; an Ether plugin's lazy and local-file
// streams become direct releases opened at play time.
func (b *addonBackend) convert(ctx context.Context, rec plugins.Record, req core.SearchRequest, look stremio.Lookup, streams []stremio.Stream) ([]core.Release, int, int) {
	origin := ""
	if u, err := stremio.NormalizeURL(rec.SourceURL); err == nil {
		origin = stremio.Origin(u)
	}
	ordinary := make([]stremio.Stream, 0, len(streams))
	ordinaryAt := make([]int, 0, len(streams))
	direct := map[int]core.Release{}
	for i := range streams {
		st := streams[i]
		var eb etherStream
		if rec.Manifest.Ether != nil {
			eb = st.PluginMetadata()
		}
		if eb.Lazy || strings.TrimSpace(eb.File) != "" {
			eb.ReleaseName = directStreamName(st, eb)
			if rel, ok := b.s.directRelease(ctx, rec, req, eb); ok {
				direct[i] = rel
			}
			continue
		}
		ordinary = append(ordinary, st)
		ordinaryAt = append(ordinaryAt, i)
	}
	conv := stremio.Convert(ordinary, req, look, stremio.ConvertOptions{Origin: origin, Instance: b.instance, PluginMetadata: rec.Manifest.Ether != nil})
	byStream := map[int]core.Release{}
	for j, rel := range conv.Releases {
		src := ordinaryAt[conv.Source[j]]
		if rec.Manifest.Ether != nil {
			rel.PluginStream = true
		}
		if rel.StreamURL != "" {
			rel.PlaybackPluginName = rec.Name
		}
		rel.TitleIDs = req.IDs
		rel.TitleIDsEchoed = true
		byStream[src] = rel
	}
	for i, rel := range direct {
		byStream[i] = rel
	}
	out := make([]core.Release, 0, len(byStream))
	for i := range streams {
		if rel, ok := byStream[i]; ok {
			out = append(out, rel)
		}
	}
	return out, conv.SkippedNoHash, conv.SkippedAmbiguous
}

func (b *addonBackend) logSkipped(noHash, ambiguous int) {
	if noHash == 0 && ambiguous == 0 {
		return
	}
	now := time.Now()
	b.mu.Lock()
	throttled := b.skipWarned && now.Sub(b.lastSkipWarn) < skipWarnInterval
	if !throttled {
		b.lastSkipWarn, b.skipWarned = now, true
	}
	b.mu.Unlock()
	level := slog.LevelWarn
	if throttled {
		level = slog.LevelDebug
	}
	slog.Default().Log(context.Background(), level, "add-on streams skipped without a usable torrent, NZB or HTTP link",
		"addon", b.plugin, "skippedNoHash", noHash, "skippedAmbiguous", ambiguous)
}

// ResolveTorrent implements newznab.Backend: add-on results already carry
// their info hash and magnet.
func (b *addonBackend) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	if r.InfoHash == "" {
		return r, fmt.Errorf("add-on release %q has no info hash: %w", r.Name, core.ErrReleaseRejected)
	}
	return r, nil
}

// FetchNZB implements newznab.Backend for an add-on's Usenet streams,
// exactly as for an add-on entered on the Indexers page.
func (b *addonBackend) FetchNZB(ctx context.Context, r core.Release, reserve func(context.Context, string) error) ([]byte, error) {
	mgr, rec, err := b.record(ctx)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(r.GUID, newznab.PluginSearchNZBRoutePrefix) {
		return b.fetchSearchNZB(ctx, mgr, rec, r, reserve)
	}
	origin := ""
	if u, err := stremio.NormalizeURL(rec.SourceURL); err == nil {
		origin = stremio.Origin(u)
	}
	return stremio.FetchNZBWithIdentity(ctx, b.s.nzbClient(), origin, b.instance, b.s.clientIdentity(), r, func(ctx context.Context, kind string) error {
		if err := reserve(ctx, kind); err != nil {
			return err
		}
		return b.s.spendGrab(ctx, rec.ID)
	})
}

func (s *StreamSources) nzbClient() *http.Client {
	s.mu.RLock()
	c := s.nzb
	s.mu.RUnlock()
	if c != nil {
		return c
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nzb == nil {
		s.nzb = stremio.DefaultNZBClient()
	}
	return s.nzb
}

// hostedSearchPurpose reads only Ether's internal context. Hosted runtimes
// deliver it outside query parameters, which other plugin routes can accept
// from clients.
func hostedSearchPurpose(ctx context.Context, rec plugins.Record) string {
	if rec.Manifest.Ether == nil || rec.Manifest.Ether.Runtime.Kind != "hosted" {
		return ""
	}
	switch purpose := core.IndexerPurpose(ctx); purpose {
	case core.IndexerPurposePlayback, core.IndexerPurposeDetail, core.IndexerPurposeWarmup, core.IndexerPurposeAvailability, core.IndexerPurposeKeep:
		return purpose
	case core.IndexerPurposeOther:
		return ""
	default:
		return "unknown"
	}
}

func searchHints(req core.SearchRequest) map[string]string {
	q := map[string]string{}
	if req.ManualQuery != "" {
		q["title"] = req.ManualQuery
	} else if req.Title != "" {
		q["title"] = req.Title
	}
	if req.Year > 0 {
		q["year"] = strconv.Itoa(req.Year)
	}
	if req.Season > 0 || (req.Type == core.TypeEpisode && req.Episode > 0) {
		q["season"] = strconv.Itoa(req.Season)
	}
	if req.Episode > 0 {
		q["episode"] = strconv.Itoa(req.Episode)
	}
	if req.IDs.IMDB != "" {
		q["imdbId"] = req.IDs.IMDB
	}
	if req.IDs.TMDB > 0 {
		q["tmdbId"] = strconv.FormatInt(req.IDs.TMDB, 10)
	}
	return q
}

func searchHintsForLookup(req core.SearchRequest, look stremio.Lookup) map[string]string {
	q := searchHints(req)
	if req.Type == core.TypeEpisode && look.Season >= 0 && look.Episode > 0 && !look.Packs {
		q["season"] = strconv.Itoa(look.Season)
		q["episode"] = strconv.Itoa(look.Episode)
	}
	return q
}

func header(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// directRelease builds the release of an Ether plugin's lazy or local-file
// stream. Its GUID carries what FetchNZB needs to open it at play time.
func (s *StreamSources) directRelease(ctx context.Context, rec plugins.Record, req core.SearchRequest, eb etherStream) (core.Release, bool) {
	name := directStreamName(stremio.Stream{}, eb)
	file := strings.TrimSpace(eb.File)
	if name == "" {
		return core.Release{}, false
	}
	cat := 2000
	if req.Type != core.TypeMovie {
		cat = 5000
	}
	rel := directAddonRelease(name, eb.Size, cat, "", eb.Languages)
	rel.TitleIDs, rel.TitleIDsEchoed = req.IDs, true
	switch {
	case file != "":
		resolved, _, err := s.addonFileIdentity(ctx, rec, file)
		if err != nil {
			return core.Release{}, false
		}
		// A file in an owner-granted folder is this title: name it so and
		// rank it first even when it is named plainly.
		if rel.Info.Title == "" || (req.Title != "" && !releaseparse.TitleMatches(rel.Info, req.Title)) {
			rel.Info.Title = req.Title
		}
		if rel.Info.Year == 0 && req.Year > 0 {
			rel.Info.Year = req.Year
		}
		if req.Type == core.TypeEpisode {
			if len(rel.Info.Seasons) == 0 && req.Season > 0 {
				rel.Info.Seasons = []int{req.Season}
			}
			if len(rel.Info.Episodes) == 0 && req.Episode > 0 {
				rel.Info.Episodes = []int{req.Episode}
			}
		}
		rel.PubDate = s.now()
		rel.Grabs = 1_000_000
		rel.GUID = fmt.Sprintf("plugin:%s:file:%s", rec.ID, resolved)
	case eb.Lazy:
		id := strings.TrimSpace(eb.ID)
		if id == "" {
			return core.Release{}, false
		}
		rel.GUID = fmt.Sprintf("plugin:%s:lazy:%s", rec.ID, id)
	}
	return rel, true
}

// directStream reads a direct release's GUID back: the plugin, and the
// lazy stream id or the file path.
func directStream(guid string) (plugin, kind, ref string, ok bool) {
	if !core.IsPluginStreamGUID(guid) {
		return "", "", "", false
	}
	rest, _ := strings.CutPrefix(guid, "plugin:")
	for _, k := range []string{":lazy:", ":file:"} {
		if i := strings.Index(rest, k); i > 0 {
			return rest[:i], strings.Trim(k, ":"), rest[i+len(k):], true
		}
	}
	return "", "", "", false
}

// ExpandAddonIndexers is the indexer list the running search manager
// searches: the owner's rows and one row per installed plugin that serves
// streams (an Ether source plugin, or a Stremio add-on installed from
// Plugins with its streams on), in the one search order. Plugin rows are
// never saved as indexers: the plugin is their configuration and
// placed holds only their priority (config.Config.PluginIndexers); an
// unplaced plugin is searched after every placed row.
func ExpandAddonIndexers(ctx context.Context, mgr *plugins.Manager, rows []config.Indexer, placed []config.PluginIndexer) []config.Indexer {
	var recs []plugins.Record
	if mgr != nil {
		recs, _ = mgr.List(ctx)
	}
	return OrderSourceRows(rows, PluginSourceRows(recs, placed, false))
}

// PluginSourceRows are the indexer rows of installed plugins that serve
// streams, with their placed priority. withOff also lists sources that are
// switched off (the plugin, or its streams role), disabled, so the console
// can show them in place; the search manager never gets those.
func PluginSourceRows(recs []plugins.Record, placed []config.PluginIndexer, withOff bool) []config.Indexer {
	prio := make(map[string]int, len(placed))
	for _, p := range placed {
		prio[p.Plugin] = p.Priority
	}
	var out []config.Indexer
	for _, r := range recs {
		on := r.Enabled && r.Manifest.HasCapability(plugins.CapStreamSource)
		if !on && (!withOff || !slices.Contains(r.Manifest.AddonRoles(), plugins.CapStreamSource)) {
			continue
		}
		p, ok := prio[r.ID]
		if !ok {
			p = config.UnplacedPluginPriority
		}
		out = append(out, config.Indexer{
			ID: config.PluginIndexerID(r.ID), Name: r.Name, Kind: config.IndexerKindAddon, Plugin: r.ID,
			URL: r.SourceURL, Protocol: "torrent", Enabled: on, Priority: p, OwnLibrary: r.Manifest.SourceScope() == "own",
		})
	}
	return out
}

// OrderSourceRows is the owner's rows (saved add-on rows dropped) and the
// plugin rows in search order: ascending priority, an owner row before a
// plugin row of equal priority, and otherwise the order given.
func OrderSourceRows(rows, pluginRows []config.Indexer) []config.Indexer {
	out := make([]config.Indexer, 0, len(rows)+len(pluginRows))
	for _, ix := range rows {
		if !ix.IsAddon() {
			out = append(out, ix)
		}
	}
	out = append(out, pluginRows...)
	slices.SortStableFunc(out, func(a, b config.Indexer) int { return cmp.Compare(a.Priority, b.Priority) })
	return out
}
