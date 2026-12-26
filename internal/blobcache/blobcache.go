// Package blobcache is Ether's on-disk whole-blob cache for plugin content
// kinds (spec §5.4, §15.5). Each library owns an isolated namespace with its
// own directory, persistent index, quota, and optional TTL, while all
// production file reservations share the playback cache budget and disk floor.
package blobcache

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// Default budget constants (spec §15.5).
const (
	DefaultMaxBytes   int64 = 2 << 30  // 2 GiB per library default
	DefaultSharedCap  int64 = 10 << 30 // 10 GiB shared cap across libraries
	sharedDiskPercent int64 = 20       // 5% of total disk (total / 20)
	defaultSweepEvery       = 15 * time.Minute
	atimeSaveDebounce       = 30 * time.Second
)

var (
	// ErrNotFound is returned when a blob reference or key is not in the cache.
	ErrNotFound = errors.New("blobcache: blob not found")
	// ErrTooLarge is returned when a blob exceeds the namespace or shared quota.
	ErrTooLarge = errors.New("blobcache: blob exceeds quota")
	// ErrQuotaFull is returned when a write or reservation cannot fit because
	// the namespace quota or shared cap is currently occupied by non-evictable
	// data (such as open blobs or active partials) or tight disk headroom.
	// Errors matching ErrQuotaFull also match ErrTooLarge via errors.Is.
	ErrQuotaFull = errors.New("blobcache: quota reached")
	// ErrClosed is returned on mutating operations after Close.
	ErrClosed = errors.New("blobcache: cache closed")
	// ErrBadRef is returned when a blob reference is not "blob:<64-hex>".
	ErrBadRef = errors.New("blobcache: invalid blob reference")
)

type quotaFullError struct {
	msg string
}

func (e quotaFullError) Error() string { return e.msg }

func (e quotaFullError) Is(target error) bool {
	return target == ErrTooLarge || target == ErrQuotaFull
}

func quotaFullErrorf(format string, args ...any) error {
	return quotaFullError{
		msg: fmt.Sprintf("%s: %s", ErrTooLarge.Error(), fmt.Sprintf(format, args...)),
	}
}

// Ref is a content-addressed blob reference ("blob:<sha256>").
type Ref string

// String returns the canonical "blob:<sha256>" form.
func (r Ref) String() string { return string(r) }

// Hash returns the 64-character lowercase hex SHA-256 digest of r, or an error
// if r is not a valid blob reference.
func (r Ref) Hash() (string, error) {
	return ParseRef(string(r))
}

// ParseRef validates a "blob:<sha256>" string and returns its lowercase 64-char
// hex digest.
func ParseRef(raw string) (string, error) {
	hexPart, ok := strings.CutPrefix(strings.TrimSpace(raw), "blob:")
	if !ok || len(hexPart) != 64 {
		return "", ErrBadRef
	}
	b, err := hex.DecodeString(hexPart)
	if err != nil || len(b) != sha256.Size {
		return "", ErrBadRef
	}
	return strings.ToLower(hexPart), nil
}

// Quota configures a library namespace's maximum bytes and optional TTL.
// A zero MaxBytes uses DefaultMaxBytes (2 GiB).
type Quota struct {
	MaxBytes int64
	TTL      time.Duration
}

// EffectiveMaxBytes returns the library ceiling. A zero quota inherits the pool.
func (q Quota) EffectiveMaxBytes() int64 {
	if q.MaxBytes <= 0 {
		return 1<<63 - 2
	}
	return q.MaxBytes
}

// ByteSource is a random-access, closable byte stream with size, name and MIME
// metadata. It matches kindstream.ByteSource and also implements io.ReadSeekCloser.
type ByteSource interface {
	io.ReaderAt
	io.ReadSeekCloser
	Size() int64
	Name() string
	MIME() string
}

// Options configures a Cache.
type Options struct {
	Disabled        bool // keep the cache interface available without opening disk storage
	CheckVolume     func() error
	Unified         bool
	Shared          bool
	PoolCapacity    func() int64
	PrepareFileRoom func(additional int64) (segcache.PreparedFileRoom, error) // runs before acquiring the allocation lock
	MakeFileRoom    func(accounted, unwritten, additional int64, candidates segcache.FileCandidates) error
	MakeStagingRoom func(accounted, unwritten, additional int64, candidates segcache.FileCandidates) error

	Logger              *slog.Logger
	DiskUsage           segcache.DiskUsageFunc
	ConfiguredSharedCap func() int64  // Positive overrides the automatic size and percentage limits.
	SharedCap           int64         // 0 = DefaultSharedCap (10 GiB)
	SweepPeriod         time.Duration // 0 = 15m; negative disables background ticker
	Now                 func() time.Time
}

