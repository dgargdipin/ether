// Package artwork serves and makes Ether's artwork: a caching proxy for
// TMDB and third-party images (memory LRU over a disk cache) and a pure-Go
// poster generator for collections (collage and backdrop treatments with the
// title set in the Go fonts).
package artwork

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // decode GIF plugin artwork
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/hostbackoff"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/segcache"
)

var (
	// ErrInvalidPath rejects anything that is not a TMDB image path.
	ErrInvalidPath = errors.New("artwork: not a TMDB image path")
	// ErrNotFound means the image does not exist upstream.
	ErrNotFound = errors.New("artwork: image not found")
	// ErrBusy means too many distinct images are already being fetched; the
	// caller may retry shortly.
	ErrBusy = errors.New("artwork: too many pending image fetches")

	errClosed = errors.New("artwork: image store closed")
)

const (
	maxImageBytes = 15 << 20

	negPermanentTTL = 24 * time.Hour
	negInitialTTL   = 15 * time.Minute
	negMaxTTL       = 6 * time.Hour
	hostMaxBackoff  = 24 * time.Hour

	// Immutable CDN fetches (e.g. image.tmdb.org) are bounded in concurrency so
	// library-grid bursts do not trigger 429/503 storms, and use short transient
	// backoff instead of 15-minute host blackouts when no Retry-After is sent.
	maxImmutableFetches         = 16
	maxImmutablePending         = 128 // distinct keys admitted (active + waiting for a slot)
	maxPluginArtworkFetches     = 12
	immutableTransientNegTTL    = 15 * time.Second
	immutableHostBackoffDefault = 5 * time.Second

	maxNegEntries  = 16384
	maxHostEntries = 4096

	diskMetaMagic = "ETHERIMG1\n"
)

// ValidPath reports whether p is a TMDB image path such as "/abc123.jpg":
// a single file name, so it can never traverse or address another host.
func ValidPath(p string) bool { return core.ValidArtworkPath(p) }

// tmdbWidths are the widths the TMDB CDN serves.
var tmdbWidths = []int{92, 154, 185, 300, 342, 500, 780, 1280}

// Size picks the smallest TMDB size at least w wide ("original" for 0,
// or a width above the largest variant).
func Size(w int) string {
	if w <= 0 {
		return "original"
	}
	for _, s := range tmdbWidths {
		if s >= w {
			return "w" + strconv.Itoa(s)
		}
	}
	return "original"
}

// ImagesOptions configure an image store.
type ImagesOptions struct {
	Database                 *sql.DB
	PackDir, LegacyDir, Node string
	DiskUsage                segcache.DiskUsageFunc
	LockedBudget             *int64

	// Posters returns the current owner settings; nil preserves TMDB.
	Posters           func() config.Posters
	GeneratedPoster   func(context.Context, *core.Title, int) ([]byte, string, error)
	OtherPoster       func(context.Context, string, *core.Title, string, int) ([]byte, string, error)
	PluginItemArtwork func(context.Context, string, string) ([]byte, string, error)
	PosterVariants    func(context.Context, *core.Title, string) (*core.ArtworkImages, error)

	// Dir is the disk cache directory ("" = memory only).
	Dir string
	// MemoryBytes bounds the in-memory LRU (default 64 MiB).
	MemoryBytes int64
	// DiskBytes bounds the disk cache (default 512 MiB). Trimming runs in the
	// background. Writes reserve space for their temporary files and stop
	// admitting files when the eviction headroom is full.
	DiskBytes int64
	// HTTPClient fetches images (default: 20 s timeout).
	HTTPClient *http.Client
	// MediUXFixtureTransport supplies recorded CDN responses in integration tests.
	MediUXFixtureTransport http.RoundTripper
	// Guard guards untrusted URL fetches; nil uses a zero safefetch.Guard.
	Guard *safefetch.Guard
	// ImageURL builds TMDB URLs (default image.tmdb.org).
	ImageURL core.ImageURLFunc
	// Now returns the current time (default time.Now).
	Now    func() time.Time
	Logger *slog.Logger

	// evictHook, for tests, runs before each eviction removes its victim.
	evictHook func(path string)
	// scanHook, for tests, runs after reconcile's directory scan and before it
	// indexes anything. chunkHook runs between its locked chunks.
	scanHook func()
	// removeHook, for tests, runs before each cache unlink; an error stands in
	// for a failed unlink.
	removeHook func(path string) error
	chunkHook  func()
	syncPack   func(*os.File) error
}

// Images is a caching TMDB and third-party image store. Concurrent requests
// for the same image share one fetch. Safe for concurrent use.
type Images struct {
	vault         *packStore
	o             ImagesOptions
	log           *slog.Logger
	guardedClient *http.Client
	urlRaster     *SVGRasterizer

	mu           sync.Mutex
	items        *lru.Cache[string, *memImage]
	negCache     *lru.Cache[string, *negEntry]
	hostBackoff  *hostbackoff.Tracker
	hostHealth   originHealth
	revalidating map[string]bool
	revalCond    *sync.Cond
	closed       bool
	bgCtx        context.Context
	bgCancel     context.CancelFunc

	inflight flight.Group[string, *memImage]

	immutableSlots     chan struct{}
	pluginArtworkSlots chan struct{}
	posterSlots        chan struct{}
	posterHosts        map[string]*posterHost
	posterRefreshes    int
	// diskMu guards the in-memory index of the disk cache (diskIdx, diskLRU,
	// diskUsed) and every file replace or removal under o.Dir, so eviction
	// and accounting never disagree with a concurrent write.
	diskMu       sync.Mutex
	diskIdx      map[string]*diskEntry
	diskLRU      *list.List // *diskEntry, most recently used first
	diskUsed     int64
	diskReserved int64

	// bg tracks admitted immutable fetches and the disk trimmer so Close can
	// wait for them. trimRunning/trimAgain are guarded by mu.
	bg          sync.WaitGroup
	trimRunning bool
	trimAgain   bool
}

// diskEntry is one cached file. A rewrite installs a new entry, so an evictor
// holding the old pointer can tell its victim was replaced.
type diskEntry struct {
	path string
	size int64
	elem *list.Element
	// stuck marks a file whose removal failed. It is still on disk, so it
	// stays in the index and the byte count; eviction skips it and a later
	// removal or rewrite retries or replaces it.
	stuck bool
}

type memImage struct {
	key          string
	data         []byte
	ct           string
	etag         string
	lastModified string
	cacheControl string
	expires      time.Time
	hasMeta      bool
	provider     *providerImage
	dig          *kitimages.Digest // created on first use, under mu
}

type negEntry struct {
	err       error
	until     time.Time
	failures  int
	revalOnly bool
}

