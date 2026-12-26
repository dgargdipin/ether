package stremio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const (
	movieCategory = 2000
	tvCategory    = 5000
	// maxResults bounds the streams converted from one answer; addons
	// answer popular titles with a few hundred, best first.
	maxResults = 250
	// maxTrackers bounds the trackers carried into a magnet. Debrid
	// services resolve cached torrents by hash; trackers only help the
	// rare uncached add.
	maxTrackers = 8
	// manifestTTL is how long a fetched manifest's served types are reused.
	manifestTTL = time.Hour
	// skipWarnInterval throttles the skipped-streams warning: at most one
	// per Backend (hence per addon host) in the window.
	skipWarnInterval = time.Hour
)

// Backend is a newznab.Backend for one Stremio addon: the indexer Client
// keeps budgets, the result cache, rate-limit pauses and events around it.
type Backend struct {
	base   *url.URL
	client *http.Client
	svc    *Service
	// instance is the configured indexer's id: two addons configured on
	// the same host never share HTTP or Usenet release identities.
	instance string

	mu           sync.Mutex
	manifest     *Manifest
	manifestAt   time.Time
	now          func() time.Time
	lastSkipWarn time.Time
	skipWarned   bool
}

var _ newznab.Backend = (*Backend)(nil)

// Service builds and keeps one Backend per configured addon, so a
// backend's manifest survives between searches.
type Service struct {
	client   *http.Client
	nzb      *http.Client
	anime    AnimeIDs
	specials SpecialEpisodes
	identity func() config.ClientIdentity
	sealer   config.FieldSealer

	animeOnce sync.Once
	mu        sync.Mutex
	backends  map[string]*Backend
}

// AnimeIDs maps a TMDB request to an anime database id (Kitsu, MAL,
// AniList, AniDB) for addons that look anime up only by those ids.
// Implemented by *animemap.Service.
type AnimeIDs interface {
	Lookup(ctx context.Context, req core.SearchRequest, db string) (id int64, episode int, ok bool, err error)
}

// Options configure a Service.
type Options struct {
	// Client talks to the owner-configured addon (20 s timeout when nil).
	Client *http.Client
	// NZBClient downloads the NZB files of Usenet streams. Its transport
	// must be a safefetch guard: only the addon's own origin may be a
	// private address. Nil builds one.
	NZBClient *http.Client
	// Anime maps TMDB ids to anime database ids; nil loads the community
	// mapping lazily, the first time an addon needs it.
	Anime AnimeIDs
	// Specials maps catalogue season zero to IMDb numbering; nil skips IMDb specials.
	Specials SpecialEpisodes
	// ClientIdentity returns the current server-wide request identity rules
	// for NZB downloads; nil uses Ether's honest default.
	ClientIdentity func() config.ClientIdentity
	// SubtitleSealer protects per-stream subtitle URLs before releases are cached.
	SubtitleSealer config.FieldSealer
}

// NewService returns a Service. client nil uses a default client with a
// 20 s timeout.
func NewService(client *http.Client) *Service {
	return NewServiceWithOptions(Options{Client: client})
}

// NewServiceWithOptions returns a Service built from o.
func NewServiceWithOptions(o Options) *Service {
	if o.Client == nil {
		o.Client = egress.Client(egress.CapStremio, defaultTimeout)
	}
	if o.NZBClient == nil {
		o.NZBClient = (&safefetch.Guard{}).Client(egress.Client(egress.CapStremio, nzbTimeout))
	}
	return &Service{client: o.Client, nzb: o.NZBClient, anime: o.Anime, specials: o.Specials, identity: o.ClientIdentity, sealer: o.SubtitleSealer, backends: map[string]*Backend{}}
}

// SetClientIdentity updates the request-identity lookup used for NZB downloads.
func (s *Service) SetClientIdentity(fn func() config.ClientIdentity) {
	s.mu.Lock()
	s.identity = fn
	s.mu.Unlock()
}

func (s *Service) clientIdentity() config.ClientIdentity {
	s.mu.Lock()
	fn := s.identity
	s.mu.Unlock()
	if fn == nil {
		return config.ClientIdentity{}
	}
	return fn()
}

// animeIDs returns the anime id map, creating the default one on first use.
func (s *Service) animeIDs() AnimeIDs {
	s.animeOnce.Do(func() {
		if s.anime == nil {
			s.anime = animemap.New(animemap.Options{})
		}
	})
	return s.anime
}

// Backend returns the backend for an addon indexer (newznab.Options.Backend).
func (s *Service) Backend(cfg config.Indexer) (newznab.Backend, error) {
	base, err := BaseURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("indexer %q: %w", cfg.Name, err)
	}
	key := cfg.ID + "\x00" + base.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.backends[key]
	if b == nil {
		b = &Backend{base: base, client: s.client, svc: s, instance: cfg.ID, now: time.Now}
		s.backends[key] = b
	}
	return b, nil
}

// Test checks that the addon at cfg.URL can be searched.
func (s *Service) Test(ctx context.Context, cfg config.Indexer) error {
	_, err := FetchManifest(ctx, s.client, cfg.URL)
	return err
}