// Cache manages per-library blob namespaces under a root directory.
type Cache struct {
	poolMu         sync.Mutex
	allocationFile *os.File // guarded by poolMu
	options        Options

	dir                 string
	logger              *slog.Logger
	gateDebug           bool // logger is the process default: ask debuggate, not just the logger
	sharedCap           int64
	configuredSharedCap func() int64
	now                 func() time.Time

	floorMu sync.Mutex
	diskFn  segcache.DiskUsageFunc

	evictMu sync.Mutex // serializes global cap eviction and cross-namespace reservations

	mu         sync.Mutex
	closed     bool
	namespaces map[string]*Namespace
	pluginLibs map[string]map[string]bool // pluginID -> set of libraryKeys

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// Open opens or creates a blob cache rooted at dir.
func Open(dir string, opts ...Options) (_ *Cache, openErr error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("blobcache: empty root directory")
	}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Shared {
		o.Unified = true
	}
	gateDebug := o.Logger == nil
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	sharedCap := o.SharedCap
	if sharedCap <= 0 {
		sharedCap = DefaultSharedCap
	}
	c := &Cache{
		options: o, dir: dir,
		logger:              o.Logger.With("component", "blobcache"),
		gateDebug:           gateDebug,
		sharedCap:           sharedCap,
		configuredSharedCap: o.ConfiguredSharedCap,
		now:                 o.Now,
		diskFn:              o.DiskUsage,
		namespaces:          make(map[string]*Namespace),
		pluginLibs:          make(map[string]map[string]bool),
		stopCh:              make(chan struct{}),
		doneCh:              make(chan struct{}),
	}
	if o.Disabled {
		close(c.doneCh)
		return c, nil
	}
	if o.CheckVolume != nil {
		if err := o.CheckVolume(); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("blobcache: mkdir %s: %w", dir, err)
	}
	if o.Shared {
		f, err := os.OpenFile(filepath.Join(dir, ".staging.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		f.Close()
		c.allocationFile, err = os.OpenFile(filepath.Join(dir, ".allocation.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		defer func() {
			if openErr != nil && c.allocationFile != nil {
				c.allocationFile.Close()
			}
		}()
	}
	if o.Unified {
		unlock, err := c.lockPool(context.Background())
		if err != nil {
			return nil, err
		}
		defer unlock()
		if o.Shared {
			if err := os.Remove(filepath.Join(dir, ".idle-usage")); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	// Load any existing namespaces on disk so shared usage accounting is complete.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("blobcache: readdir %s: %w", dir, err)
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		ns, err := c.openNamespaceLocked(e.Name(), Quota{})
		if err != nil {
			if o.Unified || errors.Is(err, errIndexLoad) {
				return nil, err
			}
			c.logger.Warn("blobcache: skipping unreadable namespace", "library", e.Name(), "err", err)
			continue
		}
		if err := ns.recoverPublication(); err != nil {
			return nil, err
		}
		c.namespaces[e.Name()] = ns
	}
	period := o.SweepPeriod
	if period == 0 {
		period = defaultSweepEvery
	}
	if period > 0 {
		go c.sweepLoop(period)
	} else {
		close(c.doneCh)
	}
	return c, nil
}

func (c *Cache) sweepLoop(period time.Duration) {
	defer close(c.doneCh)
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-t.C:
			c.SweepAll()
		}
	}
}

// Close stops background sweeping and flushes namespace indexes.
func (c *Cache) Close() error {
	c.mu.Lock()
	c.closed = true
	nss := make([]*Namespace, 0, len(c.namespaces))
	for _, ns := range c.namespaces {
		nss = append(nss, ns)
	}
	c.mu.Unlock()

	c.stopOnce.Do(func() {
		close(c.stopCh)
		<-c.doneCh
	})
	for _, ns := range nss {
		if c.options.Shared {
			continue
		}
		ns.flushIndex()
	}
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	if c.allocationFile != nil {
		err := c.allocationFile.Close()
		c.allocationFile = nil
		return err
	}
	return nil
}

// SetDiskUsage sets or updates the volume free-space measurement callback.
func (c *Cache) SetDiskUsage(fn segcache.DiskUsageFunc) {
	c.floorMu.Lock()
	c.diskFn = fn
	c.floorMu.Unlock()
	c.SweepAll()
}

// BindPluginLibrary associates libraryKey with pluginID so HostKindBackends
// CacheOpen can scope blob lookups to the calling plugin's own libraries.
func (c *Cache) BindPluginLibrary(pluginID, libraryKey string) {
	if pluginID == "" || libraryKey == "" {
		return
	}
	c.mu.Lock()
	set := c.pluginLibs[pluginID]
	if set == nil {
		set = make(map[string]bool)
		c.pluginLibs[pluginID] = set
	}
	first := !set[libraryKey]
	set[libraryKey] = true
	c.mu.Unlock()
	if first && c.options.Shared {
		c.Namespace(libraryKey, Quota{})
	}
}

// Namespace returns (creating if needed) the per-library blob namespace for
// libraryKey and applies quota.
func (c *Cache) Namespace(libraryKey string, quota Quota) *Namespace {
	ns, err := c.namespace(libraryKey, quota)
	if err != nil {
		key := sanitizeNamespaceKey(libraryKey)
		c.logger.Warn("blobcache: create namespace failed", "library", key, "err", err)
		ns = newEmptyNamespace(c, key, quota)
		if !c.options.Shared {
			ns.unavailable = err
		}
	}
	return ns
}

func (c *Cache) namespace(libraryKey string, quota Quota) (*Namespace, error) {
	key := sanitizeNamespaceKey(libraryKey)
	trimmed := strings.TrimSpace(libraryKey)
	c.mu.Lock()
	defer c.mu.Unlock()
	ns, ok := c.namespaces[key]
	if !ok {
		var err error
		ns, err = c.openNamespaceLocked(key, quota)
		if err != nil {
			return nil, err
		}
		if trimmed != "" {
			ns.libraryKey = trimmed
		}
		c.namespaces[key] = ns
	} else if trimmed != "" || quota.MaxBytes > 0 || quota.TTL > 0 {
		ns.mu.Lock()
		if trimmed != "" && (ns.libraryKey == "" || ns.libraryKey == ns.key) {
			ns.libraryKey = trimmed
		}
		if quota.MaxBytes > 0 || quota.TTL > 0 {
			ns.declared = quota
			ns.applyQuotaLocked()
		}
		ns.mu.Unlock()
	}
	return ns, nil
}

// SweepAll sweeps every namespace and enforces the shared cap and disk floor.
func (c *Cache) SweepAll() {
	_ = c.SweepAllContext(context.Background())
}

// SweepAllContext checks cancellation between namespaces.
func (c *Cache) SweepAllContext(ctx context.Context) error {
	unlock, err := c.guard(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	c.mu.Lock()
	nss := make([]*Namespace, 0, len(c.namespaces))
	for _, ns := range c.namespaces {
		nss = append(nss, ns)
	}
	c.mu.Unlock()
	for _, ns := range nss {
		if err := ctx.Err(); err != nil {
			return err
		}
		ns.sweep(0, "")
	}
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	c.enforceGlobalLimitLocked(0, nil, "")
	return ctx.Err()
}

// TotalStats returns aggregate bytes and blob count across all namespaces.
func (c *Cache) TotalStats() (bytes int64, blobs int) {
	if c.options.Shared {
		unlock, err := c.readGuard()
		if err != nil {
			return 0, 0
		}
		defer unlock()
	}
	for _, ns := range c.listNamespaces() {
		b, n := ns.storedStats()
		bytes += b
		blobs += n
	}
	return bytes, blobs
}

func (c *Cache) totalAccounted() int64 {
	accounted, _ := c.usage()
	return accounted
}

// EffectiveSharedCap computes the global cap across all plugin libraries,
// applying the free-space reserve to both automatic and owner-configured caps.
func (c *Cache) EffectiveSharedCap() int64 {
	if c.options.Disabled {
		return 0
	}
	if c.options.Unified {
		if c.options.PoolCapacity != nil {
			return c.options.PoolCapacity()
		}
		return 1<<63 - 2
	}
	capBytes := c.sharedCap
	var configured int64
	if c.configuredSharedCap != nil {
		configured = c.configuredSharedCap()
	}
	if configured > 0 {
		capBytes = configured
	}
	c.floorMu.Lock()
	diskFn := c.diskFn
	c.floorMu.Unlock()
	if diskFn == nil {
		return capBytes
	}
	used, _ := c.TotalStats()
	total, free, err := diskFn()
	if err != nil || total <= 0 {
		return capBytes
	}
	fivePct := total / sharedDiskPercent
	if configured <= 0 && fivePct < capBytes {
		capBytes = fivePct
	}
	floor := segcache.MinFreeBytes(total)
	avail := max(used+free-floor, 0)
	if avail < capBytes {
		capBytes = avail
	}
	return capBytes
}

// globalCandidate pairs a namespace with one of its evictable entries.
type globalCandidate struct {
	ns       *Namespace
	hash     string
	lastOpen int64
	size     int64
}

// enforceGlobalLimit evicts idle partials and least-recently-opened non-open
// blobs across all namespaces until totalAccounted() + need <= EffectiveSharedCap().
// Active partials and currently open blobs are never evicted.
func (c *Cache) enforceGlobalLimit(need int64) {
	c.enforceGlobalLimitProtected(need, nil, "")
}

func (c *Cache) enforceGlobalLimitProtected(need int64, protectNS *Namespace, protectHash string) {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	c.enforceGlobalLimitLocked(need, protectNS, protectHash)
}

func (c *Cache) enforceGlobalLimitLocked(need int64, protectNS *Namespace, protectHash string) {
	c.enforceGlobalLimitWithCredit(need, 0, protectNS, protectHash)
}

func (c *Cache) enforceGlobalLimitWithCredit(need, credit int64, protectNS *Namespace, protectHash string) {
	if need < 0 {
		need = 0
	}
	limit := c.EffectiveSharedCap()
	target := limit
	if need <= limit {
		target = limit - need
	}
	accounted := c.totalAccounted() - credit
	if accounted <= target {
		return
	}
	c.mu.Lock()
	nss := make([]*Namespace, 0, len(c.namespaces))
	for _, ns := range c.namespaces {
		nss = append(nss, ns)
	}
	c.mu.Unlock()

	// Evict idle incomplete partials oldest-first before touching completed blobs.
	for _, pc := range c.collectIdlePartials(nss) {
		if accounted <= target {
			break
		}
		if freed := pc.ns.evictPartial(pc.id); freed > 0 {
			accounted -= freed
		}
	}
	if accounted <= target {
		return
	}

	var cands []globalCandidate
	for _, ns := range nss {
		ns.mu.Lock()
		for h, e := range ns.blobs {
			if (ns == protectNS && h == protectHash) || fileDisposition(e, ns.isOpenLocked(h)) != fileIdle {
				continue
			}
			cands = append(cands, globalCandidate{
				ns:       ns,
				hash:     h,
				lastOpen: e.LastOpen,
				size:     e.Size,
			})
		}
		ns.mu.Unlock()
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].lastOpen != cands[j].lastOpen {
			return cands[i].lastOpen < cands[j].lastOpen
		}
		return cands[i].hash < cands[j].hash
	})
	touched := make(map[*Namespace]bool)
	for _, cand := range cands {
		if accounted <= target {
			break
		}
		if freed := cand.ns.evictHash(cand.hash); freed > 0 {
			accounted -= freed
			touched[cand.ns] = true
		}
	}
	for ns := range touched {
		ns.flushIndex()
	}
}

// HostBackends returns CachePut, CacheOpen, and CacheDelete functions suitable
// for wiring into plugins.KindBackends (spec §3.6, §5.4).
//
// quotaFor may be nil, in which case the namespace's existing or default quota
// is used. CacheOpen and CacheDelete search only namespaces explicitly bound
// to pluginID via BindPluginLibrary.
func (c *Cache) HostBackends(quotaFor func(pluginID, libraryKey string) Quota) (
	cachePut func(ctx context.Context, pluginID, libraryKey, name string, r io.Reader) (string, error),
	cacheOpen func(ctx context.Context, pluginID, blobRef string) (io.ReadSeekCloser, error),
	cacheDelete func(ctx context.Context, pluginID, blobRef string) error,
) {
	cachePut = func(ctx context.Context, pluginID, libraryKey, name string, r io.Reader) (string, error) {
		c.BindPluginLibrary(pluginID, libraryKey)
		var q Quota
		if quotaFor != nil {
			q = quotaFor(pluginID, libraryKey)
		}
		ns := c.Namespace(libraryKey, q)
		size := int64(-1)
		if known, ok := r.(interface{ ExpectedSize() int64 }); ok {
			size = known.ExpectedSize()
		}
		ref, err := ns.Put(ctx, name, r, size)
		if err != nil {
			return "", err
		}
		return ref.String(), nil
	}
	cacheOpen = func(ctx context.Context, pluginID, blobRef string) (io.ReadSeekCloser, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := ParseRef(blobRef); err != nil {
			return nil, err
		}
		nss := c.namespacesForPlugin(pluginID)
		for _, ns := range nss {
			src, err := ns.Open(Ref(blobRef))
			if err == nil {
				return src, nil
			}
			if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
		return nil, ErrNotFound
	}
	cacheDelete = func(ctx context.Context, pluginID, blobRef string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := ParseRef(blobRef); err != nil {
			return err
		}
		if strings.TrimSpace(pluginID) == "" {
			return nil
		}
		nss := c.namespacesForPlugin(pluginID)
		for _, ns := range nss {
			if _, err := ns.Delete(Ref(blobRef)); err != nil {
				return err
			}
		}
		return nil
	}
	return cachePut, cacheOpen, cacheDelete
}

// OpenPluginBlobForStat opens an owned blob without synchronously updating
// the on-disk index. Explicit bindings are populated when libraries are reconciled.
func (c *Cache) OpenPluginBlobForStat(ctx context.Context, pluginID, blobRef string) (io.ReadSeekCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	owned := c.pluginLibs[pluginID]
	namespaces := make([]*Namespace, 0, len(owned))
	for key := range owned {
		if ns := c.namespaces[sanitizeNamespaceKey(key)]; ns != nil {
			namespaces = append(namespaces, ns)
		}
	}
	c.mu.Unlock()
	for _, ns := range namespaces {
		src, err := ns.open(Ref(blobRef), false)
		if !errors.Is(err, ErrNotFound) {
			return src, err
		}
	}
	return nil, ErrNotFound
}

// NamespaceForPluginBlob returns the plugin-owned Namespace that holds blobRef,
// or nil when no namespace owned by pluginID contains it.
func (c *Cache) NamespaceForPluginBlob(pluginID, blobRef string) *Namespace {
	if c == nil || strings.TrimSpace(pluginID) == "" {
		return nil
	}
	if _, err := ParseRef(blobRef); err != nil {
		return nil
	}
	nss := c.namespacesForPlugin(pluginID)
	for _, ns := range nss {
		if src, err := ns.Open(Ref(blobRef)); err == nil {
			_ = src.Close()
			return ns
		}
	}
	return nil
}

func (c *Cache) namespacesForPlugin(pluginID string) []*Namespace {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*Namespace
	seen := make(map[*Namespace]bool)
	if set := c.pluginLibs[pluginID]; len(set) > 0 {
		for libKey := range set {
			if ns := c.namespaces[sanitizeNamespaceKey(libKey)]; ns != nil && !seen[ns] {
				seen[ns] = true
				out = append(out, ns)
			}
		}
	}
	return out
}

func sanitizeNamespaceKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), ".")
	if res == "" {
		return "default"
	}
	return res
}

