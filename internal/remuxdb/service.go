package remuxdb

import (
	"context"
	"log/slog"
	"net/http"
	"reflect"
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
	queueSize     = 32
)

// Options configures a Service.
type Options struct {
	// Config returns the current settings; lookups follow changes at once.
	Config func() config.RemuxDB
	// Client defaults to Ether's metadata egress client.
	Client *http.Client
	// OnUpdate runs when the cached file facts change, so detail pages can
	// be rebuilt after additions, changes, and removals.
	OnUpdate func()
	Now      func() time.Time
}

type entry struct {
	baseURL  string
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
	queue     chan string
	wg        sync.WaitGroup

	mu      sync.Mutex
	titles  *lru.Cache[string, entry]
	pending map[string]bool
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
		queue:    make(chan string, queueSize),
		titles: lru.New(lru.Options[string, entry]{
			MaxEntries: maxTitles,
			MaxCost:    maxCacheBytes,
			Cost:       entryCost,
		}),
		pending: map[string]bool{},
	}
	for range workers {
		s.wg.Go(s.work)
	}
	return s
}

// Close stops the workers, abandons queued lookups, and closes idle HTTP
// connections on the service's own client.
func (s *Service) Close() {
	s.cancel()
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

// Lookup returns the facts RemuxDB holds for the file rel stands for, from
// memory only. A cold or stale title is fetched in the background; filePath
// is the selected file when Ether already knows it.
func (s *Service) Lookup(title *core.Title, rel core.Release, filePath string) (core.MediaInfo, bool) {
	if s == nil || (rel.Protocol != "" && rel.Protocol != core.ProtocolTorrent) || rel.InfoHash == "" {
		return core.MediaInfo{}, false
	}
	cfg := s.opts.Config()
	if !cfg.Enabled {
		return core.MediaInfo{}, false
	}
	id := TitleID(title)
	if id == "" {
		return core.MediaInfo{}, false
	}
	base := normBaseURL(cfg.BaseURL)
	s.mu.Lock()
	e, ok := s.titles.Get(id)
	if ok && e.baseURL != base {
		ok = false
	}
	s.mu.Unlock()
	if !ok || !s.opts.Now().Before(e.expires) {
		s.schedule(id)
	}
	if !ok {
		return core.MediaInfo{}, false
	}
	file, consistent := rel.ResolveSelectedFile(filePath, 0)
	if !consistent {
		return core.MediaInfo{}, false
	}
	v, ok := matchSelectedFile(e.versions, file)
	if !ok || !hasMediaFacts(v) {
		return core.MediaInfo{}, false
	}
	return MediaInfo(v), true
}

func (s *Service) schedule(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[id] {
		return
	}
	select {
	case s.queue <- id:
		s.pending[id] = true
	default:
		// Full: the title is asked again the next time it is shown.
	}
}

func (s *Service) work() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case id := <-s.queue:
			s.fetch(id)
		}
	}
}

func (s *Service) fetch(id string) {
	base := normBaseURL(s.opts.Config().BaseURL)
	ctx, cancel := context.WithTimeout(s.ctx, fetchTimeout)
	defer cancel()
	versions, err := Fetch(ctx, s.opts.Client, base, s.clientID, id)
	compact := compactVersions(versions)
	now := s.opts.Now()
	s.mu.Lock()
	delete(s.pending, id)
	prev, _ := s.titles.Peek(id)
	next := entry{baseURL: base, versions: compact, expires: now.Add(hitTTL)}
	switch {
	case err != nil:
		// Keep what an earlier lookup from the same instance found and try again soon.
		next.versions = nil
		if prev.baseURL == base {
			next.versions = prev.versions
		}
		next.expires = now.Add(errorTTL)
	case len(versions) == 0:
		next.expires = now.Add(missTTL)
	}
	if !s.titles.Add(id, next) {
		next.versions = nil
		next.expires = now.Add(errorTTL)
		s.titles.Add(id, next)
	}
	changed := err == nil && !reflect.DeepEqual(prev.versions, next.versions)
	s.mu.Unlock()
	if err != nil {
		if s.ctx.Err() == nil {
			slog.Debug("remuxdb lookup failed", "component", "remuxdb", "id", id, "err", err)
		}
		return
	}
	if changed && s.opts.OnUpdate != nil {
		s.opts.OnUpdate()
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
	return strings.TrimSpace(v.Container) != "" || v.Duration > 0 || v.Size > 0 || v.Bitrate > 0 || len(v.Tracks) > 0
}

func entryCost(key string, e entry) int64 {
	cost := int64(len(key) + len(e.baseURL) + 64)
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
