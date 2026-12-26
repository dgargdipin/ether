// Package extras lists and resolves trailers and other clips attached to
// catalogue titles (Plex "Extras" and Cinema Trailers).
//
// TMDB only gives YouTube/Vimeo keys, which official Plex apps cannot
// play. Server playback of these videos uses a yt-dlp-compatible resolver
// command. Clients with YouTube embeds can opt in to listing YouTube trailers
// and teasers for playback on the device.
package extras

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plexextra"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// SourceCommand marks an Extra whose TMDB video is resolved by the owner's command.
const SourceCommand = "command"

// SourcePlexDiscover marks an Extra whose direct MP4 comes from Plex Discover.
const SourcePlexDiscover = "plex_discover"

// SourceClientYouTube marks a YouTube clip offered for client playback only.
const SourceClientYouTube = "client_youtube"

// MaxExtras caps how many extras one title advertises.
const MaxExtras = 10

// Extra is one clip attached to a title.
type Extra struct {
	Key         core.RatingKey // KindExtra
	ParentKey   core.RatingKey
	ParentTitle string
	Title       string
	Subtype     string // Plex subtype: trailer, teaser, clip, featurette, behindTheScenes
	ExtraType   int    // Plex numeric extra type (1 = trailer)
	Site        string // YouTube, Vimeo (command source)
	SiteKey     string // site-specific video id
	DiscoverKey string // <parentHex>/<extraID> (Plex Discover source)
	Language    string // ISO 639-1
	Official    bool
	PublishedAt time.Time
	Size        int // vertical resolution when known
	Duration    time.Duration
	Source      string // SourcePlexDiscover, SourceCommand or SourceClientYouTube
	// What the source reports about the listed media, "" or 0 when it does
	// not (Plex Discover reports them; TMDB videos do not).
	Container   string // mp4
	VideoCodec  string // h264
	AudioCodec  string // aac
	BitrateKbps int

	identity      string // registry identity (collision detection)
	lookupExpires time.Time
	partial       bool // fetched while a listing source was unavailable
}

// IsTrailer reports whether the extra can serve as a Cinema Trailer.
func (e Extra) IsTrailer() bool { return e.Subtype == "trailer" || e.Subtype == "teaser" }

// Resolved is a playable location for an extra.
type Resolved struct {
	URL               string // direct media URL (video when AudioURL is set)
	AudioURL          string // optional separate audio input
	Headers           map[string]string
	Expires           time.Time
	Container         string
	commandResolution *string // identity of the cached command result
}

// Input returns the ffmpeg input.
func (r Resolved) Input() string { return r.URL }

// VideoProvider is the TMDB videos surface the service needs
// (*tmdb.Client satisfies it).
type VideoProvider interface {
	MovieVideos(ctx context.Context, id int64, lang string) ([]tmdb.Video, error)
	TVVideos(ctx context.Context, id int64, lang string) ([]tmdb.Video, error)
	SeasonVideos(ctx context.Context, tvID int64, season int, lang string) ([]tmdb.Video, error)
	EpisodeVideos(ctx context.Context, tvID int64, season, episode int, lang string) ([]tmdb.Video, error)
}

// CommandRunner runs the resolver command and returns its stdout. Tests
// substitute a fake; the default is exec without a shell.
type CommandRunner func(ctx context.Context, name string, args []string) ([]byte, error)

// Options are the extras service dependencies.
type Options struct {
	OperatorPolicy operatorpolicy.Policy
	DB             *sql.DB // optional durable list/item metadata cache
	ThemeFFmpeg    func() string
	ThemeShow      func(context.Context, core.RatingKey) (*core.Title, error) // local metadata for publication checks
	TrailerTools   func() (ffmpeg, ffprobe string)
	CacheDir       string
	CacheHTTP      *http.Client // optional injected transport for trailer downloads
	Videos         VideoProvider
	Discover       DiscoverProvider
	Config         func() config.Extras
	Logger         *slog.Logger
	Now            func() time.Time
	CacheTTL       time.Duration // list cache; default 7d
	EmptyCacheTTL  time.Duration // verified-empty list cache; default 24h (capped at CacheTTL)
	ColdWait       time.Duration // bounded wait on single-item ColdDetail miss; default 900ms (<0 disables)
	Runner         CommandRunner
	LookPath       func(string) (string, error)
	ToolsDir       string
	Downloader     *Downloader
}