type diskImageMeta struct {
	ContentType  string    `json:"contentType,omitempty"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	CacheControl string    `json:"cacheControl,omitempty"`
	Expires      time.Time `json:"expires"`
}

// NewImages creates an image store.
func NewImages(o ImagesOptions) *Images {
	if o.MemoryBytes <= 0 {
		o.MemoryBytes = 64 << 20
	}
	if o.DiskBytes <= 0 {
		o.DiskBytes = 512 << 20
	}
	if o.HTTPClient == nil {
		o.HTTPClient = egress.Client(egress.CapMetadata, 20*time.Second)
	}
	if o.ImageURL == nil {
		o.ImageURL = func(path, size string) string { return "https://image.tmdb.org/t/p/" + size + path }
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Dir != "" {
		_ = os.MkdirAll(o.Dir, 0o755)
	}
	guard := o.Guard
	if guard == nil {
		guard = &safefetch.Guard{}
	}
	bgCtx, bgCancel := context.WithCancel(perftrace.WithOrigin(context.Background(), "artwork"))
	im := &Images{
		immutableSlots:     make(chan struct{}, maxImmutableFetches),
		pluginArtworkSlots: make(chan struct{}, maxPluginArtworkFetches),
		posterSlots:        make(chan struct{}, maxPosterFetches),
		posterHosts:        make(map[string]*posterHost),
		o:                  o,
		log:                o.Logger,
		guardedClient:      guard.Client(o.HTTPClient),
		urlRaster:          NewSVGRasterizer(),
		items: lru.New(lru.Options[string, *memImage]{MaxCost: o.MemoryBytes, Cost: func(_ string, img *memImage) int64 {
			return int64(len(img.data))
		}}),
		negCache:     lru.New(lru.Options[string, *negEntry]{MaxEntries: maxNegEntries}),
		hostBackoff:  hostbackoff.New(maxHostEntries, negInitialTTL, negMaxTTL, 6),
		revalidating: make(map[string]bool),
		diskIdx:      make(map[string]*diskEntry),
		diskLRU:      list.New(),
		bgCtx:        bgCtx,
		bgCancel:     bgCancel,
	}
	im.revalCond = sync.NewCond(&im.mu)
	if o.Database != nil && o.PackDir != "" {
		v := &packStore{db: o.Database, dir: o.PackDir, node: o.Node, log: o.Logger, diskUsage: o.DiskUsage,
			files: make(map[string]*os.File), wake: make(chan struct{}, 1), touches: make(chan string, 2048), keeps: make(chan string, 2048), initialized: make(chan struct{}), syncPack: o.syncPack,
			queue: packQueue{wake: make(chan struct{}, 1), pending: make(map[string]*packWrite)}}
		if o.LockedBudget != nil {
			v.locked = true
			v.fixed.Store(*o.LockedBudget)
		}
		im.vault = v
		im.bg.Add(1)
		go func() {
			defer im.bg.Done()
			v.run(bgCtx, o.LegacyDir)
		}()
	} else if o.Dir != "" {
		// Learn what an earlier run left behind, and bring it within budget.
		im.bg.Add(1)
		go im.reconcileDisk()
	}
	return im
}

func (im *Images) now() time.Time {
	if im.o.Now != nil {
		return im.o.Now()
	}
	return time.Now()
}

// Wait blocks until any in-flight background revalidations finish.
func (im *Images) Wait() {
	if im == nil {
		return
	}
	im.mu.Lock()
	for len(im.revalidating) > 0 {
		im.revalCond.Wait()
	}
	im.mu.Unlock()
}

// Close cancels background reads and maintenance, flushes queued pack
// writes, and waits for all admitted background work to exit.
func (im *Images) Close() {
	if im == nil {
		return
	}
	im.mu.Lock()
	im.closed = true
	im.mu.Unlock()
	if im.vault != nil {
		im.vault.queue.stop()
	}
	im.bgCancel()
	im.Wait()
	im.bg.Wait()
}

// waitBackground blocks until admitted fetches and the disk trimmer finish.
func (im *Images) waitBackground() { im.bg.Wait() }

// Get returns a TMDB image at the smallest size covering width w.
// TMDB paths are immutable and are never revalidated once stored.
func (im *Images) Get(ctx context.Context, path string, w int) ([]byte, string, error) {
	if !ValidPath(path) {
		return nil, "", ErrInvalidPath
	}
	size := Size(w)
	return im.master(ctx, path, size)
}

// GetRaster returns cached TMDB artwork as a client-safe raster for SVG artwork.
func (im *Images) GetRaster(ctx context.Context, path string, w int) ([]byte, string, error) {
	data, ct, err := im.Get(ctx, path, w)
	return im.rasterizeURLImage(ctx, data, ct, err)
}

// InvalidateTMDB removes cached sources and renditions without fetching replacements.
func (im *Images) InvalidateTMDB(paths []string) {
	seen := make(map[string]bool)
	sizes := []string{tmdbMasterPrefix, "original", "h632"}
	for _, width := range tmdbWidths {
		sizes = append(sizes, Size(width))
	}
	for _, path := range paths {
		if !ValidPath(path) || seen[path] {
			continue
		}
		seen[path] = true
		for _, size := range sizes {
			key := size + path
			im.mu.Lock()
			im.items.Remove(key)
			im.negCache.Remove(key)
			im.mu.Unlock()
			if im.vault != nil {
				im.removeVaultEntry(key)
			} else if im.o.Dir != "" {
				im.removeDisk(im.diskPath(key))
			}
		}
	}
}

// GetCachedURL serves a remote image URL through the disk
// store. Immutable TMDB image URLs share the same key as Get and are never
// revalidated; other HTTP(S) URLs follow third-party freshness and background
// conditional revalidation.
func (im *Images) GetCachedURL(ctx context.Context, rawURL string) ([]byte, string, error) {
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return nil, "", ErrInvalidPath
	}
	if key, ok := im.tmdbKeyFromURL(rawURL); ok {
		if im.vault != nil {
			size, path, _ := strings.Cut(key, "/")
			return im.master(ctx, "/"+path, size)
		}
		return im.getImmutableURL(ctx, key, im.o.HTTPClient, rawURL)
	}
	return im.GetUntrustedURL(ctx, rawURL)
}

// GetURL fetches an owner-supplied image URL (custom collection art). Only
// http(s) URLs to images are accepted.
func (im *Images) GetURL(ctx context.Context, rawURL string) ([]byte, string, error) {
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return nil, "", ErrInvalidPath
	}
	if im.vault != nil && im.IsImmutableURL(rawURL) {
		return im.GetCachedURL(ctx, rawURL)
	}
	sum := sha1.Sum([]byte(rawURL))
	return im.getRevalidatingURL(ctx, "url/"+hex.EncodeToString(sum[:]), im.o.HTTPClient, rawURL)
}

// GetUntrustedURL fetches a URL supplied by a remote feed, preventing it from
// reaching private addresses or rebinding across redirects. SVGs are returned
// as PNG after validation and rendering, including on cache hits.
func (im *Images) GetUntrustedURL(ctx context.Context, rawURL string) ([]byte, string, error) {
	data, ct, err := im.getUntrustedURL(ctx, rawURL)
	return im.rasterizeURLImage(ctx, data, ct, err)
}

// GetMediUXImage uses the artwork cache and guarded transport for public
// MediUX assets. An upstream redirect cannot leave the designated CDN.
func (im *Images) GetMediUXImage(ctx context.Context, rawURL string) ([]byte, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host != "img.mediux.io" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
		!strings.HasPrefix(u.Path, "/assets/") {
		return nil, "", ErrInvalidPath
	}
	client := *im.guardedClient
	if im.o.MediUXFixtureTransport != nil {
		client.Transport = im.o.MediUXFixtureTransport
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sum := sha256.Sum256([]byte(rawURL))
	cacheKey := hex.EncodeToString(sum[:])
	if strings.HasPrefix(u.Path, "/assets/w300/") || strings.HasPrefix(u.Path, "/assets/placeholder/") {
		if !mediuxThumbnailPath.MatchString(u.Path) {
			return nil, "", ErrInvalidPath
		}
		return im.getImmutableURLWithPolicy(ctx, "mediux-thumb-v1/"+cacheKey, &client, rawURL, &mediuxThumbnailPolicy)
	}
	if strings.HasPrefix(u.Path, "/assets/original/") && strings.HasSuffix(u.Path, ".avif") {
		if !mediuxOriginalAVIFPath.MatchString(u.Path) {
			return nil, "", ErrInvalidPath
		}
		return im.getImmutableURLWithPolicy(ctx, "mediux-original-avif/"+cacheKey, &client, rawURL, &mediuxOriginalAVIFPolicy)
	}
	data, ct, err := im.getImmutableURL(ctx, "mediux/"+cacheKey, &client, rawURL)
	return im.rasterizeURLImage(ctx, data, ct, err)
}

func (im *Images) rasterizeURLImage(ctx context.Context, data []byte, ct string, err error) ([]byte, string, error) {
	if err != nil || !strings.HasPrefix(ct, "image/svg+xml") {
		return data, ct, err
	}
	return im.urlRaster.Rasterize(ctx, "", data, RasterOptions{Format: "png"})
}

// GetPluginArtworkURL checks the original URL even on a cache hit. The
// guarded transport checks every redirect before making a request to it.
func (im *Images) GetPluginArtworkURL(ctx context.Context, rawURL, scope string, authorize func(context.Context, *url.URL) (context.Context, error), wrap ...func(http.RoundTripper) http.RoundTripper) ([]byte, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || scope == "" || authorize == nil {
		return nil, "", ErrInvalidPath
	}
	if _, err := authorize(ctx, u); err != nil {
		return nil, "", err
	}
	client := *im.guardedClient
	for _, configure := range wrap {
		client.Transport = configure(client.Transport)
	}
	client.Transport = pluginArtworkTransport{base: client.Transport, authorize: authorize, plugin: remoteSource(ctx)}
	sum := sha1.Sum([]byte(scope + "\x00" + rawURL))
	data, ct, err := im.getRevalidatingURLWithOptions(ctx, "plugin-artwork/"+hex.EncodeToString(sum[:]), &client, rawURL, true)
	return im.rasterizeURLImage(ctx, data, ct, err)
}

var errPluginArtworkDenied = errors.New("artwork: plugin artwork denied")

type pluginArtworkTransport struct {
	plugin    string
	base      http.RoundTripper
	authorize func(context.Context, *url.URL) (context.Context, error)
}

func (t pluginArtworkTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, err := t.authorize(r.Context(), r.URL)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPluginArtworkDenied, err)
	}
	r = r.Clone(ctx)
	r.Header.Del("Referer")
	return t.base.RoundTrip(r)
}

func (im *Images) getUntrustedURL(ctx context.Context, rawURL string) ([]byte, string, error) {
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return nil, "", ErrInvalidPath
	}
	if im.vault != nil && im.IsImmutableURL(rawURL) {
		return im.GetCachedURL(ctx, rawURL)
	}
	sum := sha1.Sum([]byte(rawURL))
	namespace := "untrusted-url/"
	if _, trusted := safefetch.CopyTrustFor(context.Background(), ctx, rawURL); trusted {
		namespace = "trusted-origin-url/"
	}
	return im.getRevalidatingURL(ctx, namespace+hex.EncodeToString(sum[:]), im.guardedClient, rawURL)
}

func (im *Images) tmdbKeyFromURL(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	slash := strings.LastIndexByte(u.Path, '/')
	if slash <= 0 {
		return "", false
	}
	file := u.Path[slash:]
	if !ValidPath(file) {
		return "", false
	}
	prefix := u.Path[:slash]
	prev := strings.LastIndexByte(prefix, '/')
	size := prefix[prev+1:]
	if !validTMDBSizeSegment(size) {
		return "", false
	}
	if (im.o.ImageURL != nil && im.o.ImageURL(file, size) == rawURL) || "https://image.tmdb.org/t/p/"+size+file == rawURL {
		return size + file, true
	}
	return "", false
}

func validTMDBSizeSegment(size string) bool {
	if size == "original" {
		return true
	}
	if len(size) < 2 || (size[0] != 'w' && size[0] != 'h') {
		return false
	}
	for i := 1; i < len(size); i++ {
		if size[i] < '0' || size[i] > '9' {
			return false
		}
	}
	return true
}

// GetLoaded caches caller-loaded image bytes (such as Plex viewer avatars) in
// memory and on disk with single-flight coalescing. Load errors are not cached.
func (im *Images) GetLoaded(ctx context.Context, key string, load func(context.Context) ([]byte, string, error)) ([]byte, string, error) {
	defer im.recordVaultUse(ctx, key)
	im.mu.Lock()
	if img, ok := im.items.Get(key); ok {
		im.mu.Unlock()
		return img.data, img.ct, nil
	}
	im.mu.Unlock()
	if im.cachedArtworkOnly(ctx) {
		if img, ok := im.readDiskEntry(key); ok {
			return img.data, img.ct, nil
		}
		return nil, "", ErrNotFound
	}

	img, err := im.inflight.Do(ctx, key, func(ctx context.Context) (*memImage, error) {
		im.mu.Lock()
		if img, ok := im.items.Get(key); ok {
			im.mu.Unlock()
			return img, nil
		}
		im.mu.Unlock()
		if entry, ok := im.readDiskEntry(key); ok {
			im.mu.Lock()
			im.addLocked(entry)
			im.mu.Unlock()
			return entry, nil
		}
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		data, ct, err := load(fctx)
		if err != nil {
			return nil, err
		}
		if err := fctx.Err(); err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, ErrNotFound
		}
		if ct == "" {
			ct = sniff(data)
		}
		entry := &memImage{key: key, data: data, ct: ct, hasMeta: true}
		im.writeDiskEntry(fctx, key, entry)
		im.mu.Lock()
		im.addLocked(entry)
		im.mu.Unlock()
		return entry, nil
	})
	if err != nil {
		return nil, "", err
	}
	return img.data, img.ct, nil
}

// get caches local derived bytes (such as resized provider posters) in memory and on disk.
func (im *Images) get(ctx context.Context, key string, load func(context.Context) ([]byte, string, error)) ([]byte, string, error) {
	defer im.recordVaultUse(ctx, key)
	im.mu.Lock()
	if img, ok := im.items.Get(key); ok {
		im.mu.Unlock()
		im.noteDigest(ctx, img)
		return img.data, img.ct, nil
	}
	im.mu.Unlock()
	img, err := im.inflight.Do(ctx, key, func(ctx context.Context) (*memImage, error) {
		im.mu.Lock()
		if img, ok := im.items.Get(key); ok {
			im.mu.Unlock()
			return img, nil
		}
		im.mu.Unlock()
		img, err := im.loadShared(ctx, key, load)
		if err == nil {
			im.mu.Lock()
			im.addLocked(img)
			im.mu.Unlock()
		}
		return img, err
	})
	if err != nil {
		return nil, "", err
	}
	im.noteDigest(ctx, img)
	return img.data, img.ct, nil
}

// noteDigest hands img's Digest to the request (kitimages.NoteDigest), so the
// variant keys and ETags of a cached image are hashed once per entry, not
// once per request.
func (im *Images) noteDigest(ctx context.Context, img *memImage) {
	if img == nil || !kitimages.TracksDigests(ctx) {
		return
	}
	im.mu.Lock()
	if img.dig == nil {
		img.dig = kitimages.NewDigest(img.data)
	}
	d := img.dig
	im.mu.Unlock()
	kitimages.NoteDigest(ctx, d)
}

func (im *Images) loadShared(ctx context.Context, key string, load func(context.Context) ([]byte, string, error)) (*memImage, error) {
	if data, ct, ok := im.readDisk(key); ok {
		return &memImage{key: key, data: data, ct: ct}, nil
	}
	fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, ct, err := load(fctx)
	if err != nil {
		return nil, err
	}
	if err := fctx.Err(); err != nil {
		return nil, err
	}
	if im.vault != nil {
		im.writeVaultEntry(fctx, key, data, ct)
	} else {
		im.writeDisk(key, data)
	}
	return &memImage{key: key, data: data, ct: ct}, nil
}

func (im *Images) getImmutableURL(ctx context.Context, key string, client *http.Client, rawURL string) ([]byte, string, error) {
	return im.getImmutableURLWithPolicy(ctx, key, client, rawURL, nil)
}

func (im *Images) getImmutableURLWithPolicy(ctx context.Context, key string, client *http.Client, rawURL string, policy *imageFetchPolicy) ([]byte, string, error) {
	defer im.recordVaultUse(ctx, key)
	read := func() ([]byte, string, bool) {
		if policy == nil {
			return im.readDisk(key)
		}
		entry, ok := im.readDiskEntry(key)
		if !ok {
			return nil, "", false
		}
		ct := policy.contentType(entry.data)
		return entry.data, ct, ct != ""
	}
	im.mu.Lock()
	if img, ok := im.items.Get(key); ok {
		im.mu.Unlock()
		im.noteDigest(ctx, img)
		return img.data, img.ct, nil
	}
	if err, ok := im.negErrorLocked(key, im.now()); ok {
		im.mu.Unlock()
		return nil, "", err
	}
	if im.closed {
		im.mu.Unlock()
		return nil, "", errClosed
	}
	im.mu.Unlock()

	// A disk hit needs no download slot, even when the CDN queue is full.
	if data, ct, ok := read(); ok {
		img := &memImage{key: key, data: data, ct: ct}
		im.mu.Lock()
		im.addLocked(img)
		im.mu.Unlock()
		im.noteDigest(ctx, img)
		return data, ct, nil
	}

	if im.cachedArtworkOnly(ctx) {
		return nil, "", ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	// Detach the shared fetch from request-scoped context values (such as
	// TrackCachePolicy's noted digests) so a slow upstream fetch cannot pin
	// evicted artwork buffers after the leader request ends.
	fetchCtx := WithRemoteSource(context.Background(), remoteSource(ctx))
	if kept, _ := ctx.Value(keptArtworkKey{}).(bool); kept {
		fetchCtx = WithKeptArtwork(fetchCtx)
	}
	waitCtx, cancelWait := context.WithCancel(fetchCtx)
	defer cancelWait()
	stopWatch := context.AfterFunc(ctx, cancelWait)
	defer stopWatch()

	img, err := im.inflight.DoDetachedLimit(waitCtx, key, maxImmutablePending, func(ctx context.Context) (*memImage, error) {
		im.mu.Lock()
		if im.closed {
			im.mu.Unlock()
			return nil, errClosed
		}
		im.bg.Add(1) // under mu, so Close's Wait cannot miss it
		if img, ok := im.items.Get(key); ok {
			im.mu.Unlock()
			im.bg.Done()
			return img, nil
		}
		if err, ok := im.negErrorLocked(key, im.now()); ok {
			im.mu.Unlock()
			im.bg.Done()
			return nil, err
		}
		im.mu.Unlock()
		defer im.bg.Done()

		// A previous flight may have filled the disk cache before we joined.
		if data, ct, ok := read(); ok {
			img := &memImage{key: key, data: data, ct: ct}
			im.mu.Lock()
			im.addLocked(img)
			im.mu.Unlock()
			return img, nil
		}

		// The detached fetch outlives its callers but not the store.
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		defer context.AfterFunc(im.bgCtx, cancel)()
		select {
		case im.immutableSlots <- struct{}{}:
			defer func() { <-im.immutableSlots }()
		case <-fctx.Done():
			return nil, fctx.Err()
		}
		if err := fctx.Err(); err != nil { // cancelled while a slot freed
			return nil, err
		}
		res := im.fetchURLWithPolicy(fctx, client, rawURL, nil, false, policy)
		if res.err != nil {
			if !res.hostPaused && !errors.Is(res.err, context.Canceled) && !errors.Is(res.err, context.DeadlineExceeded) {
				if !res.permanent && !res.hasRetry {
					res.hasRetry = true
					res.retryAfter = im.now().Add(immutableTransientNegTTL)
				}
				im.recordNeg(key, res, im.now(), false)
			}
			return nil, res.err
		}
		im.clearNeg(key)
		img := &memImage{key: key, data: res.data, ct: res.ct}
		im.writeDiskEntry(fctx, key, img)
		im.mu.Lock()
		im.addLocked(img)
		im.mu.Unlock()
		return img, nil
	})
	if errors.Is(err, flight.ErrCapacity) {
		return nil, "", ErrBusy
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, context.Canceled) {
			return nil, "", ctxErr
		}
		return nil, "", err
	}
	im.noteDigest(ctx, img)
	return img.data, img.ct, nil
}

func (im *Images) getRevalidatingURL(ctx context.Context, key string, client *http.Client, rawURL string) ([]byte, string, error) {
	return im.getRevalidatingURLWithOptions(ctx, key, client, rawURL, false)
}

func (im *Images) getRevalidatingURLWithOptions(ctx context.Context, key string, client *http.Client, rawURL string, pluginArtwork bool) ([]byte, string, error) {
	if !pluginArtwork || !im.cachedArtworkOnly(ctx) {
		defer im.recordVaultUse(ctx, key)
	}
	host := urlHost(rawURL)
	im.mu.Lock()
	now := im.now()
	if img, ok := im.items.Get(key); ok {
		if !now.Before(img.expires) && !im.backoffActiveLocked(key, host, now) {
			im.startBackgroundRevalidateLocked(ctx, key, client, rawURL, img)
		}
		im.mu.Unlock()
		return img.data, img.ct, nil
	}
	if err, ok := im.negErrorLocked(key, now); ok {
		im.mu.Unlock()
		return nil, "", err
	}
	im.mu.Unlock()

	if im.cachedArtworkOnly(ctx) {
		if img, ok := im.readDiskEntry(key); ok {
			return img.data, img.ct, nil
		}
		return nil, "", ErrNotFound
	}

	img, err := im.inflight.Do(ctx, key, func(ctx context.Context) (*memImage, error) {
		im.mu.Lock()
		now := im.now()
		if img, ok := im.items.Get(key); ok {
			if !now.Before(img.expires) && !im.backoffActiveLocked(key, host, now) {
				im.startBackgroundRevalidateLocked(ctx, key, client, rawURL, img)
			}
			im.mu.Unlock()
			return img, nil
		}
		if err, ok := im.negErrorLocked(key, now); ok {
			im.mu.Unlock()
			return nil, err
		}
		im.mu.Unlock()

		if img, ok := im.readDiskEntry(key); ok {
			im.mu.Lock()
			im.addLocked(img)
			now = im.now()
			if !now.Before(img.expires) && !im.backoffActiveLocked(key, host, now) {
				im.startBackgroundRevalidateLocked(ctx, key, client, rawURL, img)
			}
			im.mu.Unlock()
			return img, nil
		}

		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if pluginArtwork {
			// Bound concurrent cold-cache fetches (for example a 40-100 album
			// library grid) so public artwork CDNs do not 429/503 or time out.
			select {
			case im.pluginArtworkSlots <- struct{}{}:
				defer func() { <-im.pluginArtworkSlots }()
			case <-fctx.Done():
				return nil, fctx.Err()
			}
		}
		res := im.fetchURL(fctx, client, rawURL, nil, true)
		if res.err != nil {
			if pluginArtwork {
				if !res.hostPaused && !errors.Is(res.err, context.Canceled) && !isTimeoutErr(res.err) && ctx.Err() == nil {
					if !res.permanent && !res.hasRetry {
						res.hasRetry = true
						res.retryAfter = im.now().Add(immutableTransientNegTTL)
					}
					im.recordNeg(key, res, im.now(), false)
				}
			} else if !res.hostPaused && ctx.Err() != context.Canceled {
				im.recordNeg(key, res, im.now(), false)
			}
			return nil, res.err
		}
		im.clearNeg(key)
		img := &memImage{
			key:          key,
			data:         res.data,
			ct:           res.ct,
			etag:         res.etag,
			lastModified: res.lastModified,
			cacheControl: res.cacheControl,
			expires:      res.expires,
			hasMeta:      true,
		}
		im.writeDiskEntry(fctx, key, img)
		im.mu.Lock()
		im.addLocked(img)
		im.mu.Unlock()
		return img, nil
	})
	if err != nil {
		return nil, "", err
	}
	return img.data, img.ct, nil
}

func (im *Images) startBackgroundRevalidateLocked(ctx context.Context, key string, client *http.Client, rawURL string, old *memImage) {
	if im.closed || im.cachedArtworkOnly(ctx) || im.revalidating[key] || len(im.revalidating) >= maxPosterFetches {
		return
	}
	im.revalidating[key] = true
	oldCopy := *old
	bgCtx := WithRemoteSource(im.bgCtx, remoteSource(ctx))
	if client == im.guardedClient {
		bgCtx, _ = safefetch.CopyTrustFor(bgCtx, ctx, rawURL)
	}
	go func() {
		defer func() {
			im.mu.Lock()
			delete(im.revalidating, key)
			im.revalCond.Broadcast()
			im.mu.Unlock()
		}()
		fctx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
		defer cancel()
		res := im.fetchURL(fctx, client, rawURL, &oldCopy, true)
		if res.err != nil {
			if !res.hostPaused && bgCtx.Err() == nil {
				im.recordNeg(key, res, im.now(), true)
			}
			return
		}
		im.clearNeg(key)
		updated := &memImage{
			key:          key,
			data:         oldCopy.data,
			ct:           oldCopy.ct,
			etag:         res.etag,
			lastModified: res.lastModified,
			cacheControl: res.cacheControl,
			expires:      res.expires,
			hasMeta:      true,
		}
		if !res.notModified {
			updated.data = res.data
			updated.ct = res.ct
		}
		im.writeDiskEntry(fctx, key, updated)
		im.mu.Lock()
		im.addLocked(updated)
		im.mu.Unlock()
	}()
}

type fetchResult struct {
	status       int
	notModified  bool
	hostPaused   bool
	permanent    bool
	hasRetry     bool
	retryAfter   time.Time
	data         []byte
	ct           string
	etag         string
	lastModified string
	cacheControl string
	expires      time.Time
	err          error
}

func (im *Images) fetchURL(ctx context.Context, client *http.Client, rawURL string, old *memImage, withValidators bool) fetchResult {
	return im.fetchURLWithPolicy(ctx, client, rawURL, old, withValidators, nil)
}

type imageFetchPolicy struct {
	maxBytes    int
	contentType func([]byte) string
}

func (im *Images) fetchURLWithPolicy(ctx context.Context, client *http.Client, rawURL string, old *memImage, withValidators bool, policy *imageFetchPolicy) fetchResult {
	host := urlHost(rawURL)
	transport, _ := client.Transport.(pluginArtworkTransport)
	noteHost := func(host string, result fetchResult) {
		if transport.plugin != "" {
			im.noteScopedHost(ctx, host, transport.plugin, result)
		} else {
			im.noteHost(ctx, host, result)
		}
	}
	now := im.now()
	startSeq, pausedUntil := im.hostBackoff.Admit(host, now)
	if !pausedUntil.IsZero() {
		return fetchResult{
			hostPaused: true,
			err:        fmt.Errorf("artwork: host %s paused until %s", host, pausedUntil.Format(time.RFC3339)),
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fetchResult{permanent: true, err: err}
	}
	req.Header.Set("User-Agent", httpclient.UserAgent())
	if withValidators && old != nil {
		setConditionalHeaders(req, old.etag, old.lastModified)
	}
	resp, err := client.Do(req)
	now = im.now()
	if err != nil {
		// A redirect may fail at a different host. The outer URL error also
		// includes the image URL, which should never enter health or logs.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			if failedHost := urlHost(requestErr.URL); failedHost != "" && failedHost != host {
				noteHost(host, fetchResult{status: http.StatusFound})
				host = failedHost
			}
			noteHost(host, fetchResult{err: requestErr.Err})
		} else {
			noteHost(host, fetchResult{err: err})
		}
		return fetchResult{err: err}
	}
	defer resp.Body.Close()
	noteHost(host, fetchResult{status: resp.StatusCode})
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Host != req.URL.Host {
		if finalHost := urlHost(resp.Request.URL.String()); finalHost != host {
			noteHost(finalHost, fetchResult{status: resp.StatusCode})
		}
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		retryDelay := parseRetryAfter(resp.Header, now, hostMaxBackoff)
		_, isPluginArtwork := client.Transport.(pluginArtworkTransport)
		if (!withValidators || isPluginArtwork) && retryDelay == 0 {
			retryDelay = immutableHostBackoffDefault
		}
		until := im.hostBackoff.Pause(host, now, retryDelay)
		if resp.Request != nil && resp.Request.URL != nil {
			if finalHost := urlHost(resp.Request.URL.String()); finalHost != "" && finalHost != host {
				im.hostBackoff.Pause(finalHost, now, retryDelay)
			}
		}
		return fetchResult{
			status:     resp.StatusCode,
			hasRetry:   retryDelay > 0,
			retryAfter: until,
			err:        fmt.Errorf("artwork: fetch %s: %s", rawURL, resp.Status),
		}
	case resp.StatusCode == http.StatusNotModified && withValidators && old != nil:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		im.hostBackoff.Success(host, startSeq)
		etag, lastMod, cc, expires, _ := parseCacheHeaders(
			resp.Header, http.StatusNotModified, old.etag, old.lastModified, old.cacheControl, now, im.urlCachePolicy(),
		)
		return fetchResult{
			status:       http.StatusNotModified,
			notModified:  true,
			data:         old.data,
			ct:           old.ct,
			etag:         etag,
			lastModified: lastMod,
			cacheControl: cc,
			expires:      expires,
		}
	case resp.StatusCode == http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fetchResult{status: http.StatusNotFound, permanent: true, err: ErrNotFound}
	case resp.StatusCode != http.StatusOK:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fetchResult{status: resp.StatusCode, err: fmt.Errorf("artwork: fetch %s: %s", rawURL, resp.Status)}
	}

	limit := maxImageBytes
	if policy != nil {
		limit = policy.maxBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return fetchResult{err: err}
	}
	if len(data) > limit {
		return fetchResult{status: http.StatusOK, permanent: true, err: fmt.Errorf("artwork: %s is too large", rawURL)}
	}
	ct := sniff(data)
	if policy != nil {
		ct = policy.contentType(data)
	}
	if _, pluginArtwork := client.Transport.(pluginArtworkTransport); pluginArtwork && len(data) != 0 {
		ct, err = validatedPluginArtworkType(data, ct)
		if err != nil {
			return fetchResult{status: http.StatusOK, err: err}
		}
	}
	if len(data) == 0 || !strings.HasPrefix(ct, "image/") {
		return fetchResult{status: http.StatusOK, permanent: true, err: fmt.Errorf("artwork: %s is not an image", rawURL)}
	}
	im.hostBackoff.Success(host, startSeq)
	res := fetchResult{status: http.StatusOK, data: data, ct: ct}
	if withValidators {
		res.etag, res.lastModified, res.cacheControl, res.expires, _ = parseCacheHeaders(
			resp.Header, http.StatusOK, "", "", "", now, im.urlCachePolicy(),
		)
	}
	return res
}

func validatedPluginArtworkType(data []byte, contentType string) (string, error) {
	if contentType == "image/svg+xml" {
		return contentType, validateSVG(data)
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	return "image/" + format, nil
}

// PluginRasterType checks the raster envelope before delivering plugin-owned
// bytes. This also bounds decoded pixel allocation when a transform is used.
func PluginRasterType(data []byte) (string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || !kitimages.WithinRasterBudget(cfg) {
		return "", errors.New("invalid raster artwork")
	}
	switch format {
	case "png", "jpeg", "webp", "gif":
		return "image/" + format, nil
	default:
		return "", errors.New("unsupported raster artwork")
	}
}

func (im *Images) negErrorLocked(key string, now time.Time) (error, bool) {
	e, ok := im.negCache.Peek(key)
	if !ok || e.revalOnly || !now.Before(e.until) {
		return nil, false
	}
	im.negCache.Get(key)
	return e.err, true
}

func (im *Images) backoffActiveLocked(key, host string, now time.Time) bool {
	if _, paused := im.hostPausedUntil(host, now); paused {
		return true
	}
	if e, ok := im.negCache.Peek(key); ok && now.Before(e.until) {
		return true
	}
	return false
}

func (im *Images) recordNeg(key string, res fetchResult, now time.Time, revalOnly bool) {
	// A URL may become allowed as soon as its owning source is identified.
	// Keeping a public-only refusal here would hide that policy change for the
	// normal 15 minute-to-6 hour transient backoff window.
	if errors.Is(res.err, safefetch.ErrBlocked) || errors.Is(res.err, errPluginArtworkDenied) {
		return
	}
	im.mu.Lock()
	defer im.mu.Unlock()
	failures := 1
	if prev, ok := im.negCache.Peek(key); ok {
		failures = prev.failures + 1
	}
	var until time.Time
	switch {
	case res.permanent:
		until = now.Add(negPermanentTTL)
		failures = 1
	case res.hasRetry:
		until = res.retryAfter
	default:
		shift := min(failures-1, 6)
		d := min(negInitialTTL<<shift, negMaxTTL)
		until = now.Add(d)
	}
	im.negCache.Add(key, &negEntry{
		err:       res.err,
		until:     until,
		failures:  failures,
		revalOnly: revalOnly,
	})
}

func (im *Images) clearNeg(key string) {
	im.mu.Lock()
	im.negCache.Remove(key)
	im.mu.Unlock()
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (im *Images) hostPausedUntil(host string, now time.Time) (time.Time, bool) {
	_, until := im.hostBackoff.Admit(host, now)
	return until, !until.IsZero()
}

func urlHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	h := strings.ToLower(u.Host)
	if (u.Scheme == "http" && strings.HasSuffix(h, ":80")) || (u.Scheme == "https" && strings.HasSuffix(h, ":443")) {
		if host, _, err := net.SplitHostPort(h); err == nil {
			if strings.Contains(host, ":") {
				return "[" + host + "]"
			}
			return host
		}
	}
	return h
}

func sniff(data []byte) string {
	ct := http.DetectContentType(data)
	if strings.HasPrefix(ct, "text/xml") || strings.HasPrefix(ct, "text/plain") {
		if strings.Contains(string(data[:min(len(data), 512)]), "<svg") {
			return "image/svg+xml"
		}
	}
	return ct
}

func (im *Images) addLocked(img *memImage) {
	// One image may take at most a quarter of the memory budget.
	if int64(len(img.data)) > im.o.MemoryBytes/4 {
		return
	}
	im.items.Add(img.key, img)
}

// Disk layout: <dir>/<sha1(key)[:2]>/<sha1(key)>, content type sniffed on read.
func (im *Images) diskPath(key string) string {
	sum := sha1.Sum([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(im.o.Dir, h[:2], h)
}

func (im *Images) readDiskRaw(key string) ([]byte, time.Time, bool) {
	if im.vault != nil {
		data, _, used, ok := im.vaultRead(key)
		return data, used, ok
	}
	if im.o.Dir == "" {
		return nil, time.Time{}, false
	}
	p := im.diskPath(key)
	f, err := os.Open(p)
	if err != nil {
		return nil, time.Time{}, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return nil, time.Time{}, false
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return nil, time.Time{}, false
	}
	im.diskTouch(p, fi)
	return data, fi.ModTime(), true
}

func (im *Images) readDisk(key string) ([]byte, string, bool) {
	if im.vault != nil {
		data, ct, _, ok := im.vaultRead(key)
		return artworkPayload(data), ct, ok
	}
	data, _, ok := im.readDiskRaw(key)
	if !ok {
		return nil, "", false
	}
	data = artworkPayload(data)
	return data, sniff(data), true
}

func (im *Images) readDiskEntry(key string) (*memImage, bool) {
	raw, mod, ok := im.readDiskRaw(key)
	if !ok {
		return nil, false
	}
	if bytes.HasPrefix(raw, []byte(diskMetaMagic)) {
		rest := raw[len(diskMetaMagic):]
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return nil, false
		}
		var meta diskImageMeta
		if json.Unmarshal(rest[:nl], &meta) != nil {
			return nil, false
		}
		body := rest[nl+1:]
		if len(body) == 0 {
			return nil, false
		}
		ct := meta.ContentType
		if ct == "" {
			ct = sniff(body)
		}
		return &memImage{
			key:          key,
			data:         body,
			ct:           ct,
			etag:         meta.ETag,
			lastModified: meta.LastModified,
			cacheControl: meta.CacheControl,
			expires:      meta.Expires,
			hasMeta:      true,
		}, true
	}
	return &memImage{
		key:     key,
		data:    raw,
		ct:      sniff(raw),
		expires: mod.Add(im.urlCachePolicy().Floor),
	}, true
}

func (im *Images) writeDiskEntry(ctx context.Context, key string, img *memImage) {
	if im.vault != nil && !img.hasMeta {
		im.writeVaultEntry(ctx, key, img.data, img.ct)
		return
	}
	if !img.hasMeta {
		im.writeDisk(key, img.data)
		return
	}
	metaBytes, err := json.Marshal(diskImageMeta{
		ContentType:  img.ct,
		ETag:         img.etag,
		LastModified: img.lastModified,
		CacheControl: img.cacheControl,
		Expires:      img.expires,
	})
	if err != nil {
		return
	}
	buf := frameArtwork(metaBytes, img.data)
	if im.vault != nil {
		im.writeVaultEntry(ctx, key, buf, img.ct)
	} else {
		im.writeDisk(key, buf)
	}
}

func (im *Images) writeDisk(key string, data []byte) {
	if im.o.Dir == "" {
		return
	}
	size := int64(len(data))
	budget := im.o.DiskBytes
	// Reserve staging space as well as published cache bytes. Allow one
	// image worth of headroom so eviction can stay off the request path.
	headroom := min(budget, int64(maxImageBytes)+64<<10)
	im.diskMu.Lock()
	over := im.diskUsed > budget
	if size > budget || size > budget+headroom-im.diskUsed-im.diskReserved {
		im.diskMu.Unlock()
		if over {
			im.scheduleTrim()
		}
		return
	}
	im.diskReserved += size
	im.diskMu.Unlock()
	defer func() {
		im.diskMu.Lock()
		im.diskReserved -= size
		im.diskMu.Unlock()
	}()
	p := im.diskPath(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(p), filepath.Base(p)+".*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return
	}
	_ = os.Chmod(tmp, 0o644)
	im.diskMu.Lock()
	if err := os.Rename(tmp, p); err != nil {
		im.diskMu.Unlock()
		_ = os.Remove(tmp)
		return
	}
	im.diskPutLocked(p, size)
	over = im.diskUsed > budget
	im.diskMu.Unlock()
	if over {
		im.scheduleTrim() // eviction never runs on the request path
	}
}

// diskPutLocked records p as the newest file, replacing any earlier entry.
func (im *Images) diskPutLocked(p string, size int64) {
	if old, ok := im.diskIdx[p]; ok {
		im.diskLRU.Remove(old.elem)
		im.diskUsed -= old.size
	}
	e := &diskEntry{path: p, size: size}
	e.elem = im.diskLRU.PushFront(e)
	im.diskIdx[p] = e
	im.diskUsed += size
}

func (im *Images) diskTouch(p string, read os.FileInfo) {
	now := im.now()
	im.diskMu.Lock()
	defer im.diskMu.Unlock()

	// Read the current identity under the same lock used for replacement,
	// removal and reconciliation. A read of an old inode cannot touch a
	// replacement or restore accounting for an already removed file.
	current, err := os.Stat(p)
	if err != nil || !os.SameFile(read, current) {
		return
	}
	_ = os.Chtimes(p, now, now) // recency across restarts
	if e, ok := im.diskIdx[p]; ok {
		im.diskLRU.MoveToFront(e.elem)
		return
	}
	// Startup may have scanned this file but not indexed it yet. Record this
	// hit now so reconcile preserves its recency and counts its bytes once.
	im.diskPutLocked(p, current.Size())
}

// removeDisk deletes a cached file and its accounting together.
// A file that cannot be unlinked stays accounted for.
func (im *Images) removeDisk(p string) {
	im.diskMu.Lock()
	defer im.diskMu.Unlock()
	im.removeLocked(p)
}

// removeLocked unlinks p and drops its entry only if the file is gone (or was
// already). On any other failure the entry stays, marked stuck, so the byte
// count still matches what is on disk. It reports whether the file is gone.
func (im *Images) removeLocked(p string) bool {
	err := im.removeFile(p)
	gone := err == nil || errors.Is(err, os.ErrNotExist)
	e, ok := im.diskIdx[p]
	if !ok {
		return gone
	}
	if gone {
		im.diskLRU.Remove(e.elem)
		delete(im.diskIdx, p)
		im.diskUsed -= e.size
		return true
	}
	e.stuck = true
	im.diskLRU.MoveToFront(e.elem) // out of the evictor's way
	return false
}

func (im *Images) removeFile(p string) error {
	if im.o.removeHook != nil {
		if err := im.o.removeHook(p); err != nil {
			return err
		}
	}
	return os.Remove(p)
}

// reconcileDisk indexes the files an earlier run left in the cache directory
// (oldest by modification time evicted first), then trims to budget. It walks
// the directory once, off the request path. Files written since the store
// opened are newer and keep their entries.
func (im *Images) reconcileDisk() {
	defer im.bg.Done()
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	opened := time.Now().Add(-time.Second) // tmp files newer than this are live writes
	_ = filepath.WalkDir(im.o.Dir, func(p string, d os.DirEntry, err error) error {
		if im.bgCtx.Err() != nil {
			return im.bgCtx.Err()
		}
		if err != nil || d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".tmp") {
			if fi.ModTime().Before(opened) {
				_ = os.Remove(p) // a write interrupted by an earlier run
			}
			return nil
		}
		files = append(files, file{p, fi.ModTime()})
		return nil
	})
	if im.bgCtx.Err() != nil {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if im.o.scanHook != nil {
		im.o.scanHook()
	}
	// The scan is a snapshot: files may have been deleted or replaced since.
	// Index in short chunks, and stat each file under the lock. Every delete
	// and replace holds that lock, so a file seen here is the file that is on
	// disk, at its current size, and one that is gone is skipped. A file
	// already indexed was written or read since the scan and keeps its entry.
	for start := 0; start < len(files); start += reconcileChunk {
		if im.bgCtx.Err() != nil {
			return
		}
		if start > 0 && im.o.chunkHook != nil {
			im.o.chunkHook()
		}
		end := min(start+reconcileChunk, len(files))
		im.diskMu.Lock()
		for _, f := range files[start:end] {
			if _, ok := im.diskIdx[f.path]; ok {
				continue
			}
			fi, err := os.Stat(f.path)
			if err != nil || fi.IsDir() {
				continue
			}
			e := &diskEntry{path: f.path, size: fi.Size()}
			e.elem = im.diskLRU.PushBack(e)
			im.diskIdx[f.path] = e
			im.diskUsed += e.size
		}
		im.diskMu.Unlock()
	}
	im.diskMu.Lock()
	over := im.o.DiskBytes > 0 && im.diskUsed > im.o.DiskBytes
	im.diskMu.Unlock()
	if over {
		im.scheduleTrim()
	}
}

// reconcileChunk bounds how many files reconcile indexes per lock hold.
const reconcileChunk = 128

// scheduleTrim starts the single background evictor, or asks the running one
// to go round again. It never blocks on eviction.
func (im *Images) scheduleTrim() {
	im.mu.Lock()
	if im.closed {
		im.mu.Unlock()
		return
	}
	if im.trimRunning {
		im.trimAgain = true
		im.mu.Unlock()
		return
	}
	im.trimRunning = true
	im.bg.Add(1)
	im.mu.Unlock()
	go im.trimLoop()
}

func (im *Images) trimLoop() {
	defer im.bg.Done()
	for {
		im.evictToTarget()
		im.mu.Lock()
		if !im.trimAgain || im.closed {
			im.trimRunning = false
			im.mu.Unlock()
			return
		}
		im.trimAgain = false
		im.mu.Unlock()
	}
}

// evictToTarget removes least recently used files until the cache is at 90%
// of its budget. It picks a victim under the lock, and removes it only if the
// same entry is still the oldest when it takes the lock again, so a file that
// was rewritten or read in between is never deleted.
func (im *Images) evictToTarget() {
	target := im.o.DiskBytes * 9 / 10
	for im.bgCtx.Err() == nil {
		im.diskMu.Lock()
		victim := im.oldestEvictableLocked()
		if im.diskUsed <= target || victim == nil {
			im.diskMu.Unlock()
			return
		}
		im.diskMu.Unlock()
		if im.o.evictHook != nil {
			im.o.evictHook(victim.path)
		}
		im.diskMu.Lock()
		// A failed unlink leaves the entry, marked stuck, and the next pass
		// moves on to the next oldest file.
		if im.diskIdx[victim.path] == victim && !victim.stuck && im.oldestEvictableLocked() == victim {
			im.removeLocked(victim.path)
		}
		im.diskMu.Unlock()
	}
}

// oldestEvictableLocked is the least recently used entry whose removal has not
// failed, or nil.
func (im *Images) oldestEvictableLocked() *diskEntry {
	for el := im.diskLRU.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*diskEntry); !e.stuck {
			return e
		}
	}
	return nil
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasSuffix(d.Name(), ".tmp") {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// trimDir deletes the least recently used files until the directory is
// under target bytes, and returns the new size.
func trimDir(dir string, target int64) int64 {
	type file struct {
		path string
		size int64
		mod  time.Time
	}
	var files []file
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasSuffix(d.Name(), ".tmp") {
			if fi, err := d.Info(); err == nil {
				files = append(files, file{p, fi.Size(), fi.ModTime()})
				total += fi.Size()
			}
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= target {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
	return total
}