// Search implements newznab.Backend. Movies are looked up by id and
// episodes by id, season and episode (lookupIDs: IMDb, else TMDB, else a
// mapped anime database id, plus bounded release aliases); a season-level
// request (Episode 0) asks for the season's first episode and keeps
// whole-season packs. Titles the addon cannot be asked about, and
// show-level requests, have no answer. A title the addon could not be
// asked about only because its manifest cannot be read is an error.
func (b *Backend) Search(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	switch req.Type {
	case core.TypeMovie:
	case core.TypeEpisode, core.TypeSeason:
		if req.Season < 0 || (req.Season == 0 && (req.Type != core.TypeEpisode || req.Episode <= 0)) {
			return nil, nil
		}
	default:
		return nil, nil
	}
	looks, err := b.lookupIDs(ctx, req)
	if err != nil {
		if rl := rateLimited(err); rl != nil {
			return nil, rl
		}
		if ctx.Err() == nil {
			core.NoteSearchIncomplete(ctx)
			slog.Default().Warn("stremio: manifest not read, title not asked", "host", b.base.Host, "err", err)
		}
		return nil, err
	}
	if len(looks) == 0 {
		return nil, nil
	}
	var merged []core.Release
	seen := map[string]bool{}
	var totalNoHash, totalAmbiguous int
	var firstErr error
	incomplete := false
	succeeded := 0
	for _, look := range looks {
		if len(merged) >= maxResults {
			break
		}
		if err := reserve(ctx, "hit"); err != nil {
			if succeeded > 0 {
				incomplete = true
				if firstErr == nil {
					firstErr = err
				}
				slog.Default().Warn("stremio: stream lookup skipped", "host", b.base.Host, "kind", look.kind, "id", look.id, "err", err)
				break
			}
			return nil, err
		}
		var answer StreamAnswer
		err := getJSON(ctx, b.client, b.base, "/stream/"+look.kind+"/"+url.PathEscape(look.id)+".json", maxStreams, &answer)
		if core.KeepWork(ctx) {
			outcome := err
			var he *httpError
			if errors.As(err, &he) && he.status >= 500 && !(he.status == http.StatusServiceUnavailable && he.retry != "") {
				outcome = errors.Join(core.ErrSourceUnavailable, err)
			}
			if settle := newznab.FinishBackendLookup(ctx, outcome); settle != nil {
				return nil, errors.Join(err, settle)
			}
		}
		if err != nil {
			if rl := rateLimited(err); rl != nil {
				if succeeded > 0 {
					incomplete = true
					if firstErr == nil {
						firstErr = rl
					}
					newznab.NoteBackendRateLimit(ctx, rl)
					slog.Default().Warn("stremio: stream lookup rate-limited", "host", b.base.Host, "kind", look.kind, "id", look.id, "err", err)
					break
				}
				return nil, rl
			}
			if ctx.Err() != nil {
				return nil, err
			}
			incomplete = true
			if firstErr == nil {
				firstErr = err
			}
			slog.Default().Warn("stremio: stream lookup failed", "host", b.base.Host, "kind", look.kind, "id", look.id, "err", err)
			continue
		}
		succeeded++
		if answer.NotePartial(ctx) {
			incomplete = true
		}
		rels, skippedNoHash, skippedAmbiguous := convertWith(answer.Streams, req, look.packs, convertOptions{
			lookupID: look.id, origin: b.origin(), instance: b.instance, season: look.season, entryEpisode: look.entryEpisode, specialEpisode: look.specialEpisode,
			subtitleSealer: b.svc.sealer,
		})
		totalNoHash += skippedNoHash
		totalAmbiguous += skippedAmbiguous
		for _, rel := range rels {
			if seen[rel.GUID] {
				continue
			}
			seen[rel.GUID] = true
			merged = append(merged, rel)
			if len(merged) >= maxResults {
				break
			}
		}
	}
	if incomplete {
		core.NoteSearchIncomplete(ctx)
	}
	if len(merged) == 0 && firstErr != nil {
		return nil, firstErr
	}
	b.logSkipped(totalNoHash, totalAmbiguous)
	return merged, nil
}

// rateLimited is err as a rate limit when the addon asked Ether to wait,
// else nil.
func rateLimited(err error) *newznab.RateLimitError {
	var he *httpError
	if errors.As(err, &he) && (he.status == http.StatusTooManyRequests || he.status == http.StatusServiceUnavailable && he.retry != "") {
		return &newznab.RateLimitError{RetryAfter: he.retry, Err: err}
	}
	return nil
}

// logSkipped warns about skipped streams (no usable torrent, NZB or HTTP
// link, or conflicting hashes) at most once per skipWarnInterval per
// Backend; later searches inside the window are demoted to Debug. Only
// the host is logged: the addon URL can carry credentials in its path or
// query.
func (b *Backend) logSkipped(skippedNoHash, skippedAmbiguous int) {
	if skippedNoHash == 0 && skippedAmbiguous == 0 {
		return
	}
	now := b.now()
	b.mu.Lock()
	throttled := b.skipWarned && now.Sub(b.lastSkipWarn) < skipWarnInterval
	if !throttled {
		b.lastSkipWarn, b.skipWarned = now, true
	}
	b.mu.Unlock()
	if throttled {
		slog.Default().Debug("stremio: streams skipped without a usable torrent, NZB or HTTP link", "host", b.base.Host, "skippedNoHash", skippedNoHash, "skippedAmbiguous", skippedAmbiguous)
		return
	}
	slog.Default().Warn("stremio: streams skipped without a usable torrent, NZB or HTTP link", "host", b.base.Host, "skippedNoHash", skippedNoHash, "skippedAmbiguous", skippedAmbiguous)
}

