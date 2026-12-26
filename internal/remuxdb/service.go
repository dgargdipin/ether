package remuxdb

import (
	"context"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/google/uuid"
)

const (
	hitTTL        = 6 * time.Hour
	missTTL       = 30 * time.Minute
	errorTTL      = time.Minute
	fetchTimeout  = 15 * time.Second
	maxTitles     = 256
	maxCacheBytes = 16 << 20
	workers       = 2
)

// Options configures a Service.
type Options struct {
	// Config returns the current settings; lookups follow changes at once.
	Config func() config.RemuxDB
	// Client defaults to Ether's metadata egress client.
	Client *http.Client
	// OnUpdate receives viewer/item pairs whose requested file facts changed.
	OnUpdate func(context.Context, []DetailUpdate)
	Now      func() time.Time
}

type DetailUpdate struct {
	ViewerID int64
	Item     core.RatingKey
	Kind     core.MediaType
	Title    string
}

type lookupKey struct {
	base, id string
}

type entry struct {
	versions []Version
	expires  time.Time
}

// Service answers lookups from memory and fetches cold titles in the
// background, so a caller never waits on RemuxDB.
type Service struct {
	opts      Options
	ownClient bool
	clientID  string
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	mu      sync.Mutex
	titles  *lru.Cache[lookupKey, entry]
	pending map[lookupKey]map[DetailUpdate][]core.SelectedReleaseFile
	queue   []lookupKey
	ready   *sync.Cond
}

// New starts the background workers. They stay idle until the owner turns
// RemuxDB on.
func New(opts Options) *Service {
	ownClient := false
	if opts.Client == nil {
		opts.Client = egress.Client(egress.CapMetadata, fetchTimeout)
		ownClient = true
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts:      opts,
		ownClient: ownClient,
		// RemuxDB requires a client id. A new one per start keeps lookups
		// from being linked across restarts.
		clientID: uuid.NewString(),
		ctx:      ctx,
		cancel:   cancel,
		titles: lru.New(lru.Options[lookupKey, entry]{
			MaxEntries: maxTitles,
			MaxCost:    maxCacheBytes,
			Cost:       entryCost,
		}),
		pending: map[lookupKey]map[DetailUpdate][]core.SelectedReleaseFile{},
	}
	s.ready = sync.NewCond(&s.mu)
	for range workers {
		s.wg.Go(s.work)
	}
	return s
}

// Close stops the workers, abandons queued lookups, and closes idle HTTP
// connections on the service's own client.
func (s *Service) Close() {
	s.mu.Lock()
	s.cancel()
	s.ready.Broadcast()
	s.mu.Unlock()
	s.wg.Wait()
	if s.ownClient {
		s.opts.Client.CloseIdleConnections()
	}
}

func normBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" {
		return BaseURL
	}
	return u
}

// Lookup returns cached facts for a verified file selection. Cold titles
// are fetched by the workers. Pending belongs to the response snapshot
// even if the fetch finishes before the response is written.
func (s *Service) Lookup(ctx context.Context, title *core.Title, file core.SelectedReleaseFile, viewerID int64) (core.MediaInfo, bool) {
	info, ok, pending := s.lookup(title, file, viewerID, true)
	if pending {
		core.ReportDetailPending(ctx, title.Key, "versions")
	}
	return info, ok
}

// LookupCached reads an existing match without initiating or joining a fetch.
func (s *Service) LookupCached(title *core.Title, file core.SelectedReleaseFile) (core.MediaInfo, bool) {
	info, ok, _ := s.lookup(title, file, 0, false)
	return info, ok
}

func (s *Service) lookup(title *core.Title, file core.SelectedReleaseFile, viewerID int64, fetch bool) (core.MediaInfo, bool, bool) {
	if s == nil || file.InfoHash == "" || file.Size <= 0 || (file.Path == "" && file.FileIndex == nil) {
		return core.MediaInfo{}, false, false
	}
	cfg := s.opts.Config()
	if !cfg.Enabled {
		return core.MediaInfo{}, false, false
	}
	id := TitleID(title)
	if id == "" {
		return core.MediaInfo{}, false, false
	}
	key := lookupKey{base: normBaseURL(cfg.BaseURL), id: id}
	s.mu.Lock()
	e, ok := s.titles.Get(key)
	if fetch && (!ok || !s.opts.Now().Before(e.expires)) {
		s.scheduleLocked(key, DetailUpdate{ViewerID: viewerID, Item: title.Key, Kind: title.Type, Title: title.Title}, file)
	}
	_, pending := s.pending[key]
	s.mu.Unlock()
	if !ok {
		return core.MediaInfo{}, false, pending
	}
	info, matched := lookupFile(e.versions, file)
	return info, matched, false
}

func lookupFile(versions []Version, file core.SelectedReleaseFile) (core.MediaInfo, bool) {
	v, ok := matchSelectedFile(versions, file, true)
	if !ok || !hasMediaFacts(v) {
		return core.MediaInfo{}, false
	}
	return MediaInfo(v), true
}