// ---------------------------------------------------------------------------
// Namespace

type blobEntry struct {
	Hash      string `json:"hash"`
	Size      int64  `json:"size"`
	Name      string `json:"name,omitempty"`
	MIME      string `json:"mime,omitempty"`
	CreatedAt int64  `json:"createdAt"` // UnixNano
	LastOpen  int64  `json:"lastOpen"`  // UnixNano
	aliases   map[string]struct{}
	Retained  bool `json:"retained,omitempty"`
}

// setPublicationLifetime retains the destination's lifetime when reusing an
// imported digest. New copies use the original source timestamps.
func (e *blobEntry) setPublicationLifetime(now int64, exists bool, imported *blobEntry) {
	if imported == nil {
		e.CreatedAt, e.LastOpen = now, now
		return
	}
	if !exists {
		e.CreatedAt, e.LastOpen = imported.CreatedAt, imported.LastOpen
	}
}

const (
	compatibleIndexVersion = 1
	forwardIndexVersion    = 2
)

type indexDoc struct {
	Version    int                   `json:"version"`
	Blobs      map[string]*blobEntry `json:"blobs"`
	Keys       map[string]string     `json:"keys"`
	KeyCreated map[string]int64      `json:"keyCreated,omitempty"`
}

// rebuildAliases normalizes both index versions. Version 1 wrote the forward
// map from its first release, omitting it when empty. Its per-blob key lists
// could retain obsolete aliases and are intentionally ignored.
func (d *indexDoc) rebuildAliases() {
	if d.Blobs == nil {
		d.Blobs = make(map[string]*blobEntry)
	}
	if d.Keys == nil {
		d.Keys = make(map[string]string)
	}
	if d.KeyCreated == nil {
		d.KeyCreated = make(map[string]int64)
	}
	for key, hash := range d.Keys {
		entry := d.Blobs[hash]
		if key == "" || entry == nil {
			delete(d.Keys, key)
			delete(d.KeyCreated, key)
			continue
		}
		if entry.aliases == nil {
			entry.aliases = make(map[string]struct{})
		}
		entry.aliases[key] = struct{}{}
		if _, ok := d.KeyCreated[key]; !ok && !entry.Retained {
			d.KeyCreated[key] = entry.CreatedAt
		}
	}
}