// currentManifest is the addon's manifest, fetched at most hourly. One
// that cannot be refreshed stays in use; the error is why there is none.
func (b *Backend) currentManifest(ctx context.Context) (*Manifest, error) {
	b.mu.Lock()
	m, at := b.manifest, b.manifestAt
	b.mu.Unlock()
	if m == nil || b.now().Sub(at) > manifestTTL {
		var fetched Manifest
		mctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := getJSON(mctx, b.client, b.base, "/manifest.json", maxManifest, &fetched)
		cancel()
		if err == nil && !fetched.Valid() && len(fetched.Resources) == 0 {
			// Such as an error object. Some addons leave out their id, so
			// resources alone are enough.
			err = fmt.Errorf("stremio: %s did not answer with an addon manifest", b.base.Host)
		}
		if err != nil {
			if m != nil {
				return m, nil
			}
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				// Only the manifest's own time ran out. Reported as any
				// other failed request, not as the search's deadline.
				err = fmt.Errorf("stremio: %s: manifest request timed out", b.base.Host)
			}
			return nil, err
		}
		b.mu.Lock()
		b.manifest, b.manifestAt, m = &fetched, b.now(), &fetched
		b.mu.Unlock()
	}
	return m, nil
}

// ResolveTorrent implements newznab.Backend. Every addon result already
// carries its info hash and magnet.
func (b *Backend) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	if r.InfoHash == "" {
		return r, fmt.Errorf("stremio: %q has no info hash: %w", r.Name, core.ErrReleaseRejected)
	}
	return r, nil
}

// stream is the part of a Stremio stream object Ether reads.
type stream struct {
	Name          string        `json:"name"`
	Title         string        `json:"title"`
	Description   string        `json:"description"`
	InfoHash      string        `json:"infoHash"`
	FileIdx       *int          `json:"fileIdx"`
	URL           string        `json:"url"`
	NZBURL        string        `json:"nzbUrl"`
	Sources       []string      `json:"sources"`
	BehaviorHints behaviorHints `json:"behaviorHints"`
	Subtitles     []Subtitle    `json:"subtitles"`
	// Ether is the optional per-stream block of an Ether source plugin
	// (read by internal/plugins/adapters).
	Ether json.RawMessage `json:"ether,omitempty"`
	// ReleaseLabel is supplied by the Ether adapter when the stream has a
	// separate video filename. It keeps the add-on's release identity.
	ReleaseLabel string `json:"-"`
}

// behaviorHints is the part of a stream's behaviorHints Ether reads.
type behaviorHints struct {
	Cached       *bool  `json:"cached"`
	Filename     string `json:"filename"`
	VideoSize    int64  `json:"videoSize"`
	BingeGroup   string `json:"bingeGroup"`
	ProxyHeaders struct {
		Request map[string]string `json:"request"`
	} `json:"proxyHeaders"`
}

// guidSuffix is the per-file part of a release GUID: the file index when
// the addon gives one, else the requested episode for series.
func guidSuffix(s *stream, req core.SearchRequest, packs bool) string {
	switch {
	case packs:
		return ""
	case s.FileIdx != nil && *s.FileIdx >= 0:
		return "/" + strconv.Itoa(*s.FileIdx)
	case req.Type != core.TypeMovie:
		return fmt.Sprintf("/s%de%d", req.Season, req.Episode)
	}
	return ""
}

// convertOptions carry what conversion needs beyond the streams.
type convertOptions struct {
	// origin is the addon's own scheme://host[:port], the one private
	// address its stream URLs may reach.
	origin string
	// instance identifies the configured addon in HTTP and NZB GUIDs.
	instance string
	lookupID string
	season   int
	// entryEpisode is the episode number inside the anime database entry
	// the addon was asked for (0 for IMDb and TMDB lookups).
	entryEpisode   int
	specialEpisode int
	// sources, when set, receives the index of the stream each release
	// came from.
	sources        *[]int
	downloadsOnly  bool
	pluginMetadata bool
	subtitleSealer config.FieldSealer
}