type listEntry struct {
	extras  []Extra
	expires time.Time
}

type listFlight struct {
	done   chan struct{}
	extras []Extra
	err    error
}

type listPublication struct {
	mu     sync.Mutex // serializes publication of this key to both cache tiers
	active int
	latest uint64 // guarded by Service.mu
}

// Service lists, registers and resolves extras. Safe for concurrent use.
type Service struct {
	policy           operatorpolicy.Policy
	db               *sql.DB
	themeCtx         context.Context
	themeCancel      context.CancelFunc
	themeFFmpeg      func() string
	themeCurrentShow func(context.Context, core.RatingKey) (*core.Title, error)
	trailerTools     func() (ffmpeg, ffprobe string)
	themeWG          sync.WaitGroup
	themeMu          sync.Mutex
	themeEvictMu     sync.Mutex
	themeWait        time.Duration
	themeFlights     map[*themeFlight]struct{}
	themeRetry       map[themeInputs]time.Time
	themeBotUntil    time.Time
	themeBotStep     time.Duration
	cacheDir         string
	cacheHTTP        *http.Client
	cacheMu          sync.Mutex
	cacheDownloadMu  sync.Mutex
	cacheFlightsMu   sync.Mutex
	cacheFlightsWG   sync.WaitGroup
	cacheFlights     map[string]*trailerFill
	trailerPictures  map[string]*trailerPicture
	pictureJobs      int
	downloadTrailers bool
	videos           VideoProvider
	discover         DiscoverProvider
	cfgFn            func() config.Extras
	log              *slog.Logger
	now              func() time.Time
	ttl              time.Duration
	emptyTTL         time.Duration
	coldWait         time.Duration
	runner           CommandRunner
	look             func(string) (string, error)
	downloader       *Downloader

	listWG           sync.WaitGroup
	listClosed       bool
	listFlights      map[string]*listFlight
	listPublications map[string]*listPublication
	mu               sync.Mutex
	registry         map[core.RatingKey]Extra
	lists            map[string]listEntry
	resolved         map[string]Resolved
}

const (
	defaultListTTL      = 7 * 24 * time.Hour
	defaultEmptyListTTL = 24 * time.Hour
	defaultColdWait     = 900 * time.Millisecond
	listFetchTimeout    = 5 * time.Second
	maxBgListFlights    = 2
	maxColdListFlights  = 8

	maxListEntries     = 2048
	maxRegistryEntries = 8192
	maxResolvedEntries = 2048
)