func (d *indexDoc) supportedVersion() bool {
	return d.Version == compatibleIndexVersion || d.Version == forwardIndexVersion
}

// bindAliasLocked moves a key without changing the lifetime of either blob.
func (n *Namespace) bindAliasLocked(key string, entry *blobEntry) {
	if key == "" || n.keys[key] == entry.Hash {
		return
	}
	if previous := n.blobs[n.keys[key]]; previous != nil {
		delete(previous.aliases, key)
	}
	n.keys[key] = entry.Hash
	n.keyCreated[key] = entry.CreatedAt
	if entry.Retained {
		n.keyCreated[key] = 0
	}
	if entry.aliases == nil {
		entry.aliases = make(map[string]struct{})
	}
	entry.aliases[key] = struct{}{}
	n.dirty = true
}

type putFlightKey struct {
	key, scope string
}

type putFlight struct {
	done      chan struct{}
	ref       Ref
	err       error
	abandoned bool
}

// Namespace is one library's isolated blob cache directory and index.
type Namespace struct {
	pendingBlobs map[string]bool // protected by mu
	cache        *Cache
	key          string
	libraryKey   string
	dir          string

	mu                  sync.Mutex
	declared            Quota
	owner               *Quota
	indexInfo           os.FileInfo
	quota               Quota
	used                int64
	retainedBytes       int64
	blobs               map[string]*blobEntry // sha256 hex -> entry
	openCounts          map[string]int        // sha256 hex -> active Open handles
	keys                map[string]string     // caller key -> sha256 hex
	keyCreated          map[string]int64
	flights             map[putFlightKey]*putFlight // single-flight per caller key
	partials            map[string]*partialEntry    // partial id -> tracked partial
	partialUsed         int64                       // total bytes staged in partials
	partialReservations map[string]int64            // active partial id -> remaining reserved bytes
	partialReserved     int64                       // sum of partialReservations
	partialLocks        map[string]chan struct{}    // active partial writers by id
	dirty               bool
	rewriteIndex        bool
	lastSaved           time.Time
	tempSeq             atomic.Uint64

	unavailable error // local namespace could not be opened
	saveMu      sync.Mutex
}

func newEmptyNamespace(c *Cache, key string, quota Quota) *Namespace {
	if quota.MaxBytes <= 0 && !c.options.Unified {
		quota.MaxBytes = DefaultMaxBytes
	}
	return &Namespace{
		cache:      c,
		key:        key,
		libraryKey: key,
		dir:        filepath.Join(c.dir, key),
		declared:   quota, quota: quota,
		blobs:               make(map[string]*blobEntry),
		openCounts:          make(map[string]int),
		keys:                make(map[string]string),
		keyCreated:          make(map[string]int64),
		flights:             make(map[putFlightKey]*putFlight),
		partials:            make(map[string]*partialEntry),
		partialReservations: make(map[string]int64),
		partialLocks:        make(map[string]chan struct{}),
	}
}

func (c *Cache) openNamespaceLocked(key string, quota Quota) (*Namespace, error) {
	if c.options.Disabled {
		return newEmptyNamespace(c, key, quota), nil
	}
	if c.options.CheckVolume != nil {
		if err := c.options.CheckVolume(); err != nil {
			return nil, err
		}
	}
	ns := newEmptyNamespace(c, key, quota)
	if err := os.MkdirAll(ns.dir, 0o755); err != nil {
		return nil, err
	}
	if !c.options.Shared {
		if err := ns.loadIndex(); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", errIndexLoad, ns.indexPath(), err)
		}
		ns.cleanStaleTempFiles()
	} else if err := ns.refreshIndex(); err != nil {
		return nil, err
	}
	if !c.options.Shared {
		ns.loadPartials()
	}
	if err := ns.readOwnerQuota(); err != nil {
		return nil, err
	}
	return ns, nil
}

// cleanStaleTempFiles removes any leftover .part / .tmp files from previous
// runs (spec §4.3: a .part file older than the run is discarded).
func (n *Namespace) cleanStaleTempFiles() {
	_ = filepath.WalkDir(n.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(path)
		}
		return nil
	})
}

func (n *Namespace) indexPath() string {
	return filepath.Join(n.dir, "index.json")
}

func (n *Namespace) blobPath(hash string) string {
	if len(hash) < 2 {
		return filepath.Join(n.dir, hash)
	}
	return filepath.Join(n.dir, hash[:2], hash)
}

var errIndexLoad = errors.New("could not load cache index")

func decodeIndex(r io.Reader) (indexDoc, error) {
	var doc indexDoc
	raw, err := io.ReadAll(r)
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return doc, err
	}
	if !doc.supportedVersion() {
		return doc, fmt.Errorf("unrecognized media cache index version %d", doc.Version)
	}
	return doc, nil
}

func (n *Namespace) loadIndex() error {
	f, err := n.openMetadata(filepath.Base(n.indexPath()))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	doc, err := decodeIndex(f)
	if err != nil {
		return err
	}
	for h, e := range doc.Blobs {
		if digest, err := ParseRef("blob:" + h); e == nil || err != nil || digest != h || e.Size < 0 {
			delete(doc.Blobs, h)
			continue
		}
		if !e.Retained {
			st, err := os.Stat(n.blobPath(h))
			if err != nil || !matchesBlobFile(st, e.Size) {
				delete(doc.Blobs, h)
				continue
			}
		}
		e.Hash = h
		n.used += e.Size
		if e.Retained {
			n.retainedBytes += e.Size
		}
	}
	doc.rebuildAliases()
	n.blobs = doc.Blobs
	n.keys = doc.Keys
	n.keyCreated = doc.KeyCreated
	n.rewriteIndex = doc.Version != compatibleIndexVersion
	return nil
}