// convertWith turns addon streams into releases, best first as the addon
// ordered them:
//
//   - a stream labelled with an info hash (its fields, or a play link
//     route that names one: links.go) is a torrent Ether streams through
//     its own debrid accounts. Its HTTP link, when it has one, is kept as
//     the release's StreamURL so a server without a debrid account can
//     still play the addon's own resolution of it;
//   - otherwise a stream with an nzbUrl (or a url that is an NZB
//     download) is a Usenet release. A separate play link is kept as its
//     StreamURL in the same way, for a server without a Usenet provider;
//   - otherwise a stream with an HTTP(S) url is an HTTP stream (an addon's
//     own resolver or CDN link), read with range requests.
//
// External links, YouTube ids and the rest have nothing Ether can stream.
// skippedNoHash counts only streams discarded for having none of those
// (after the pure name/pack filters, so the count does not change which
// releases come out); streams with conflicting hash labels count
// separately as skippedAmbiguous, and duplicate skipped streams (same
// chosen name, URL and GUID suffix) count at most once. The count walks
// every stream, but only the first maxResults valid ones become releases.
func convertWith(streams []stream, req core.SearchRequest, packs bool, opts convertOptions) (out []core.Release, skippedNoHash, skippedAmbiguous int) {
	out = make([]core.Release, 0, min(len(streams), maxResults))
	seen := make(map[string]bool, len(streams))
	seenSkipped := make(map[string]bool, len(streams))
	var movieLookup core.IDs
	if req.Type == core.TypeMovie {
		movieLookup = streamLookupIDs(opts.lookupID)
		movieLookup.TVDB = 0
	}
	var episodeIMDb string
	if id, _, episodic := strings.Cut(opts.lookupID, ":"); req.Type == core.TypeEpisode && req.Episode > 0 && !packs && episodic && strings.HasPrefix(id, "tt") {
		episodeIMDb = imdbID(id)
	}
	var httpEpisodeLookup core.IDs
	if req.Type == core.TypeEpisode && !packs && req.Season > 0 && req.Episode > 0 {
		httpEpisodeLookup = episodeRouteIDs(opts.lookupID, req)
	}
	aliases := append([]string{req.OriginalTitle, req.EnglishTitle}, req.AlternativeTitles...)
	for i := range streams {
		prepared, languages := prepareStream(streams[i], opts.pluginMetadata)
		s := &prepared
		text := s.Description
		if text == "" {
			text = s.Title
		}
		if text == "" {
			// Some add-ons put the release only in the stream's name,
			// which is otherwise their label.
			text = s.Name
		}
		torrent, file := names(text, s.BehaviorHints.Filename)
		var name string
		if packs {
			if !isSeasonPack(torrent, cmp.Or(opts.season, req.Season)) {
				continue
			}
			name = torrent
		} else if name = pickName(req, file, torrent); name == "" {
			if episodeIMDb == "" || req.Season == 0 {
				continue
			}
		}
		if req.Type == core.TypeEpisode && req.Season > 0 && !req.Anime && !packs && req.Episode > 0 {
			fileInfo := releaseparse.Parse(file)
			if file != "" && !releaseparse.EpisodeNumberingUnknown(fileInfo) {
				labelInfo := releaseparse.Parse(name)
				// An HTTP-only stream answering an episode lookup is the one
				// file the addon chose for that episode, whatever the folder
				// or file name says. The title checks below still apply.
				httpPack := httpEpisodeLookup != (core.IDs{}) && addonPackCoversRequest(fileInfo, req) && httpOnlyStream(s)
				if httpPack && !httpEpisodeLabelsMatch(req, aliases, torrent, s.ReleaseLabel) {
					continue
				}
				if (!httpPack && !releaseparse.EpisodeMatchesRequest(fileInfo, req)) ||
					releaseparse.SeriesTitleConflicts(fileInfo.Title, req.Title, nil, aliases) ||
					releaseparse.SeriesTitleConflicts(labelInfo.Title, req.Title, nil, aliases) {
					continue
				}
				if !releaseparse.EpisodeMatchesRequest(labelInfo, req) {
					name = file
				}
			}
		}
		hash, idx, ambiguous := streamTorrent(s)
		if s.FileIdx == nil && idx >= 0 {
			// The play link can supply the file index when the stream omits it.
			s.FileIdx = &idx
		}
		streamURL, nzbURL := httpLink(s.URL), httpLink(s.NZBURL)
		if nzbURL == "" && hash == "" {
			if link := nzbFromURL(s.URL); link != "" {
				nzbURL, streamURL = link, "" // an NZB download is not video
			}
		}
		if ambiguous || (hash == "" && nzbURL == "" && (streamURL == "" || packs)) {
			key := name + "\x00" + s.URL + "\x00" + guidSuffix(s, req, packs)
			if ambiguous {
				key = "ambiguous\x00" + key
			}
			if !seenSkipped[key] {
				seenSkipped[key] = true
				if ambiguous {
					skippedAmbiguous++
				} else {
					skippedNoHash++
				}
			}
			continue
		}
		if (opts.downloadsOnly && hash == "" && nzbURL == "") || len(out) == maxResults {
			continue
		}
		size := s.BehaviorHints.VideoSize
		if size <= 0 {
			size = parseSize(text)
		}
		rel := core.Release{
			Name:     name,
			FileName: file,
			Size:     size,
			Seeders:  parseSeeders(text),
			Info:     describe(name, file, torrent),
			Category: movieCategory,
		}
		if req.Type != core.TypeMovie {
			rel.Category = tvCategory
		}
		if req.Type == core.TypeEpisode && req.Season == 0 {
			var keep bool
			rel, keep = specialRelease(rel, req, file, torrent, opts.specialEpisode)
			if !keep {
				continue
			}
		}
		rel.Info.Languages = streamLanguages(rel.Info.Languages, s.Name+"\n"+s.Title+"\n"+s.Description)
		rel.Info.Languages = MergeStreamLanguages(rel.Info.Languages, languages)
		rel.Info = entryEpisodeIdentity(rel.Info, req, opts.entryEpisode)
		if req.Type == core.TypeEpisode && req.Season > 0 && !req.Anime {
			if releaseparse.SeriesTitleConflicts(rel.Info.Title, req.Title, nil, aliases) ||
				(s.ReleaseLabel != "" && releaseparse.SeriesTitleConflicts(releaseparse.Parse(s.ReleaseLabel).Title, req.Title, nil, aliases)) {
				continue
			}
			if !packs && req.Episode > 0 {
				if !releaseparse.EpisodeNumberingUnknown(rel.Info) && !rel.Info.FullSeason && !releaseparse.EpisodeMatchesRequest(rel.Info, req) {
					continue
				}
			}
		}
		rel.Name = cmp.Or(s.ReleaseLabel, rel.Name)
		if req.AnimeEpisode() && torrent != rel.Name && torrent != file {
			rel.TorrentName = torrent
		}
		name = rel.Name
		rel.StremioMovieLookup = movieLookup
		rel.StremioEpisodeIMDb = episodeIMDb
		if rel.Name == "" {
			rel.Name = req.Title
			name = rel.Name
		}
		labels := s.Name + "\n" + s.Title + "\n" + s.Description
		rel.DebridCached, rel.DebridUncached = debridHints(labels)
		rel.PlainAddonStream = len(s.BehaviorHints.ProxyHeaders.Request) == 0
		rel.StreamUncached = (s.BehaviorHints.Cached != nil && !*s.BehaviorHints.Cached) || uncachedLabel.MatchString(labels)
		switch {
		case hash != "":
			rel.GUID = "btih:" + hash + guidSuffix(s, req, packs)
			rel.Protocol = core.ProtocolTorrent
			rel.InfoHash = hash
			if req.Type == core.TypeMovie && s.FileIdx != nil {
				rel.Target = &core.ReleaseTarget{FileIndex: s.FileIdx}
			}
			rel.MagnetURL = newznab.MagnetFor(hash, cmp.Or(torrent, name), streamTrackers(s))
			if streamURL != "" && !packs {
				rel.StreamURL, rel.StreamHeaders, rel.StreamOrigin = streamURL, s.requestHeaders(), opts.origin
			}
		case nzbURL != "":
			rel.GUID = "nzb:" + opts.instance + ":" + linkIdentity(name, size, nzbURL, s, req)
			rel.Protocol = core.ProtocolUsenet
			rel.NZBURL = nzbURL
			if !packs && !rel.Info.FullSeason && rel.Target == nil && req.Type == core.TypeEpisode && req.Episode > 0 &&
				(isSeasonPack(torrent, cmp.Or(opts.season, req.Season)) || (s.FileIdx != nil && *s.FileIdx >= 0)) {
				rel.Target = &core.ReleaseTarget{Season: req.Season, Episode: req.Episode}
			}
			if streamURL != "" && streamURL != nzbURL && !packs {
				rel.StreamURL, rel.StreamHeaders, rel.StreamOrigin = streamURL, s.requestHeaders(), opts.origin
			}
		default:
			rel.GUID = "http:" + opts.instance + ":" + linkIdentity(name, size, streamURL, s, req)
			rel.Protocol = core.ProtocolHTTP
			rel.StreamURL, rel.StreamHeaders, rel.StreamOrigin = streamURL, s.requestHeaders(), opts.origin
			if httpEpisodeLookup != (core.IDs{}) && addonPackCoversRequest(rel.Info, req) {
				// The route identifies the episode served by the HTTP link.
				// Check every supplied label before filling in its numbers.
				if !httpEpisodeLabelsMatch(req, aliases, torrent, file, s.ReleaseLabel) {
					continue
				}
				rel.StremioHTTPEpisodeLookup = httpEpisodeLookup
				rel.Info.FullSeason = false
				rel.Info.Seasons = []int{req.Season}
				rel.Info.Episodes = []int{req.Episode}
				rel.Info.AbsoluteEpisodes = nil
			}
			if size > 0 && name != req.Title {
				// An add-on can move this stream to a new media host when
				// it reissues the URL. Keep a host-independent match key.
				rel.AddonStream = &core.AddonStreamRef{Identity: linkIdentity(name, size, "", s, req)}
			}
		}
		if seen[rel.GUID] {
			continue
		}
		if !packs && opts.subtitleSealer != nil {
			rel.AddonSubtitles = streamSubtitles(s.Subtitles, opts)
		}
		seen[rel.GUID] = true
		out = append(out, rel)
		if opts.sources != nil {
			*opts.sources = append(*opts.sources, i)
		}
	}
	return out, skippedNoHash, skippedAmbiguous
}