// New builds the extras service.
func New(o Options) *Service {
	if o.Config == nil {
		o.Config = func() config.Extras { return config.Extras{} }
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = defaultListTTL
	}
	emptyTTL := o.EmptyCacheTTL
	if emptyTTL <= 0 {
		emptyTTL = min(defaultEmptyListTTL, o.CacheTTL)
	}
	coldWait := o.ColdWait
	if coldWait == 0 {
		coldWait = defaultColdWait
	} else if coldWait < 0 {
		coldWait = 0
	}
	downloadTrailers := o.Runner == nil
	if o.Runner == nil {
		o.Runner = execRunner
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	dl := o.Downloader
	if dl == nil && o.ToolsDir != "" {
		dl = NewDownloader(DownloaderOptions{
			OperatorPolicy: o.OperatorPolicy,
			ToolsDir:       o.ToolsDir,
			Config:         o.Config,
			LookPath:       o.LookPath,
			Now:            o.Now,
		})
	}
	themeCtx, themeCancel := context.WithCancel(context.Background())
	return &Service{
		policy: o.OperatorPolicy,
		db:     o.DB, themeCtx: themeCtx, themeCancel: themeCancel, downloadTrailers: downloadTrailers,
		themeFFmpeg: o.ThemeFFmpeg, themeCurrentShow: o.ThemeShow, trailerTools: o.TrailerTools, themeWait: themeFirstOpenWait, cacheDir: o.CacheDir, cacheHTTP: o.CacheHTTP,
		videos: o.Videos, discover: o.Discover, cfgFn: o.Config,
		log: o.Logger.With("component", "extras"), now: o.Now,
		ttl: o.CacheTTL, emptyTTL: emptyTTL, coldWait: coldWait,
		runner: o.Runner, look: o.LookPath,
		downloader: dl,
		registry:   map[core.RatingKey]Extra{}, lists: map[string]listEntry{},
		resolved: map[string]Resolved{},
	}
}

// Downloader returns the managed yt-dlp downloader shared with this service.
func (s *Service) Downloader() *Downloader { return s.downloader }

func (s *Service) cfg() config.Extras { return s.cfgFn() }

// DefaultResolverCommand is used when the owner enabled trailers but set
// no resolver command. It is resolved on PATH at use time and never
// written into the saved config.
const DefaultResolverCommand = "yt-dlp"

// effectiveCommand returns the command that would run for this config:
// the configured one, the verified managed yt-dlp binary in Ether's data dir,
// or the yt-dlp default when none is set. The second result reports whether
// it was found and verified.
func (s *Service) effectiveCommand(c config.Extras) (string, bool) {
	if !s.policy.Allows(operatorpolicy.ExternalCommands) {
		return "", false
	}
	cmd := strings.TrimSpace(c.ResolverCommand)
	if cmd == "" {
		if s.downloader != nil {
			if path, _, ok := s.downloader.VerifiedManagedBinary(); ok {
				return path, true
			}
		}
		cmd = DefaultResolverCommand
	}
	_, err := s.look(cmd)
	return cmd, err == nil
}

// DiscoverAvailable reports whether the Plex Discover extras source can run.
func (s *Service) DiscoverAvailable() bool {
	return s.discover != nil && s.discover.Available()
}

// CommandAvailable reports whether the resolver command source can run.
func (s *Service) CommandAvailable() bool {
	_, ok := s.effectiveCommand(s.cfg())
	return ok
}

// Enabled reports whether any playable extras can be advertised.
func (s *Service) Enabled() bool {
	return s.cfg().Enabled && (s.DiscoverAvailable() || s.videoSourceAvailable() && s.CommandAvailable())
}

// ClientYouTubeAvailable reports whether client-playable YouTube trailers can be listed.
func (s *Service) ClientYouTubeAvailable() bool {
	return s.cfg().Enabled && s.videoSourceAvailable()
}

func (s *Service) videoSourceAvailable() bool {
	if keyed, ok := s.videos.(interface{ HasKey() bool }); ok {
		return keyed.HasKey()
	}
	return s.videos != nil
}

// DisabledReason explains why extras are off, for a startup log line.
// Empty when enabled.
func (s *Service) DisabledReason() string {
	c := s.cfg()
	switch {
	case !c.Enabled:
		return "extras disabled in config (extras.enabled is false)"
	case s.Enabled():
		return ""
	case s.CommandAvailable():
		return "extras enabled but no trailer metadata source is configured"
	case strings.TrimSpace(c.ResolverCommand) == "":
		return "extras enabled but trailers need yt-dlp installed (or set extras.resolverCommand to a yt-dlp-compatible tool)"
	default:
		return fmt.Sprintf("extras resolver command %q not found or not executable", c.ResolverCommand)
	}
}

// PrewarmBytes is the configured trailer pre-buffer size (32–64 MiB).
func (s *Service) PrewarmBytes() int64 { return s.cfg().PrewarmBytesOr() }

// ISO639 reduces a BCP-47 tag to its ISO 639-1 language.
func ISO639(lang string) string {
	primary, _, _ := strings.Cut(langtag.Normalize(lang), "-")
	return primary
}

// ListOption controls which playback sources a caller can use.
type ListOption uint8

// IncludeClientYouTube includes YouTube trailers and teasers when no resolver is available.
const IncludeClientYouTube ListOption = 1

// ErrListBusy reports temporary refusal at the local listing limit.
var ErrListBusy = errors.New("trailers are busy")

// ErrListUnavailable reports a source failure with no usable list.
var ErrListUnavailable = errors.New("trailers are unavailable")

type listRequest struct {
	cacheKey, discoverHex, iso    string
	discoverOn, cmdOn, clientOnly bool
}

func (s *Service) listRequest(ctx context.Context, parent *core.Title, lang string, includeClientYouTube bool, guids map[core.RatingKey]string) listRequest {
	if parent == nil || !s.cfg().Enabled {
		return listRequest{}
	}
	iso := ISO639(lang)
	discoverOn := s.DiscoverAvailable()
	tmdbID := trailerTMDBID(parent)
	videosOn := tmdbID > 0 && s.videoSourceAvailable()
	cmdOn := videosOn && s.CommandAvailable()
	clientOnly := videosOn && !cmdOn && includeClientYouTube
	if !discoverOn && !cmdOn && !clientOnly {
		return listRequest{}
	}
	cacheKey := fmt.Sprintf("v2|%s|%s|%t|%t|%s|%d|%d|%d",
		parent.Key.String(), iso, discoverOn, cmdOn, parent.Type, tmdbID, parent.Season, parent.Episode)
	discoverHex := ""
	if discoverOn {
		// Discover resolves the parent rating key against these catalogue IDs.
		ids, _ := json.Marshal([]core.IDs{parent.IDs, parent.ShowIDs})
		cacheKey += "|" + string(ids)
		if discover, ok := s.discover.(*PlexDiscover); ok && discover.cachedGUID != nil {
			if guids != nil {
				discoverHex = extractDiscoverHex(guids[parent.Key])
			} else {
				discoverHex = extractDiscoverHex(discover.cachedGUID(ctx, parent.Key))
			}
			cacheKey += "|plex=" + discoverHex
		}
	}
	if includeClientYouTube {
		cacheKey += fmt.Sprintf("|client-youtube=%t", clientOnly)
	}

	return listRequest{cacheKey: cacheKey, discoverHex: discoverHex, iso: iso, discoverOn: discoverOn, cmdOn: cmdOn, clientOnly: clientOnly}
}

// PendingList returns a completion signal for one active list fetch, or
// nil if none is active. Recheck after each completion for concurrent fills.
// A list can be visible in memory before its database write finishes.
func (s *Service) PendingList() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, flight := range s.listFlights {
		return flight.done
	}
	return nil
}