func (n *Namespace) flushIndex() {
	if err := n.saveIndex(); err != nil {
		n.cache.logger.Error("save blob index", "err", err)
	}
}
func (n *Namespace) saveIndex() error {
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.saveIndexLocked()
}

// saveIndexLocked requires saveMu and mu, acquired in that order. Publication
// keeps both until the index commits or the tentative entry is rolled back.
func (n *Namespace) saveIndexLocked() error {
	if n.unavailable != nil {
		return n.unavailable
	}
	if n.cache.options.Disabled || !n.dirty && !n.rewriteIndex {
		return nil
	}
	// Older readers need version 1 and per-blob keys to delete aliases.
	// Derive both on-disk directions from the same forward-map snapshot.
	type compatibleEntry struct {
		*blobEntry
		Keys []string `json:"keys,omitempty"`
	}
	doc := struct {
		Version    int                         `json:"version"`
		Blobs      map[string]*compatibleEntry `json:"blobs"`
		Keys       map[string]string           `json:"keys"`
		KeyCreated map[string]int64            `json:"keyCreated,omitempty"`
	}{
		Version:    compatibleIndexVersion,
		Blobs:      make(map[string]*compatibleEntry, len(n.blobs)),
		Keys:       make(map[string]string, len(n.keys)),
		KeyCreated: make(map[string]int64, len(n.keys)),
	}
	for h, e := range n.blobs {
		cp := *e
		cp.aliases = nil
		doc.Blobs[h] = &compatibleEntry{blobEntry: &cp}
	}
	for k, h := range n.keys {
		if entry := doc.Blobs[h]; entry != nil && k != "" {
			doc.Keys[k] = h
			doc.KeyCreated[k] = n.keyCreated[k]
			entry.Keys = append(entry.Keys, k)
		}
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(n.dir, 0o755); err != nil {
		return err
	}
	if err := atomicfile.Write(n.indexPath(), raw, 0644); err != nil {
		return err
	}
	n.dirty = false
	n.rewriteIndex = false
	n.lastSaved = n.cache.now()
	return nil
}

// SetQuota updates the manifest declaration, preserving the owner's override,
// and immediately sweeps if over budget.
func (n *Namespace) SetQuota(q Quota) {
	n.mu.Lock()
	n.declared = q
	n.applyQuotaLocked()
	n.mu.Unlock()
	n.Sweep(0)
}

// Quota returns the namespace's current quota.
func (n *Namespace) Quota() Quota {
	if n.cache.options.Shared && (n.cache.options.CheckVolume == nil || n.cache.options.CheckVolume() == nil) {
		_ = n.readOwnerQuota()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.quota
}

// Stats returns the current bytes (including staged resumable partials) and
// completed readable blob count in this namespace.
func (n *Namespace) Stats() (bytes int64, blobs int) {
	if n.cache.options.Shared {
		unlock, err := n.cache.readGuard()
		if err != nil {
			return 0, 0
		}
		defer unlock()
	}
	return n.storedStats()
}
func (n *Namespace) storedStats() (bytes int64, blobs int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	bytes = n.used + n.partialUsed
	if n.cache.options.Unified {
		for _, pe := range n.partials {
			bytes -= pe.Holes
		}
	}
	return bytes, len(n.blobs)
}

// LookupKey checks if a blob was stored under key, is not expired, and still
// exists on disk. If found, it returns its Ref ("blob:<sha256>").
func (n *Namespace) LookupKey(key string) (Ref, bool) {
	if key == "" {
		return "", false
	}
	if n.cache.options.CheckVolume != nil {
		if err := n.cache.options.CheckVolume(); err != nil {
			return "", false
		}
	}
	if n.cache.options.Shared {
		if _, err := os.Stat(filepath.Join(n.dir, ".publishing")); err == nil {
			unlock, err := n.cache.readGuard()
			if err != nil {
				return "", false
			}
			unlock()
		} else {
			if !os.IsNotExist(err) || n.readOwnerQuota() != nil {
				return "", false
			}
			if err := n.refreshIndexUnlocked(); err != nil {
				return "", false
			}
		}
	}
	now := n.cache.now()
	n.mu.Lock()
	h, ok := n.keys[key]
	if !ok {
		n.mu.Unlock()
		return "", false
	}
	e := n.blobs[h]
	if e == nil {
		delete(n.keys, key)
		delete(n.keyCreated, key)
		n.mu.Unlock()
		return "", false
	}
	if n.pendingBlobs[h] || (!e.Retained && n.expiredAtLocked(n.keyCreated[key], now)) {
		n.mu.Unlock()
		return "", false
	}
	size := e.Size
	n.mu.Unlock()
	// Publication rechecks the path under the writer locks. A miss here
	// must leave a concurrent replacement and its aliases intact.
	if info, err := os.Stat(n.blobPath(h)); err != nil || !matchesBlobFile(info, size) {
		return "", false
	}
	return Ref("blob:" + h), true
}

func blobKeyHash(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:6])
}

// OpenByKey opens a blob previously stored under key, touching its LRU atime.
func (n *Namespace) OpenByKey(key string) (ByteSource, error) {
	ref, ok := n.LookupKey(key)
	if !ok {
		if n.cache.debugOn(context.Background()) {
			n.cache.logger.Debug("blobcache: miss", "namespace_hash", blobKeyHash(n.key), "key_hash", blobKeyHash(key), "reason", "key_not_found")
		}
		return nil, ErrNotFound
	}
	return n.Open(ref)
}

// Put streams r to a temporary file while computing its SHA-256, atomically
// renames it into `<libraryKey>/<sha256[:2]>/<sha256>`, records key -> ref, and
// sweeps the namespace and global cache if over quota.
//
// When size >= 0, Put verifies that the number of bytes read equals size.
// Concurrent Puts with the same non-empty key single-flight when the key is
// already cached or in flight.
func (n *Namespace) Put(ctx context.Context, key string, r io.Reader, size int64) (Ref, error) {
	return n.PutWithExpectedSHA256(ctx, key, r, size, "", "")
}

// PutWithExpectedSHA256 is Put with optional expected SHA-256 verification and
// MIME metadata. If expectedSHA256 is non-empty and does not match the stream's
// digest, the temp file is discarded and an error is returned.
func (n *Namespace) PutWithExpectedSHA256(ctx context.Context, key string, r io.Reader, size int64, expectedSHA256, mimeType string) (Ref, error) {
	return n.put(ctx, key, r, size, expectedSHA256, mimeType, nil, nil)
}

// PutVerified checks the streamed bytes before publishing the cache entry.
// verify receives the size and SHA-256, SHA-1 and CRC32 computed during the write.
func (n *Namespace) PutVerified(ctx context.Context, key string, r io.Reader, size int64, mimeType string, verify func(Stat) error) (Ref, error) {
	return n.put(ctx, key, r, size, "", mimeType, verify, nil)
}