// episodeRouteIDs checks the series route before taking episode numbers
// from it. Alias routes may use another numbering for the same episode.
func episodeRouteIDs(id string, req core.SearchRequest) core.IDs {
	parts := strings.Split(id, ":")
	if len(parts) != 3 && len(parts) != 4 {
		return core.IDs{}
	}
	at := len(parts) - 2
	season, seasonErr := strconv.Atoi(parts[at])
	episode, episodeErr := strconv.Atoi(parts[at+1])
	if seasonErr != nil || episodeErr != nil || season <= 0 || episode <= 0 {
		return core.IDs{}
	}
	if season != req.Season || episode != req.Episode {
		numbers := core.ReleaseInfo{Seasons: []int{season}, Episodes: []int{episode}}
		if !releaseparse.EpisodeMatchesRequest(numbers, req) {
			return core.IDs{}
		}
	}
	ids := streamLookupIDs(strings.Join(parts[:at], ":"))
	if _, conflict := releaseparse.CompareTitleIDs(ids, req.IDs); conflict {
		return core.IDs{}
	}
	return ids
}

func httpEpisodeLabelsMatch(req core.SearchRequest, aliases []string, labels ...string) bool {
	for _, label := range labels {
		if label == "" {
			continue
		}
		info := releaseparse.Parse(label)
		if releaseparse.SeriesTitleConflicts(info.Title, req.Title, nil, aliases) {
			return false
		}
		if info.FullSeason {
			if !addonPackCoversRequest(info, req) {
				return false
			}
		} else if !releaseparse.EpisodeNumberingUnknown(info) && !releaseparse.EpisodeMatchesRequest(info, req) {
			return false
		}
	}
	return true
}

// addonPackCoversRequest reports whether info is a season pack that includes
// the requested season and, when it lists episodes, the requested episode.
func addonPackCoversRequest(info core.ReleaseInfo, req core.SearchRequest) bool {
	return req.Type == core.TypeEpisode && req.Season > 0 && req.Episode > 0 && info.FullSeason &&
		(len(info.Seasons) == 0 || slices.Contains(info.Seasons, req.Season)) &&
		(len(info.Episodes) == 0 || slices.Contains(info.Episodes, req.Episode))
}

// httpOnlyStream reports whether a stream carries an HTTP media URL and
// neither a torrent nor an NZB, so conversion can only make it an HTTP release.
func httpOnlyStream(s *stream) bool {
	if hash, idx, ambiguous := streamTorrent(s); hash != "" || idx >= 0 || ambiguous {
		return false
	}
	return httpLink(s.URL) != "" && httpLink(s.NZBURL) == "" && nzbFromURL(s.URL) == ""
}