func (s *Service) scheduleLocked(key lookupKey, viewer DetailUpdate, file core.SelectedReleaseFile) {
	if s.ctx.Err() != nil {
		return
	}
	viewers, pending := s.pending[key]
	if !pending {
		viewers = make(map[DetailUpdate][]core.SelectedReleaseFile)
		s.pending[key] = viewers
		s.queue = append(s.queue, key)
		s.ready.Signal()
	}
	if viewer.ViewerID <= 0 || viewer.Item == 0 {
		return
	}
	if files := viewers[viewer]; !slices.ContainsFunc(files, func(prior core.SelectedReleaseFile) bool {
		return reflect.DeepEqual(prior, file)
	}) {
		viewers[viewer] = append(files, file)
	}
}

func (s *Service) work() {
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && s.ctx.Err() == nil {
			s.ready.Wait()
		}
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		key := s.queue[0]
		s.queue[0] = lookupKey{}
		s.queue = s.queue[1:]
		if len(s.queue) == 0 {
			s.queue = nil
		}
		s.mu.Unlock()
		s.fetch(key)
	}
}

func (s *Service) fetch(key lookupKey) {
	cfg := s.opts.Config()
	if !cfg.Enabled || normBaseURL(cfg.BaseURL) != key.base {
		s.mu.Lock()
		delete(s.pending, key)
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, fetchTimeout)
	defer cancel()
	versions, err := Fetch(ctx, s.opts.Client, key.base, s.clientID, key.id)
	compact := compactVersions(versions)
	now := s.opts.Now()
	s.mu.Lock()
	viewers := s.pending[key]
	delete(s.pending, key)
	prev, _ := s.titles.Peek(key)
	next := entry{versions: compact, expires: now.Add(hitTTL)}
	switch {
	case err != nil:
		// Keep what an earlier lookup from the same instance found and try again soon.
		next.versions = prev.versions
		next.expires = now.Add(errorTTL)
	case len(versions) == 0:
		next.expires = now.Add(missTTL)
	}
	if !s.titles.Add(key, next) {
		next.versions = nil
		next.expires = now.Add(errorTTL)
		s.titles.Add(key, next)
	}
	changed := err == nil && !reflect.DeepEqual(prev.versions, next.versions)
	s.mu.Unlock()
	if err != nil {
		if s.ctx.Err() == nil {
			slog.Debug("remuxdb lookup failed", "component", "remuxdb", "id", key.id, "err", err)
		}
		return
	}
	current := s.opts.Config()
	if !changed || s.opts.OnUpdate == nil || s.ctx.Err() != nil || !current.Enabled || normBaseURL(current.BaseURL) != key.base {
		return
	}
	var updates []DetailUpdate
	for viewer, files := range viewers {
		for _, file := range files {
			before, hadFacts := lookupFile(prev.versions, file)
			after, hasFacts := lookupFile(next.versions, file)
			if hadFacts != hasFacts || !reflect.DeepEqual(before, after) {
				updates = append(updates, viewer)
				break
			}
		}
	}
	if len(updates) > 0 {
		s.opts.OnUpdate(s.ctx, updates)
	}
}

// compactVersions keeps only torrent sources and embedded media streams, so
// non-torrent entries, external sidecars and font attachments do not sit in the
// in-memory cache.
func compactVersions(versions []Version) []Version {
	if len(versions) == 0 {
		return nil
	}
	out := make([]Version, 0, len(versions))
	usable := false
	for _, v := range versions {
		var sources []Source
		for _, src := range v.Sources {
			if src.Kind == "torrent" && strings.TrimSpace(src.TorrentInfoHash) != "" {
				sources = append(sources, src)
			}
		}
		if len(sources) == 0 {
			continue
		}
		var tracks []Track
		for _, tr := range v.Tracks {
			if tr.IsExternal {
				continue
			}
			switch tr.Kind {
			case "video", "audio", "subtitle":
				tracks = append(tracks, tr)
			}
		}
		v.Sources = sources
		v.Tracks = tracks
		usable = usable || hasMediaFacts(v)
		out = append(out, v)
	}
	// Keep source identities alongside usable records so a file with no
	// facts can still prevent an ambiguous hash or basename match.
	if !usable {
		return nil
	}
	return out
}

func hasMediaFacts(v Version) bool {
	return len(v.Tracks) > 0
}

func entryCost(key lookupKey, e entry) int64 {
	cost := int64(len(key.id) + len(key.base) + 64)
	for _, v := range e.versions {
		cost += int64(len(v.ContentHash) + len(v.Container) + 64)
		for _, src := range v.Sources {
			cost += int64(len(src.Kind) + len(src.Filename) + len(src.TorrentInfoHash) + 48)
		}
		for _, tr := range v.Tracks {
			cost += int64(len(tr.Kind) + len(tr.Codec) + len(tr.Language) + len(tr.Title) +
				len(tr.Profile) + len(tr.PixelFormat) + len(tr.AspectRatio) +
				len(tr.ColorPrimaries) + len(tr.ColorRange) + len(tr.ColorSpace) +
				len(tr.ColorTransfer) + len(tr.ChannelLayout) + 192)
		}
	}
	return cost
}