// List returns the extras for a title in client preference order.
func (s *Service) List(ctx context.Context, parent *core.Title, lang string, opts ...ListOption) ([]Extra, error) {
	req := s.listRequest(ctx, parent, lang, slices.Contains(opts, IncludeClientYouTube), nil)
	return s.list(ctx, parent, lang, req, nil)
}

func (s *Service) list(ctx context.Context, parent *core.Title, lang string, req listRequest, storedLists map[string]listEntry) ([]Extra, error) {
	cacheKey, discoverHex, iso := req.cacheKey, req.discoverHex, req.iso
	discoverOn, cmdOn, clientOnly := req.discoverOn, req.cmdOn, req.clientOnly
	if cacheKey == "" {
		return nil, nil
	}

	s.mu.Lock()
	if e, ok := s.lists[cacheKey]; ok && s.now().Before(e.expires) {
		out := s.cloneAndRegisterLocked(e.extras, parent.Title, e.expires)
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()

	entry, stored := storedLists[cacheKey]
	if storedLists == nil {
		entry.extras, entry.expires, stored = s.loadListDB(ctx, cacheKey)
	}
	items, expires := entry.extras, entry.expires
	s.mu.Lock()
	if e, ok := s.lists[cacheKey]; ok && s.now().Before(e.expires) {
		out := s.cloneAndRegisterLocked(e.extras, parent.Title, e.expires)
		s.mu.Unlock()
		return out, nil
	}
	if stored && s.now().Before(expires) {
		out := s.cloneAndRegisterLocked(items, parent.Title, expires)
		s.putListLocked(cacheKey, out, expires)
		s.mu.Unlock()
		return out, nil
	}

	if core.LocalResponse(ctx) {
		cold := core.ColdDetail(ctx, parent.Key)
		limit := maxBgListFlights
		if cold {
			limit = maxColdListFlights
		}
		flight := s.listFlights[cacheKey]
		if flight == nil && !s.listClosed && len(s.listFlights) < limit {
			if s.listFlights == nil {
				s.listFlights = map[string]*listFlight{}
			}
			flight = &listFlight{done: make(chan struct{})}
			s.listFlights[cacheKey] = flight
			s.listWG.Add(1)
			publication, generation := s.beginListFetchLocked(cacheKey)
			// Video lookup reads only this immutable identity snapshot.
			owned := *parent
			go func() {
				defer s.listWG.Done()
				bg, cancel := context.WithTimeout(s.themeCtx, listFetchTimeout)
				defer cancel()
				flight.extras, flight.err = s.fetchAndStoreList(bg, &owned, lang, iso, discoverOn, cmdOn, clientOnly, cacheKey, discoverHex, publication, generation)
				s.mu.Lock()
				delete(s.listFlights, cacheKey)
				s.mu.Unlock()
				close(flight.done)
			}()
		}
		s.mu.Unlock()
		if flight == nil {
			return nil, ErrListBusy
		}
		if !cold || s.coldWait <= 0 {
			core.ReportDetailPending(ctx, parent.Key, "extras")
			return nil, nil
		}
		timer := time.NewTimer(s.coldWait)
		defer timer.Stop()
		select {
		case <-flight.done:
			return cloneListForParent(flight.extras, parent.Title), flight.err
		case <-timer.C:
			core.ReportDetailPending(ctx, parent.Key, "extras")
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	publication, generation := s.beginListFetchLocked(cacheKey)
	s.mu.Unlock()
	return s.fetchAndStoreList(ctx, parent, lang, iso, discoverOn, cmdOn, clientOnly, cacheKey, discoverHex, publication, generation)
}

func (s *Service) beginListFetchLocked(key string) (*listPublication, uint64) {
	if s.listPublications == nil {
		s.listPublications = make(map[string]*listPublication)
	}
	p := s.listPublications[key]
	if p == nil {
		p = &listPublication{}
		s.listPublications[key] = p
	}
	p.active++
	p.latest++
	return p, p.latest
}

func (s *Service) fetchAndStoreList(ctx context.Context, parent *core.Title, lang, iso string, discoverOn, cmdOn, clientOnly bool, cacheKey, discoverHex string, publication *listPublication, generation uint64) ([]Extra, error) {
	defer func() {
		s.mu.Lock()
		publication.active--
		if publication.active == 0 {
			delete(s.listPublications, cacheKey)
		}
		s.mu.Unlock()
	}()

	var out []Extra
	sourcesTried := 0
	sourcesFailed := 0
	cacheResult := true
	if discoverOn {
		sourcesTried++
		var ds []Extra
		var err error
		if discover, ok := s.discover.(*PlexDiscover); ok {
			ds, err = discover.list(ctx, parent, discoverHex)
			if discover.cachedGUID != nil && discoverHex == "" && len(ds) != 0 {
				// The first resolution moved this title to a mapped cache key.
				// Keep its playable item keys, leaving the mapped list to its own fetch.
				cacheResult = false
			}
		} else {
			ds, err = s.discover.List(ctx, parent)
		}
		if err != nil {
			sourcesFailed++
			s.log.Debug("plex discover extras", "key", parent.Key, "err", err)
		}
		out = append(out, ds...)
	}
	if cmdOn || clientOnly {
		sourcesTried++
		vs, err := s.fetchVideos(ctx, parent, lang)
		if err != nil {
			sourcesFailed++
			s.log.Debug("tmdb videos", "key", parent.Key, "err", err)
		}
		out = append(out, videosToExtras(parent, vs, clientOnly)...)
	}
	sortExtras(out, iso)
	out = dedupeExtras(out)
	if len(out) > MaxExtras {
		out = out[:MaxExtras]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sourcesFailed > 0 && len(out) == 0 {
		return nil, ErrListUnavailable
	}

	publication.mu.Lock()
	defer publication.mu.Unlock()
	s.mu.Lock()
	if generation != publication.latest {
		if current, ok := s.lists[cacheKey]; ok && s.now().Before(current.expires) {
			out := cloneListForParent(current.extras, parent.Title)
			s.mu.Unlock()
			return out, nil
		}
		s.mu.Unlock()
		return nil, ErrListBusy
	}
	s.pruneLocked()
	now := s.now()
	ttl := s.ttl
	persist := sourcesFailed == 0 || sourcesFailed < sourcesTried
	if sourcesFailed > 0 && persist {
		ttl = min(ttl, 5*time.Minute)
	} else if len(out) == 0 {
		ttl = min(ttl, s.emptyTTL)
	}
	// SQLite stores expiry in Unix seconds. Use that same boundary in memory.
	expires := time.Unix(now.Add(ttl).Unix(), 0)
	for i := range out {
		out[i].partial = sourcesFailed > 0
		out[i] = s.registerLocked(out[i], now, expires)
	}
	if !persist {
		s.mu.Unlock()
		return out, nil
	}
	storeKey := ""
	if cacheResult {
		s.putListLocked(cacheKey, out, expires)
		storeKey = cacheKey
	}
	s.mu.Unlock()

	s.saveListDB(ctx, storeKey, parent.Key, out, now, expires)
	return out, nil
}

func (s *Service) cloneAndRegisterLocked(in []Extra, parentTitle string, expires time.Time) []Extra {
	out := cloneListForParent(in, parentTitle)
	now := s.now()
	for i := range out {
		out[i] = s.registerLocked(out[i], now, expires)
	}
	return out
}

func cloneListForParent(in []Extra, parentTitle string) []Extra {
	out := slices.Clone(in)
	for i := range out {
		out[i].ParentTitle = parentTitle
	}
	return out
}

func (s *Service) putListLocked(cacheKey string, items []Extra, expires time.Time) {
	if len(s.lists) >= maxListEntries {
		for k := range s.lists {
			delete(s.lists, k)
			break
		}
	}
	s.lists[cacheKey] = listEntry{extras: append([]Extra(nil), items...), expires: expires}
}

func trailerTMDBID(parent *core.Title) int64 {
	if parent.Type == core.TypeEpisode || parent.Type == core.TypeSeason {
		if parent.EpisodeOrder.Source != "" && (parent.EpisodeOrder.Source != core.MetadataTMDB || parent.EpisodeOrder.Kind != core.OrderAired) ||
			parent.Key.Allocated() || parent.Key.Season() != parent.Season || parent.Key.Episode() != parent.Episode {
			return 0
		}
		return parent.ShowIDs.TMDB
	}
	return parent.IDs.TMDB
}

func (s *Service) fetchVideos(ctx context.Context, parent *core.Title, lang string) ([]tmdb.Video, error) {
	tmdbID := trailerTMDBID(parent)
	if tmdbID <= 0 {
		return nil, nil
	}
	switch parent.Type {
	case core.TypeMovie:
		return s.videos.MovieVideos(ctx, tmdbID, lang)
	case core.TypeShow:
		return s.videos.TVVideos(ctx, tmdbID, lang)
	case core.TypeSeason:
		return s.videos.SeasonVideos(ctx, tmdbID, parent.Season, lang)
	case core.TypeEpisode:
		return s.videos.EpisodeVideos(ctx, tmdbID, parent.Season, parent.Episode, lang)
	}
	return nil, nil
}

// Lookup returns a registered extra by rating key, falling back to the
// durable extras item store so keys remain playable across restarts.
func (s *Service) Lookup(key core.RatingKey) (Extra, bool) {
	s.mu.Lock()
	cached, found := s.liveRegistryLocked(key, s.now())
	s.mu.Unlock()
	if found && (!cached.partial || s.db == nil) {
		return cached, true
	}

	e, stored := s.lookupItemDB(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	cached, found = s.liveRegistryLocked(key, now)
	if !stored || !now.Before(e.lookupExpires) {
		return cached, found
	}
	if found {
		if cached.identity != e.identity {
			return cached, true
		}
		// Prefer live complete metadata while retaining the longest expiry.
		expires := laterItemExpiry(cached.lookupExpires, e.lookupExpires)
		e.ParentTitle = cached.ParentTitle
		if !cached.partial || e.partial {
			e = cached
		}
		e.lookupExpires = expires
	}
	s.putRegistryLocked(e)
	return e, true
}

func (s *Service) liveRegistryLocked(key core.RatingKey, now time.Time) (Extra, bool) {
	if e, ok := s.registry[key]; ok && now.Before(e.lookupExpires) {
		return e, true
	}
	delete(s.registry, key)
	return Extra{}, false
}

// registerLocked assigns the deterministic KindExtra key for an extra.
// The payload is a hash of the extra's identity, so the same extra keeps
// the same key across listings and restarts; hash collisions salt.
func (s *Service) registerLocked(e Extra, now, expires time.Time) Extra {
	for salt := 0; ; salt++ {
		id := e.identity
		if salt > 0 {
			id = fmt.Sprintf("%s#%d", id, salt)
		}
		h := fnv.New64a()
		_, _ = h.Write([]byte(id))
		key := core.ExtraKey(int64(h.Sum64()%999_999_999_999_999) + 1)
		if key.IsPreroll() {
			continue // reserved for owner pre-rolls
		}
		prev, exists := s.liveRegistryLocked(key, now)
		if exists && prev.identity != e.identity {
			continue
		}
		e.Key = key
		e.lookupExpires = expires
		// Client-only clips have a stable wire ID but no server playback record.
		if e.Source == SourceClientYouTube {
			return e
		}
		item := e
		if exists {
			if e.partial && !prev.partial {
				item = prev
				item.ParentTitle = e.ParentTitle
			}
			item.lookupExpires = laterItemExpiry(prev.lookupExpires, expires)
		}
		s.putRegistryLocked(item)
		return e
	}
}

func laterItemExpiry(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (s *Service) putRegistryLocked(e Extra) {
	if _, exists := s.registry[e.Key]; !exists && len(s.registry) >= maxRegistryEntries {
		for key := range s.registry {
			delete(s.registry, key)
			break
		}
	}
	s.registry[e.Key] = e
}

// pruneLocked removes expired cache records. The hard caps below also bound
// entries whose keys are never revisited and therefore never expire lazily.
func (s *Service) pruneLocked() {
	now := s.now()
	for k, v := range s.lists {
		if !now.Before(v.expires) {
			delete(s.lists, k)
		}
	}
	for k, v := range s.resolved {
		if !v.Expires.IsZero() && !now.Before(v.Expires) {
			delete(s.resolved, k)
		}
	}
}

// Resolve turns an extra into a playable input. Command results are cached
// until the returned URL expires; Plex Discover signed URLs are resolved fresh
// per play.
func (s *Service) Resolve(ctx context.Context, e Extra) (Resolved, error) {
	switch e.Source {
	case SourcePlexDiscover:
		return s.resolveDiscover(ctx, e)
	case SourceCommand:
		return s.resolveCommand(ctx, e)
	default:
		return Resolved{}, fmt.Errorf("extras: unknown source %q", e.Source)
	}
}

func (s *Service) resolveDiscover(ctx context.Context, e Extra) (Resolved, error) {
	if !s.cfg().Enabled {
		return Resolved{}, fmt.Errorf("extras disabled")
	}
	if !s.DiscoverAvailable() {
		return Resolved{}, fmt.Errorf("extras: plex discover unavailable")
	}
	return s.discover.Resolve(ctx, e)
}

func (s *Service) resolveCommand(ctx context.Context, e Extra) (Resolved, error) {
	return s.resolveCommandURL(ctx, e, false)
}

func (s *Service) resolveCommandURL(ctx context.Context, e Extra, fresh bool) (Resolved, error) {
	if err := s.policy.Require(operatorpolicy.ExternalCommands); err != nil {
		return Resolved{}, err
	}
	cfg := s.cfg()
	if !cfg.Enabled {
		return Resolved{}, fmt.Errorf("extras disabled")
	}
	cmd, ok := s.effectiveCommand(cfg)
	if !ok {
		return Resolved{}, fmt.Errorf("extras: resolver command unavailable")
	}
	cfg.ResolverCommand = cmd
	if fresh {
		return runResolver(ctx, cfg, e, s.runner, s.now)
	}
	// A new command or argument template may choose a different format or
	// credentials. Do not reuse a URL produced by the previous settings.
	identity, _ := json.Marshal(struct {
		Command string
		Args    []string
	}{cfg.ResolverCommand, cfg.ResolverArgs})
	cacheKey := string(identity) + ":" + strings.ToLower(e.Site) + ":" + e.SiteKey
	s.mu.Lock()
	if r, ok := s.resolved[cacheKey]; ok && (r.Expires.IsZero() || s.now().Before(r.Expires)) {
		s.mu.Unlock()
		return r, nil
	}
	s.mu.Unlock()
	r, err := runResolver(ctx, cfg, e, s.runner, s.now)
	if err != nil {
		return Resolved{}, err
	}
	s.mu.Lock()
	s.pruneLocked()
	r.commandResolution = &cacheKey
	s.resolved[cacheKey] = r
	if len(s.resolved) > maxResolvedEntries {
		for k := range s.resolved {
			if k != cacheKey {
				delete(s.resolved, k)
				break
			}
		}
	}
	s.mu.Unlock()
	return r, nil
}

// subtypeFor maps a TMDB video type to the Plex subtype and numeric
// extra type. Unknown types are treated as clips.
func (s *Service) invalidateCommandResolution(failed Resolved) {
	if failed.commandResolution == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := *failed.commandResolution
	if current := s.resolved[key]; current.commandResolution == failed.commandResolution {
		delete(s.resolved, key)
	}
}

func subtypeFor(tmdbType string) (string, int) {
	sub := "clip"
	switch tmdbType {
	case tmdb.VideoTrailer:
		sub = "trailer"
	case tmdb.VideoTeaser:
		sub = "teaser"
	case tmdb.VideoBehindTheScenes, tmdb.VideoBloopers:
		sub = "behindTheScenes"
	case tmdb.VideoFeaturette:
		sub = "featurette"
	}
	return sub, plexextra.Number(sub, 0)
}

func videosToExtras(parent *core.Title, vs []tmdb.Video, clientOnly bool) []Extra {
	var out []Extra
	for _, v := range vs {
		if !ValidateSiteKey(v.Site, v.Key) {
			continue
		}
		sub, num := subtypeFor(v.Type)
		source := SourceCommand
		site := canonicalSite(v.Site)
		if clientOnly {
			if site != "YouTube" || (sub != "trailer" && sub != "teaser") {
				continue
			}
			source = SourceClientYouTube
		}
		title := strings.TrimSpace(v.Name)
		if title == "" {
			title = parent.Title + " " + v.Type
		}
		out = append(out, Extra{
			ParentKey: parent.Key, ParentTitle: parent.Title, Title: title,
			Subtype: sub, ExtraType: num, Site: site, SiteKey: v.Key,
			Language: ISO639(v.ISO639), Official: v.Official,
			PublishedAt: v.Published(), Size: v.Size, Source: source,
			identity: fmt.Sprintf("%d|c|%s|%s", int64(parent.Key), strings.ToLower(site), v.Key),
		})
	}
	return out
}

func dedupeExtras(in []Extra) []Extra {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, e := range in {
		if !seen[e.identity] {
			seen[e.identity] = true
			out = append(out, e)
		}
	}
	return out
}

func typeRank(sub string) int {
	switch sub {
	case "trailer":
		return 0
	case "teaser":
		return 1
	case "clip", "sceneOrSample":
		return 2
	case "featurette":
		return 3
	case "behindTheScenes":
		return 4
	}
	return 5
}

func sourceRank(src string) int {
	switch src {
	case SourcePlexDiscover:
		return 0
	case SourceCommand, SourceClientYouTube:
		return 1
	}
	return 2
}

func langRank(e Extra, iso string) int {
	switch {
	case iso != "" && e.Language == iso:
		return 0
	case e.Language == "en":
		return 1
	case e.Language == "":
		return 2
	}
	return 3
}

// sortExtras orders by type, official first, direct source before command,
// viewer language, resolution, then newest.
func sortExtras(es []Extra, iso string) {
	sort.SliceStable(es, func(i, j int) bool {
		a, b := es[i], es[j]
		if ra, rb := typeRank(a.Subtype), typeRank(b.Subtype); ra != rb {
			return ra < rb
		}
		oa, ob := a.Official, b.Official
		if oa != ob {
			return oa
		}
		if sa, sb := sourceRank(a.Source), sourceRank(b.Source); sa != sb {
			return sa < sb
		}
		if la, lb := langRank(a, iso), langRank(b, iso); la != lb {
			return la < lb
		}
		if a.Size != b.Size {
			return a.Size > b.Size
		}
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.After(b.PublishedAt)
		}
		if a.Title != b.Title {
			return a.Title < b.Title
		}
		if a.Subtype != b.Subtype {
			return a.Subtype < b.Subtype
		}
		if a.Language != b.Language {
			return a.Language < b.Language
		}
		if a.Duration != b.Duration {
			return a.Duration > b.Duration
		}
		return a.identity < b.identity
	})
}