func streamSubtitles(subtitles []Subtitle, opts convertOptions) []core.AddonSubtitle {
	if len(subtitles) == 0 {
		return nil
	}
	var tracks []core.AddonSubtitle
	seen := map[[2]string]bool{}
	for _, sub := range subtitles {
		if len(tracks) == 16 {
			break
		}
		link, lang := httpLink(sub.URL), langtag.Normalize(sub.Lang)
		key := [2]string{link, lang}
		if link == "" || len(link) > 4096 || lang == "" || seen[key] {
			continue
		}
		ref, err := opts.subtitleSealer.SealField(opts.origin+"\n"+lang+"\n"+link, core.AddonSubtitleSealContext)
		if err != nil {
			continue
		}
		seen[key] = true
		tracks = append(tracks, core.AddonSubtitle{Language: lang, Reference: ref, Forced: sub.Forced})
	}
	return tracks
}

// streamLookupIDs records the provider ID actually sent on a stream route.
func streamLookupIDs(id string) core.IDs {
	if strings.HasPrefix(id, "tt") {
		return core.IDs{IMDB: imdbID(id)}
	}
	provider, value, _ := strings.Cut(id, ":")
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return core.IDs{}
	}
	switch provider {
	case "tmdb":
		return core.IDs{TMDB: n}
	case "tvdb":
		return core.IDs{TVDB: n}
	default:
		return core.IDs{}
	}
}

// imdbID normalises an IMDb id to "tt" + digits, or "".
func imdbID(id string) string {
	id = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "tt")
	if id == "" || len(id) > 10 {
		return ""
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return "tt" + id
}

// streamHash merges the hashes a stream labels explicitly: its infoHash
// field, its URL and its sources. Distinct labels conflict: ambiguous
// reports it and "" wins, rather than a guess — a conflict is not an
// absence, so callers can count it apart from a merely missing hash.
// Uma fonte rotulada internamente em conflito (ambiguous) também impõe
// "" — mesmo com um hash válido em outra fonte.
// Valores inválidos, sim, são ausência e não bloqueiam um hash válido.
// Unlabelled hex in names, titles, descriptions or file names never counts.
func streamHash(s *stream) (hash string, ambiguous bool) {
	hash, _, ambiguous = streamTorrent(s)
	return hash, ambiguous
}

// streamTorrent is streamHash plus the file index the stream's URL route
// names (-1 when none). A hash at the end of behaviorHints.bingeGroup
// (bingeTorrent) is only a fallback: it is used when nothing else labels
// the stream and never makes a labelled stream ambiguous.
func streamTorrent(s *stream) (hash string, idx int, ambiguous bool) {
	urlHash, urlIdx, urlAmbiguous := urlTorrent(s.URL)
	if urlAmbiguous {
		return "", -1, true
	}
	srcHash, srcAmbiguous := hashFromSources(s.Sources)
	if srcAmbiguous {
		return "", -1, true
	}
	hash = newznab.NormalizeInfoHash(s.InfoHash)
	for _, candidate := range []string{urlHash, srcHash} {
		if candidate == "" {
			continue
		}
		if hash != "" && candidate != hash {
			return "", -1, true
		}
		hash = candidate
	}
	if hash == "" {
		hash = bingeTorrent(s)
	}
	idx = -1
	if hash != "" && urlHash == hash {
		idx = urlIdx
	}
	return hash, idx, false
}

// magnetValues parses a magnet URI's query, tolerating unescaped junk in
// other parameters (same tolerance as newznab.InfoHashFromMagnet).
func magnetValues(magnet string) url.Values { return newznab.MagnetValues(magnet) }

// hashFromMagnet extracts the v1 info hash from a magnet URI's
// xt=urn:btih: parameters. ambiguous reports two or more distinct valid
// hashes inside the same magnet; invalid xt values are absence.
func hashFromMagnet(magnet string) (hash string, ambiguous bool) {
	if !strings.HasPrefix(strings.ToLower(magnet), "magnet:") {
		return "", false
	}
	for _, xt := range magnetValues(magnet)["xt"] {
		if lower := strings.ToLower(xt); strings.HasPrefix(lower, "urn:btih:") {
			candidate := newznab.NormalizeInfoHash(xt[len("urn:btih:"):])
			if candidate == "" {
				continue
			}
			if hash != "" && candidate != hash {
				return "", true
			}
			hash = candidate
		}
	}
	return hash, false
}

// magnetTrackers extracts a magnet URI's tr= announce URLs.
func magnetTrackers(magnet string) []string {
	if !strings.HasPrefix(strings.ToLower(magnet), "magnet:") {
		return nil
	}
	var out []string
	for key, values := range magnetValues(magnet) {
		if !strings.EqualFold(key, "tr") {
			continue
		}
		for _, tr := range values {
			if tr = strings.TrimSpace(tr); tr != "" {
				out = append(out, tr)
			}
		}
	}
	return out
}

// streamMagnets collects every original magnet a stream carries: its URL
// itself, a ?magnet= query value, or a magnet among its sources.
func streamMagnets(s *stream) []string {
	var magnets []string
	raw := strings.TrimSpace(s.URL)
	if strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		magnets = append(magnets, raw)
	} else if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		for key, values := range u.Query() {
			if strings.EqualFold(key, "magnet") {
				magnets = append(magnets, values...)
			}
		}
	}
	for _, source := range s.Sources {
		if source = strings.TrimSpace(source); strings.HasPrefix(strings.ToLower(source), "magnet:") {
			magnets = append(magnets, source)
		}
	}
	return magnets
}