func (n *Namespace) put(ctx context.Context, key string, r io.Reader, size int64, expectedSHA256, mimeType string, verify func(Stat) error, imported *blobEntry) (Ref, error) {
	if n.unavailable != nil {
		return "", n.unavailable
	}
	if n.cache.options.Unified {
		return n.putUnified(ctx, key, r, size, expectedSHA256, mimeType, false, verify, imported)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	n.cache.mu.Lock()
	closed := n.cache.closed
	n.cache.mu.Unlock()
	if closed {
		return "", ErrClosed
	}

	n.mu.Lock()
	maxBytes := n.quota.EffectiveMaxBytes()
	n.mu.Unlock()
	sharedCap := n.cache.EffectiveSharedCap()
	limit := min(maxBytes, sharedCap)
	if limit <= 0 {
		return "", ErrTooLarge
	}
	if size > maxBytes || size > sharedCap {
		return "", fmt.Errorf("%w: size %d exceeds limit %d", ErrTooLarge, size, limit)
	}

	if err := os.MkdirAll(n.dir, 0o755); err != nil {
		return "", fmt.Errorf("blobcache: mkdir %s: %w", n.dir, err)
	}

	tmpPath := filepath.Join(n.dir, fmt.Sprintf(".put-%d.part", n.tempSeq.Add(1)))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", fmt.Errorf("blobcache: create temp: %w", err)
	}
	removeTmp := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	h := sha256.New()
	writer := io.Writer(h)
	shaOne, crc := sha1.New(), crc32.NewIEEE()
	if verify != nil {
		writer = io.MultiWriter(h, shaOne, crc)
	}
	var written int64
	var head [512]byte
	headLen := 0
	buf := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			removeTmp()
			return "", err
		}
		nr, rerr := r.Read(buf)
		if nr > 0 {
			written += int64(nr)
			if written > maxBytes || written > sharedCap {
				removeTmp()
				return "", fmt.Errorf("%w: stream exceeded %d bytes", ErrTooLarge, limit)
			}
			if headLen < len(head) {
				copied := copy(head[headLen:], buf[:nr])
				headLen += copied
			}
			if _, werr := f.Write(buf[:nr]); werr != nil {
				removeTmp()
				return "", fmt.Errorf("blobcache: write temp: %w", werr)
			}
			_, _ = writer.Write(buf[:nr])
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			removeTmp()
			return "", rerr
		}
	}
	if err := f.Close(); err != nil {
		removeTmp()
		return "", fmt.Errorf("blobcache: close temp: %w", err)
	}
	if size >= 0 && written != size {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("blobcache: size mismatch: got %d bytes, want %d", written, size)
	}

	digest := hex.EncodeToString(h.Sum(nil))
	if expectedSHA256 != "" && !strings.EqualFold(strings.TrimSpace(expectedSHA256), digest) {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("blobcache: sha256 mismatch: got %s, want %s", digest, expectedSHA256)
	}

	if verify != nil {
		stat := Stat{Size: written, SHA256: digest, SHA1: hex.EncodeToString(shaOne.Sum(nil)), CRC32: hex.EncodeToString(crc.Sum(nil))}
		if err := verify(stat); err != nil {
			removeTmp()
			return "", err
		}
	}

	unlock, err := n.cache.guard(ctx)
	if err != nil {
		removeTmp()
		return "", err
	}
	defer unlock()
	overNamespace, err := n.publish(ctx, key, mimeType, tmpPath, "", Stat{SHA256: digest, Size: written}, false, imported)
	if err != nil {
		removeTmp()
		return "", err
	}

	if overNamespace {
		n.sweep(0, digest)
	}
	n.cache.enforceGlobalLimitProtected(0, n, digest)
	n.flushIndex()
	if n.cache.debugOn(ctx) {
		n.cache.logger.Debug("blobcache: put", "namespace_hash", blobKeyHash(n.key), "ref", Ref("blob:"+digest), "size", written, "key_hash", blobKeyHash(key))
	}
	return Ref("blob:" + digest), nil
}

func matchesBlobFile(info os.FileInfo, size int64) bool {
	return info.Mode().IsRegular() && info.Size() == size
}

func verifiedBlobTarget(ctx context.Context, path string, size int64, digest string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !matchesBlobFile(info, size) {
		return nil, err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !sameFileGeneration(info, opened) {
		return nil, nil
	}
	err = verifyBlobBytes(ctx, f, size, digest)
	if errors.Is(err, errBlobVerification) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !sameFileGeneration(opened, after) {
		return nil, nil
	}
	return after, nil
}

var errBlobVerification = errors.New("file verification failed")

func verifyBlobBytes(ctx context.Context, r io.Reader, size int64, digest string) error {
	hash := sha256.New()
	count, err := io.Copy(hash, &ctxReader{ctx, r})
	if err != nil {
		return err
	}
	if count != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		return errBlobVerification
	}
	return nil
}

// publishBlobLocked requires the namespace lock and, for shared caches, the
// pool lock. An idle target can be repaired directly from the verified stage.
// With active readers, reuse only if the current file verifies.
func (n *Namespace) publishBlobLocked(ctx context.Context, staged, hash string, size int64) (reused bool, err error) {
	path := n.blobPath(hash)
	if n.isOpenLocked(hash) {
		if n.pendingBlobs[hash] {
			return false, ErrFileInUse
		}
		if n.cache.options.Shared {
			lease, err := n.lease("read", hash, false)
			if err != nil {
				return false, err
			}
			defer lease.Close()
		}
		verified, err := verifiedBlobTarget(ctx, path, size, hash)
		if err != nil {
			return false, err
		}
		if verified == nil {
			return false, ErrFileInUse
		}
		return true, nil
	}
	// Only an empty directory can be removed at the blob path.
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		if err := os.Remove(path); err != nil {
			return false, err
		}
	}
	return false, os.Rename(staged, path)
}

// SingleFlightPut returns an existing cached blob for key if present, or runs
// fn once across concurrent callers for the same key. If the leader cancels or
// panics, waiting callers with live contexts retry cleanly instead of hanging
// or inheriting a dead flight.
func (n *Namespace) SingleFlightPut(ctx context.Context, key string, fn func(ctx context.Context) (Ref, error)) (Ref, error) {
	return n.SingleFlightPutWithScope(ctx, key, "", fn)
}