// hashFromSources reads "dht:<hash>" sources and magnet sources.
// ambiguous reports an internal conflict — between sources, or inside a
// single magnet source — distinguishing it from absence ("", false):
// invalid values are absence and never make a source ambiguous.
func hashFromSources(sources []string) (hash string, ambiguous bool) {
	for _, source := range sources {
		source = strings.TrimSpace(source)
		var candidate string
		if strings.HasPrefix(strings.ToLower(source), "dht:") {
			candidate = newznab.NormalizeInfoHash(source[len("dht:"):])
		} else {
			var magnetAmbiguous bool
			candidate, magnetAmbiguous = hashFromMagnet(source)
			if magnetAmbiguous {
				return "", true
			}
		}
		if candidate == "" {
			continue
		}
		if hash != "" && candidate != hash {
			return "", true
		}
		hash = candidate
	}
	return hash, false
}

// hashFromURL reads a magnet URL, explicit hash query fields (including a
// magnet carried in ?magnet=) or a known add-on route (links.go).
// ambiguous reports an internal conflict within the URL itself (e.g.
// ?info_hash=A&info_hash=B, or a magnet with two distinct xt hashes),
// distinguishing it from absence ("", false): invalid values are absence.
// Arbitrary hexadecimal URL values may be credentials or opaque IDs, not
// torrent identities.
func hashFromURL(raw string) (hash string, ambiguous bool) {
	hash, _, ambiguous = urlTorrent(raw)
	return hash, ambiguous
}

// urlTorrent is hashFromURL plus the file index the route names (-1 when
// none). A named query hash wins over the path; the path's file index is
// kept only when its hash agrees.
func urlTorrent(raw string) (hash string, idx int, ambiguous bool) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		hash, ambiguous = hashFromMagnet(raw)
		return hash, -1, ambiguous
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", -1, false
	}
	for key, values := range u.Query() {
		switch strings.ToLower(key) {
		case "infohash", "info_hash", "hash", "btih":
			for _, value := range values {
				if candidate := newznab.NormalizeInfoHash(value); candidate != "" {
					if hash != "" && candidate != hash {
						return "", -1, true
					}
					hash = candidate
				}
			}
		case "magnet":
			for _, value := range values {
				candidate, magnetAmbiguous := hashFromMagnet(value)
				if magnetAmbiguous {
					return "", -1, true
				}
				if candidate != "" {
					if hash != "" && candidate != hash {
						return "", -1, true
					}
					hash = candidate
				}
			}
		}
	}
	m := pathTorrent(u.EscapedPath())
	if hash != "" {
		if m.hash == hash {
			return hash, m.idx, false
		}
		return hash, -1, false
	}
	return m.hash, m.idx, m.ambiguous
}

// videoExt reports whether a file name ends in a video container.
func videoExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv", ".mp4", ".m4v", ".avi", ".ts", ".m2ts", ".mov", ".wmv", ".webm", ".mpg", ".mpeg":
		return true
	}
	return false
}

// names splits a stream's text into the torrent name and the video file's
// name (without directories or extension). Addons put the torrent name on
// the first line and, for a file inside a pack, the file's path on the
// next; statistics lines (seeders, size, source, languages) follow.
func names(text, filename string) (torrent, file string) {
	for _, line := range strings.Split(text, "\n") {
		if isStatsLine(line) {
			continue
		}
		if line = trimDecoration(line); line == "" {
			continue
		}
		if torrent == "" {
			torrent = line
			continue
		}
		if file == "" && videoExt(line) {
			file = line
		}
	}
	if filename != "" {
		file = filename
	}
	if file != "" {
		file = path.Base(strings.ReplaceAll(file, "\\", "/"))
		if videoExt(file) {
			file = strings.TrimSuffix(file, path.Ext(file))
		}
	}
	if torrent != "" && videoExt(torrent) {
		if file == "" {
			file = strings.TrimSuffix(path.Base(torrent), path.Ext(torrent))
		}
		torrent = strings.TrimSuffix(torrent, path.Ext(torrent))
	}
	return torrent, file
}

// trimDecoration removes the emoji and symbols addons lead lines with
// ("📂 Name", "📄 file.mkv").
func trimDecoration(line string) string {
	line = strings.TrimSpace(line)
	return strings.TrimSpace(strings.TrimLeftFunc(line, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '[' && r != '('
	}))
}

// isStatsLine reports an addon's statistics or flags line.
func isStatsLine(line string) bool {
	for _, marker := range []string{"👤", "💾", "⚙️", "⚙", "🔎", "🌐", "🌎", "🔗", "📦", "🇬🇧"} {
		if strings.Contains(line, marker) {
			return true
		}
	}
	// A line of only flags or separators.
	return strings.IndexFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0
}

// pickName chooses the name that describes the video best: the file's own
// name when it identifies the title (and episode), else the torrent's. A
// file in a pack names its episode and its own quality; a foreign-language
// torrent name often names neither.
func pickName(req core.SearchRequest, file, torrent string) string {
	score := func(name string) int {
		if name == "" {
			return -1
		}
		info := releaseparse.Parse(name)
		n := 0
		if releaseparse.TitleMatches(info, req.Title) || (req.OriginalTitle != "" && releaseparse.TitleMatches(info, req.OriginalTitle)) {
			n += 4
		} else {
			for _, alt := range req.AlternativeTitles {
				if releaseparse.TitleMatches(info, alt) {
					n += 4
					break
				}
			}
		}
		if req.Type != core.TypeMovie && req.Episode > 0 && releaseparse.EpisodeMatchesRequest(info, req) {
			n += 2
		}
		if info.Height > 0 {
			n++
		}
		return n
	}
	fs, ts := score(file), score(torrent)
	switch {
	case fs < 0 && ts < 0:
		return ""
	case fs >= ts:
		return file
	default:
		return torrent
	}
}

// describe parses name and fills the quality facts it lacks from the other
// of the stream's names: a pack's episode file often carries only the
// episode, its torrent name the resolution, source, codecs and group.
func describe(name, file, torrent string) core.ReleaseInfo {
	info := releaseparse.Parse(name)
	other := torrent
	if name == torrent {
		other = file
	}
	if other == "" || other == name {
		return info
	}
	o := releaseparse.Parse(other)
	if info.Height == 0 {
		info.Height = o.Height
	}
	if info.Source == core.SourceUnknown {
		info.Source = o.Source
	}
	if info.VideoCodec == "" {
		info.VideoCodec = o.VideoCodec
	}
	if info.AudioCodec == "" {
		info.AudioCodec, info.Channels = o.AudioCodec, o.Channels
	}
	if info.Channels == "" {
		info.Channels = o.Channels
	}
	if info.Year == 0 {
		info.Year = o.Year
	}
	if info.Group == "" {
		info.Group = o.Group
	}
	if info.Edition == "" {
		info.Edition = o.Edition
	}
	if len(info.Languages) == 0 {
		info.Languages = o.Languages
	}
	info.HDR10 = info.HDR10 || o.HDR10
	info.DolbyVision = info.DolbyVision || o.DolbyVision
	info.Atmos = info.Atmos || o.Atmos
	info.Proper = info.Proper || o.Proper
	info.Repack = info.Repack || o.Repack
	return info
}

// isSeasonPack reports a torrent name covering the whole of season.
func isSeasonPack(name string, season int) bool {
	if name == "" {
		return false
	}
	info := releaseparse.Parse(name)
	if len(info.Episodes) > 0 {
		return false
	}
	if info.FullSeason {
		return true
	}
	for _, s := range info.Seasons {
		if s == season {
			return true
		}
	}
	return false
}

var (
	seedersRe = regexp.MustCompile(`👤\s*([\d,.]+)`)
	sizeRe    = regexp.MustCompile(`(?i)💾\s*([\d.,]+)\s*([KMGT]?)i?B\b`)
)

func parseSeeders(text string) int {
	m := seedersRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.NewReplacer(",", "", ".", "").Replace(m[1]))
	return n
}

func parseSize(text string) int64 {
	m := sizeRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	return releaseparse.ParseSize(m[1] + " " + m[2] + "B")
}

// streamTrackers returns the announce URLs carried into the generated
// magnet: the tr= of every original magnet (URL, ?magnet= or sources)
// plus the stream's "tracker:" sources, deduplicated and capped at
// maxTrackers. Without an original magnet it is exactly trackers(sources).
func streamTrackers(s *stream) []string {
	var out []string
	add := func(tr string) {
		tr = strings.TrimSpace(tr)
		if tr == "" || len(out) == maxTrackers {
			return
		}
		for _, x := range out {
			if x == tr {
				return
			}
		}
		out = append(out, tr)
	}
	for _, magnet := range streamMagnets(s) {
		for _, tr := range magnetTrackers(magnet) {
			add(tr)
		}
	}
	for _, tr := range trackers(s.Sources) {
		add(tr)
	}
	return out
}

// trackers returns the announce URLs of a stream's "tracker:" sources.
func trackers(sources []string) []string {
	var out []string
	for _, s := range sources {
		if tr, ok := strings.CutPrefix(s, "tracker:"); ok && tr != "" {
			out = append(out, tr)
			if len(out) == maxTrackers {
				break
			}
		}
	}
	return out
}

// hintRe matches a debrid service tag with its availability marker:
// "[RD+]" and "[RD download]", "[TB⚡]" and "[TB⬇️]", "RD ⏳". Torrentio and
// Comet tag Debrid-Link as DL and Offcloud as OC.
var hintRe = regexp.MustCompile(`(?i)\b(RD|TB|AD|PM|DL|OC|TR|TI|TRN|Torrin)\s*(\+|⚡|download|⬇|⏳)`)

var hintKinds = map[string]string{
	"RD": config.DebridRealDebrid,
	"TB": config.DebridTorBox,
	"AD": config.DebridAllDebrid,
	"PM": config.DebridPremiumize,
	"DL": config.DebridDebridLink,
	"OC": config.DebridOffcloud,
	"TR": config.DebridTorrin, "TI": config.DebridTorrin, "TRN": config.DebridTorrin, "TORRIN": config.DebridTorrin,
}

var uncachedLabel = regexp.MustCompile(`(?i)(⏳|⬇|❌\s*not ready|\b(?:uncached|not cached)\b|\b(?:TR|TRN|Torrin|ND|NzbDAV|TorBox|AllDebrid|RealDebrid|Premiumize)\s+download\b)`)

// debridHints reads provider-specific markers in an add-on’s formatted labels.
func debridHints(text string) (cached, uncached []string) {
	for _, idx := range hintRe.FindAllStringSubmatchIndex(text, -1) {
		tag, marker := strings.ToUpper(text[idx[2]:idx[3]]), text[idx[4]:idx[5]]
		if tag == "DL" && idx[2] > 0 && (text[idx[2]-1] == '-' || text[idx[2]-1] == '.') {
			continue // "WEB-DL+", "WEB.DL ⬇": a source tag, not Debrid-Link
		}
		kind := hintKinds[tag]
		switch marker {
		case "+", "⚡":
			if !contains(cached, kind) {
				cached = append(cached, kind)
			}
		default:
			if !contains(uncached, kind) {
				uncached = append(uncached, kind)
			}
		}
	}
	return cached, uncached
}