// SingleFlightPutWithScope shares cached blobs by key while coalescing writes
// only when the caller's write constraints (scope) also match.
func (n *Namespace) SingleFlightPutWithScope(ctx context.Context, key, scope string, fn func(context.Context) (Ref, error)) (Ref, error) {
	flightKey := putFlightKey{key: key, scope: scope}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if ref, ok := n.LookupKey(key); ok {
			return ref, nil
		}
		n.mu.Lock()
		if fl, ok := n.flights[flightKey]; ok {
			n.mu.Unlock()
			select {
			case <-fl.done:
				if fl.abandoned {
					continue
				}
				return fl.ref, fl.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		fl := &putFlight{done: make(chan struct{})}
		n.flights[flightKey] = fl
		n.mu.Unlock()

		ref, err := func() (ref Ref, err error) {
			defer func() {
				if r := recover(); r != nil {
					ref = ""
					err = fmt.Errorf("blobcache: singleflight panic: %v", r)
					fl.abandoned = true
				}
				fl.ref = ref
				fl.err = err
				fl.abandoned = fl.abandoned || err != nil && ctx.Err() != nil
				n.mu.Lock()
				if n.flights[flightKey] == fl {
					delete(n.flights, flightKey)
				}
				n.mu.Unlock()
				close(fl.done)
			}()
			return fn(ctx)
		}()
		return ref, err
	}
}

// Open opens a cached blob by its reference ("blob:<sha256>"), updating its
// last-open timestamp in the index.
func (n *Namespace) Open(ref Ref) (ByteSource, error) {
	return n.open(ref, true)
}

func (n *Namespace) open(ref Ref, recordAccess bool) (ByteSource, error) {
	unlock, err := n.cache.guard(context.Background())
	if err != nil {
		return nil, err
	}
	defer unlock()
	return n.openGuarded(ref, recordAccess)
}

func (n *Namespace) openGuarded(ref Ref, recordAccess bool) (ByteSource, error) {
	hash, err := ref.Hash()
	if err != nil {
		return nil, err
	}
	now := n.cache.now()
	nowNs := now.UnixNano()

	n.mu.Lock()
	if n.pendingBlobs[hash] {
		n.mu.Unlock()
		if recordAccess && n.cache.debugOn(context.Background()) {
			n.cache.logger.Debug("blobcache: miss", "namespace_hash", blobKeyHash(n.key), "ref", ref, "reason", "evicting")
		}
		return nil, ErrNotFound
	}
	e := n.blobs[hash]
	if e == nil {
		n.mu.Unlock()
		if recordAccess && n.cache.debugOn(context.Background()) {
			n.cache.logger.Debug("blobcache: miss", "namespace_hash", blobKeyHash(n.key), "ref", ref, "reason", "not_found")
		}
		return nil, ErrNotFound
	}
	if n.isExpiredLocked(e, now) {
		if recordAccess {
			_, _ = n.removeFileLocked(hash)
		}
		n.mu.Unlock()
		if recordAccess {
			n.flushIndex()
		}
		if recordAccess && n.cache.debugOn(context.Background()) {
			n.cache.logger.Debug("blobcache: miss", "namespace_hash", blobKeyHash(n.key), "ref", ref, "reason", "expired")
		}
		return nil, ErrNotFound
	}
	var lease *os.File
	if n.cache.options.Shared {
		lease, err = n.lease("read", hash, false)
		if err != nil {
			n.mu.Unlock()
			if errors.Is(err, ErrFileInUse) {
				if recordAccess && n.cache.debugOn(context.Background()) {
					n.cache.logger.Debug("blobcache: miss", "namespace_hash", blobKeyHash(n.key), "ref", ref, "reason", "evicting")
				}
				return nil, ErrNotFound
			}
			return nil, err
		}
	}
	path := n.blobPath(hash)
	f, err := os.Open(path)
	if err == nil {
		info, statErr := f.Stat()
		if statErr != nil {
			f.Close()
			n.releaseLeaseLocked("read", hash, lease)
			n.mu.Unlock()
			return nil, statErr
		}
		if !matchesBlobFile(info, e.Size) {
			f.Close()
			n.releaseLeaseLocked("read", hash, lease)
			if e.Retained {
				n.mu.Unlock()
				return nil, fmt.Errorf("blobcache: invalid retained file %s", ref)
			}
			if recordAccess && !n.isOpenLocked(hash) {
				_, _ = n.removeFileLocked(hash)
			}
			n.mu.Unlock()
			if recordAccess {
				n.flushIndex()
			}
			return nil, ErrNotFound
		}
	}
	if err != nil {
		n.releaseLeaseLocked("read", hash, lease)
		if recordAccess && errors.Is(err, fs.ErrNotExist) && !n.isOpenLocked(hash) {
			n.dropEntryLocked(hash)
			n.dirty = true
		}
		n.mu.Unlock()
		if errors.Is(err, fs.ErrNotExist) {
			if recordAccess {
				n.flushIndex()
				if n.cache.debugOn(context.Background()) {
					n.cache.logger.Debug("blobcache: miss", "namespace_hash", blobKeyHash(n.key), "ref", ref, "reason", "file_missing")
				}
			}
			return nil, ErrNotFound
		}
		return nil, err
	}
	n.openCounts[hash]++
	if recordAccess {
		e.LastOpen = nowNs
		n.dirty = true
	}
	shouldFlush := recordAccess && now.Sub(n.lastSaved) >= atimeSaveDebounce
	name := e.Name
	if name == "" {
		name = hash
	}
	mimeType := e.MIME
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	size := e.Size
	libKey := n.libraryKey
	n.mu.Unlock()

	if shouldFlush || (recordAccess && n.cache.options.Shared) {
		n.flushIndex()
	}
	if recordAccess && n.cache.debugOn(context.Background()) {
		n.cache.logger.Debug("blobcache: hit", "namespace_hash", blobKeyHash(n.key), "ref", ref, "size", size)
	}
	return &fileSource{
		lease: lease, f: f,
		size:       size,
		name:       name,
		mime:       mimeType,
		libraryKey: libKey,
		ns:         n,
		hash:       hash,
	}, nil
}

func (n *Namespace) isOpenLocked(hash string) bool {
	return n.pendingBlobs[hash] || n.openCounts[hash] > 0 || n.remoteBusy("read", hash)
}

func (n *Namespace) releaseOpen(hash string) {
	n.mu.Lock()
	if c := n.openCounts[hash]; c <= 1 {
		delete(n.openCounts, hash)
	} else {
		n.openCounts[hash] = c - 1
	}
	n.mu.Unlock()
	if n.cache.options.Shared {
		unlock, err := n.cache.lockPool(context.Background())
		if err != nil {
			return
		}
		defer unlock()
		if !n.remoteBusy("read", hash) {
			_ = os.Remove(n.leasePath("read", hash))
		}
	}
}

func (n *Namespace) isExpiredLocked(e *blobEntry, now time.Time) bool {
	return !e.Retained && n.expiredAtLocked(e.CreatedAt, now)
}

func (n *Namespace) expiredAtLocked(createdAt int64, now time.Time) bool {
	if n.quota.TTL <= 0 || createdAt <= 0 {
		return false
	}
	created := time.Unix(0, createdAt)
	return !now.Before(created.Add(n.quota.TTL))
}

func (n *Namespace) resizeEntryLocked(e *blobEntry, size int64) {
	delta := size - e.Size
	n.used += delta
	if e.Retained {
		n.retainedBytes += delta
	}
	e.Size = size
}

func (n *Namespace) dropEntryLocked(hash string) int64 {
	e, ok := n.blobs[hash]
	if !ok {
		return 0
	}
	delete(n.blobs, hash)
	n.used = max(n.used-e.Size, 0)
	if e.Retained {
		n.retainedBytes -= e.Size
	}
	for k := range e.aliases {
		if n.keys[k] == hash {
			delete(n.keys, k)
			delete(n.keyCreated, k)
		}
	}
	return e.Size
}

func (n *Namespace) evictHash(hash string) int64 {
	n.mu.Lock()
	size, err := n.removeFileLocked(hash)
	n.mu.Unlock()
	if err != nil && !errors.Is(err, ErrFileInUse) && !errors.Is(err, ErrNotFound) {
		n.cache.logger.Warn("remove cache file", "err", err)
	}
	if size > 0 && n.cache.debugOn(context.Background()) {
		n.cache.logger.Debug("blobcache: evict", "namespace_hash", blobKeyHash(n.key), "hash", hash, "freed_bytes", size)
	}
	return size
}

// removeFileLocked unlinks before releasing capacity. The volume lock keeps
// peer opens out until both the file and its index entry have been removed.
func (n *Namespace) removeFileLocked(hash string) (int64, error) {
	return n.removeFile(hash, false)
}

func (n *Namespace) removeFile(hash string, retained bool) (int64, error) {
	entry := n.blobs[hash]
	if entry == nil {
		return 0, ErrNotFound
	}
	if entry.Retained != retained || n.pendingBlobs[hash] || n.openCounts[hash] > 0 {
		return 0, ErrFileInUse
	}
	busy, err := n.remoteLeaseBusy("read", hash)
	if err != nil {
		return 0, err
	}
	if busy {
		return 0, ErrFileInUse
	}
	if err := os.Remove(n.blobPath(hash)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if n.cache.options.Shared {
		_ = os.Remove(n.leasePath("read", hash))
	}
	n.dirty = true
	return n.dropEntryLocked(hash), nil
}

// Delete removes one cached blob by its reference ("blob:<sha256>") from this
// namespace, freeing its disk file and quota accounting immediately. Deleting
// an absent or already-evicted blob returns (false, nil).
func (n *Namespace) Delete(ref Ref) (bool, error) {
	unlock, err := n.cache.guard(context.Background())
	if err != nil {
		return false, err
	}
	defer unlock()
	n.cache.mu.Lock()
	closed := n.cache.closed
	n.cache.mu.Unlock()
	if closed {
		return false, ErrClosed
	}
	hash, err := ref.Hash()
	if err != nil {
		return false, err
	}
	n.mu.Lock()
	_, err = n.removeFileLocked(hash)
	n.mu.Unlock()
	if errors.Is(err, ErrFileInUse) || errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, n.saveIndex()
}

// Sweep evicts TTL-expired blobs and idle partials, then LRU-evicts idle
// partials and least-recently-opened non-open blobs until
// used + partialUsed + partialReserved + need <= maxBytes.
// Currently open blobs and active partials are never evicted.
func (n *Namespace) Sweep(need int64) {
	unlock, err := n.cache.guard(context.Background())
	if err != nil {
		return
	}
	defer unlock()
	n.sweep(need, "")
}

func (n *Namespace) sweep(need int64, protectHash string) {
	n.sweepWithCredit(need, 0, protectHash)
}

func (n *Namespace) sweepWithCredit(need, credit int64, protectHash string) {
	if need < 0 {
		need = 0
	}
	now := n.cache.now()
	n.mu.Lock()
	maxBytes := n.quota.EffectiveMaxBytes()
	var expired []string
	var active []*blobEntry
	for h, e := range n.blobs {
		if h == protectHash || fileDisposition(e, n.isOpenLocked(h)) != fileIdle {
			continue
		}
		if n.isExpiredLocked(e, now) {
			expired = append(expired, h)
		} else {
			cp := *e
			active = append(active, &cp)
		}
	}
	for _, h := range expired {
		_, _ = n.removeFileLocked(h)
	}
	target := maxBytes
	if need <= maxBytes {
		target = maxBytes - need
	}
	target += min(credit, math.MaxInt64-target)
	n.sweepPartialsLocked(now, target)
	if n.used+n.partialUsed+n.partialReserved > target {
		sort.Slice(active, func(i, j int) bool {
			if active[i].LastOpen != active[j].LastOpen {
				return active[i].LastOpen < active[j].LastOpen
			}
			return active[i].Hash < active[j].Hash
		})
		for _, e := range active {
			if n.used+n.partialUsed+n.partialReserved <= target {
				break
			}
			_, _ = n.removeFileLocked(e.Hash)
		}
	}
	dirty := n.dirty
	n.mu.Unlock()

	if dirty {
		n.flushIndex()
	}
}

// Purge removes all cached blobs and index state for this library namespace
// (used on plugin removal, spec §2.5, §5.4).
func (n *Namespace) Purge() {
	if n.unavailable != nil {
		return
	}
	if n.cache.options.Unified {
		unlock, err := n.cache.guard(context.Background())
		if err != nil {
			return
		}
		defer unlock()
		n.clearEligible()
		return
	}
	n.saveMu.Lock()
	n.mu.Lock()
	if len(n.openCounts) != 0 || len(n.partialLocks) != 0 {
		n.mu.Unlock()
		n.saveMu.Unlock()
		_, _ = n.clearEligible()
		return
	}

	n.blobs = make(map[string]*blobEntry)
	n.keys = make(map[string]string)
	n.keyCreated = make(map[string]int64)
	n.partials = make(map[string]*partialEntry)
	n.partialReservations = make(map[string]int64)
	n.used = 0
	n.retainedBytes = 0
	n.partialUsed = 0
	n.partialReserved = 0
	n.dirty = false
	n.rewriteIndex = false
	_ = os.RemoveAll(n.dir)
	n.mu.Unlock()
	n.saveMu.Unlock()
}

// fileSource implements ByteSource over an *os.File.
type fileSource struct {
	lease      *os.File
	f          *os.File
	size       int64
	name       string
	mime       string
	libraryKey string
	ns         *Namespace
	hash       string
	closeOnce  sync.Once
	closeErr   error
}

func (s *fileSource) ReadAt(p []byte, off int64) (int, error) {
	return s.f.ReadAt(p, off)
}

func (s *fileSource) Read(p []byte) (int, error) {
	return s.f.Read(p)
}

func (s *fileSource) Seek(offset int64, whence int) (int64, error) {
	return s.f.Seek(offset, whence)
}

func (s *fileSource) Size() int64        { return s.size }
func (s *fileSource) Name() string       { return s.name }
func (s *fileSource) MIME() string       { return s.mime }
func (s *fileSource) LibraryKey() string { return s.libraryKey }
func (s *fileSource) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.f.Close()
		if s.lease != nil {
			s.lease.Close()
		}
		if s.ns != nil && s.hash != "" {
			s.ns.releaseOpen(s.hash)
		}
	})
	return s.closeErr
}

// debugOn reports whether a debug record is worth building. A cache on the
// process default logger also defers to the configured level (debuggate): the
// console buffer behind that logger enables Debug at every level. A logger
// passed in Options is used as given.
func (c *Cache) debugOn(ctx context.Context) bool {
	if c.gateDebug {
		return debuggate.Enabled(ctx, c.logger)
	}
	return c.logger.Enabled(ctx, slog.LevelDebug)
}
