package overlays

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/lru"
	"golang.org/x/sync/singleflight"
)

const cacheEnvelope = "ETHEROV3"
const maxCachedPoster = 8 << 20
const cacheHeaderSize = len(cacheEnvelope) + 2*sha256.Size

// CacheStats is a point-in-time diagnostic snapshot. Counters last for this
// Service's lifetime; disk sizes include the checksum envelope.
type CacheStats struct {
	MemoryHits       uint64 `json:"memoryHits"`
	DiskHits         uint64 `json:"diskHits"`
	Renders          uint64 `json:"renders"`
	Coalesced        uint64 `json:"coalesced"`
	MemoryEvictions  uint64 `json:"memoryEvictions"`
	DiskEvictions    uint64 `json:"diskEvictions"`
	DiskErrors       uint64 `json:"diskErrors"`
	MemoryBytes      int64  `json:"memoryBytes"`
	DiskBytes        int64  `json:"diskBytes"`
	MemoryLimitBytes int64  `json:"memoryLimitBytes"`
	DiskLimitBytes   int64  `json:"diskLimitBytes"`
	MemoryEntries    int    `json:"memoryEntries"`
	DiskEntries      int    `json:"diskEntries"`
	InFlight         int    `json:"inFlight"`
}

type diskPoster struct {
	key     string
	size    int64
	touched time.Time
}
type posterFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	data    []byte
	err     error
}

type posterCache struct {
	mu                                         sync.Mutex
	memory                                     *lru.Cache[string, []byte]
	memoryLimit                                int64
	decodedLimit                               int64
	decoded                                    *lru.Cache[[32]byte, decodedPoster]
	decoding                                   singleflight.Group
	flights                                    map[string]*posterFlight
	renderLimit                                int
	renderActive                               int
	renderChanged                              chan struct{}
	playbackBusy                               func() bool
	diskMu                                     sync.Mutex // guards the index only; never held across filesystem operations
	diskIO                                     sync.Mutex // serializes mutations and volume measurements
	diskReady                                  bool
	diskQueue                                  chan diskJob
	diskQueuedBytes                            atomic.Int64
	diskEpoch                                  atomic.Uint64
	lifetime                                   context.Context
	stop                                       context.CancelFunc
	diskDone                                   chan struct{}
	diskUsage                                  func(string) (int64, int64, error)
	diskRevision                               atomic.Uint64 // advances after a disk mutation
	styleGeneration                            atomic.Pointer[styleGeneration]
	dir                                        string
	disk                                       map[string]*list.Element
	diskLRU                                    list.List
	diskBytes, diskLimit                       int64
	memoryHits, diskHits, renders, coalesced   atomic.Uint64
	memoryEvictions, diskEvictions, diskErrors atomic.Uint64
}

func newPosterCache(o Options) *posterCache {
	isAutomatic := o.MemoryCacheBytes == 0
	if isAutomatic {
		capacity := hoststat.ResolveMemoryCapacity("", hoststat.PhysicalMemory()).Effective()
		// Use about 1% of usable RAM, up to 256 MiB. Where capacity is
		// known the 4 MiB minimum still respects a 2% ceiling on tiny hosts.
		o.MemoryCacheBytes = 4 << 20
		if capacity > 0 {
			o.MemoryCacheBytes = int64(min(max(capacity/100, 4<<20), capacity/50, 256<<20))
			if o.MemoryCacheBytes == 0 {
				o.MemoryCacheBytes = -1
			}
		}
	}
	if o.RenderConcurrency <= 0 {
		o.RenderConcurrency = max(2, runtime.GOMAXPROCS(0)/2)
	}
	c := &posterCache{flights: make(map[string]*posterFlight), memoryLimit: o.MemoryCacheBytes, diskLimit: o.DiskCacheBytes, diskUsage: datafs.Usage, renderLimit: min(o.RenderConcurrency, 16), playbackBusy: o.PlaybackBusy, renderChanged: make(chan struct{}), disk: make(map[string]*list.Element)}
	c.lifetime, c.stop = context.WithCancel(context.Background())
	if isAutomatic && c.memoryLimit > 0 {
		c.decodedLimit = min(c.memoryLimit/4, 32<<20)
		c.memoryLimit -= c.decodedLimit
	}
	c.decoded = newDecodedCache(c.decodedLimit)
	c.memory = lru.New(lru.Options[string, []byte]{
		MaxCost: c.memoryLimit, // putMemory admits nothing when the limit is not positive
		Cost:    func(_ string, data []byte) int64 { return int64(len(data)) },
		OnEvict: func(string, []byte) { c.memoryEvictions.Add(1) },
	})
	if o.CacheDir != "" && c.diskLimit >= 0 {
		c.dir = o.CacheDir
		if o.BackgroundDisk {
			c.diskDone = make(chan struct{})
			c.diskQueue = make(chan diskJob, 128)
			go c.runDisk(c.lifetime)
		} else {
			c.indexDisk(context.Background())
		}
	}
	return c
}

// Directory anchoring and file identity checks keep cache operations inside the
// dedicated directory even when unexpected symlinks appear there.
func (c *posterCache) openRoot() (*os.Root, error) {
	before, err := os.Lstat(c.dir)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("overlay cache directory is not a real directory")
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		root.Close()
		return nil, errors.New("overlay cache directory changed")
	}
	return root, nil
}

func validCacheName(name string) bool {
	if len(name) != 64+4 || !strings.HasSuffix(name, ".jpg") {
		return false
	}
	_, err := hex.DecodeString(name[:64])
	return err == nil && strings.ToLower(name) == name
}

// Only our exclusive atomic-write filenames are eligible for crash cleanup.
func validTemporaryName(name string) bool {
	if len(name) != len(".overlay-")+24+len(".tmp") || !strings.HasPrefix(name, ".overlay-") || !strings.HasSuffix(name, ".tmp") {
		return false
	}
	_, err := hex.DecodeString(name[len(".overlay-") : len(name)-len(".tmp")])
	return err == nil && strings.ToLower(name) == name
}

// DiskUsage returns the in-memory counters from the local poster index.
func (s *Service) DiskUsage() (bytes int64, count int) {
	c := s.generated
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	return c.diskBytes, len(c.disk)
}

func (s *Service) CacheStats() CacheStats { return s.generated.stats() }
func (s *Service) ClearCache()            { s.generated.clear() }
func (c *posterCache) stats() CacheStats {
	v := CacheStats{
		MemoryHits:       c.memoryHits.Load(),
		DiskHits:         c.diskHits.Load(),
		Renders:          c.renders.Load(),
		Coalesced:        c.coalesced.Load(),
		MemoryEvictions:  c.memoryEvictions.Load(),
		DiskEvictions:    c.diskEvictions.Load(),
		DiskErrors:       c.diskErrors.Load(),
		MemoryLimitBytes: max(int64(0), c.memoryLimit+c.decodedLimit),
		DiskLimitBytes:   max(int64(0), c.diskLimit),
	}
	c.mu.Lock()
	v.MemoryBytes, v.MemoryEntries, v.InFlight = c.memory.Cost()+c.decoded.Cost(), c.memory.Len(), len(c.flights)
	c.mu.Unlock()
	c.diskMu.Lock()
	v.DiskBytes, v.DiskEntries = c.diskBytes, len(c.disk)
	c.diskMu.Unlock()
	return v
}

func (c *posterCache) clear() {
	c.mu.Lock()
	c.decoded.Clear()
	c.memory = lru.New(lru.Options[string, []byte]{
		MaxCost: c.memoryLimit,
		Cost:    func(_ string, data []byte) int64 { return int64(len(data)) },
		OnEvict: func(string, []byte) { c.memoryEvictions.Add(1) },
	})
	c.mu.Unlock()
	c.clearDisk()
}

// get coalesces both disk reads and rendering. A canceled caller stops waiting
// immediately; shared work is canceled only after its last interested caller
// leaves. No workers or timers survive an idle cache.
func (c *posterCache) get(ctx context.Context, key string, render func(context.Context) ([]byte, error)) ([]byte, error) {
	return c.getVariant(ctx, key, "", render)
}

func (c *posterCache) getVariant(ctx context.Context, key, previousKey string, render func(context.Context) ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if data, ok := c.memory.Get(key); ok {
		c.mu.Unlock()
		c.memoryHits.Add(1)
		c.touchDisk(key)
		return data, nil
	}
	flight := c.flights[key]
	if flight == nil {
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &posterFlight{done: make(chan struct{}), cancel: cancel}
		c.flights[key] = flight
		go c.run(workCtx, key, previousKey, flight, render)
	} else {
		c.coalesced.Add(1)
	}
	flight.waiters++
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		c.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 {
			flight.cancel()
			if c.flights[key] == flight {
				delete(c.flights, key)
			}
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-flight.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return flight.data, flight.err
	}
}

func (c *posterCache) run(ctx context.Context, key, previousKey string, f *posterFlight, render func(context.Context) ([]byte, error)) {
	defer f.cancel()
	epoch := c.diskEpoch.Load()
	data := c.readDisk(key)
	if data == nil && previousKey != "" && previousKey != key && ctx.Err() == nil {
		data = c.readDisk(previousKey)
	}
	var err error
	if data == nil {
		data, err = c.render(ctx, func(ctx context.Context) ([]byte, error) {
			c.renders.Add(1)
			return render(ctx)
		})
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			c.publishDisk(key, data, epoch)
		}
	}
	c.mu.Lock()
	if ctx.Err() != nil {
		data = nil
		err = ctx.Err()
	}
	if err == nil {
		c.putMemory(key, data)
	}
	f.data, f.err = data, err
	if c.flights[key] == f {
		delete(c.flights, key)
	}
	close(f.done)
	c.mu.Unlock()
}

// During local encoding, admit one poster render at a time. Running renders
// finish normally and release their slots before more work is admitted.
func (c *posterCache) render(ctx context.Context, work func(context.Context) ([]byte, error)) ([]byte, error) {
	for ctx.Err() == nil {
		limit := c.renderLimit
		busy := c.playbackBusy != nil && c.playbackBusy()
		if busy {
			limit = 1
		}
		c.mu.Lock()
		if c.renderActive < limit {
			c.renderActive++
			c.mu.Unlock()
			defer func() {
				c.mu.Lock()
				c.renderActive--
				close(c.renderChanged)
				c.renderChanged = make(chan struct{})
				c.mu.Unlock()
			}()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// The job goroutine owns its lowered OS thread until it exits,
			// so no unrelated Go work inherits that priority.
			if busy {
				var group sync.WaitGroup
				var data []byte
				var err error
				group.Go(func() {
					runtime.LockOSThread()
					hoststat.LowerWorkerPriority()
					data, err = work(ctx)
				})
				group.Wait()
				return data, err
			}
			return work(ctx)
		}
		changed := c.renderChanged
		c.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
	return nil, ctx.Err()
}

// putMemory holds mu and evicts only the least recently used entries needed to
// admit this item. Oversize results are served without disturbing hot entries.
func (c *posterCache) putMemory(key string, data []byte) {
	if size := int64(len(data)); size > c.memoryLimit || size == 0 {
		return
	}
	c.memory.Add(key, data)
}

func (c *posterCache) forgetDisk(key string) {
	if e := c.disk[key]; e != nil {
		c.diskBytes -= e.Value.(diskPoster).size
		c.diskLRU.Remove(e)
		delete(c.disk, key)
	}
}
func (c *posterCache) readDisk(key string) []byte {
	if c.dir == "" || !validCacheName(key+".jpg") {
		return nil
	}
	c.diskMu.Lock()
	indexed := c.disk[key]
	missing := c.diskReady && indexed == nil
	c.diskMu.Unlock()
	if missing {
		return nil
	}
	root, err := c.openRoot()
	if err != nil {
		c.diskErrors.Add(1)
		return nil
	}
	defer root.Close()
	name := key + ".jpg"
	before, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		c.diskMu.Lock()
		if indexed != nil && c.disk[key] == indexed {
			c.forgetDisk(key)
		}
		c.diskMu.Unlock()
		return nil
	}
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxCachedPoster || before.Size() < int64(cacheHeaderSize) {
		c.diskErrors.Add(1)
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		c.diskErrors.Add(1)
		return nil
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		c.diskErrors.Add(1)
		return nil
	}
	raw := make([]byte, int(before.Size()))
	_, err = io.ReadFull(f, raw)
	var extra [1]byte
	if n, readErr := f.Read(extra[:]); n != 0 || readErr != io.EOF {
		err = errors.New("overlay cache file changed during read")
	}
	data, valid := decodeCachedPoster(raw, key)
	if err != nil || !valid {
		c.diskErrors.Add(1)
		return nil
	}
	c.touchDisk(key)
	c.diskHits.Add(1)
	return data
}

func decodeCachedPoster(raw []byte, key string) ([]byte, bool) {
	offset := cacheHeaderSize
	if len(raw) < offset || len(raw) > maxCachedPoster || string(raw[:len(cacheEnvelope)]) != cacheEnvelope {
		return nil, false
	}
	storedKey := raw[len(cacheEnvelope) : len(cacheEnvelope)+sha256.Size]
	expectedKey, err := hex.DecodeString(key)
	if err != nil || !bytes.Equal(storedKey, expectedKey) {
		return nil, false
	}
	data := raw[offset:]
	if len(data) < 2 || data[len(data)-2] != 0xff || data[len(data)-1] != 0xd9 {
		return nil, false
	}
	digest := sha256.Sum256(data)
	if !bytes.Equal(raw[len(cacheEnvelope)+sha256.Size:offset], digest[:]) {
		return nil, false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	return data, err == nil && cfg.Width > 0 && cfg.Width <= 4000 && cfg.Height > 0 && cfg.Height <= 4000
}

func (c *posterCache) writeDisk(key string, data []byte, epoch uint64) {
	size := int64(cacheHeaderSize + len(data))
	if c.dir == "" || !validCacheName(key+".jpg") || (c.diskLimit > 0 && size > c.diskLimit) || size > maxCachedPoster || len(data) == 0 {
		return
	}
	headroom, ok := c.lockDiskSpace()
	if !ok {
		return
	}
	defer c.diskIO.Unlock()
	defer c.diskRevision.Add(1)
	if epoch != c.diskEpoch.Load() {
		return
	}
	root, err := c.openRoot()
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	defer root.Close()
	// All disk filenames are generated hashes; refuse replacement of symlinks,
	// directories, and other unexpected entries at a target name.
	name := key + ".jpg"
	if info, err := root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		c.diskErrors.Add(1)
		return
	}
	c.diskMu.Lock()
	var replaced int64
	if entry := c.disk[key]; entry != nil {
		replaced = entry.Value.(diskPoster).size
	}
	c.diskMu.Unlock()
	if !c.pruneDisk(root, headroom, size, replaced, key) {
		return
	}

	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		c.diskErrors.Add(1)
		return
	}
	temporary := ".overlay-" + hex.EncodeToString(random[:]) + ".tmp"
	f, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	defer root.Remove(temporary)
	defer f.Close()
	if err := datafs.TryLock(f); datafs.Held(err) {
		return
	}
	// Startup cleanup may have opened and removed the file before we locked it.
	stat, err := f.Stat()
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	if current, err := root.Lstat(temporary); err != nil || !os.SameFile(stat, current) {
		c.diskErrors.Add(1)
		return
	}
	digest := sha256.Sum256(data)
	keyDigest, _ := hex.DecodeString(key)
	_, err = io.Copy(f, io.MultiReader(strings.NewReader(cacheEnvelope), bytes.NewReader(keyDigest), bytes.NewReader(digest[:]), bytes.NewReader(data)))
	if err == nil {
		// Keep the temporary file locked until the atomic rename commits it.
		err = root.Rename(temporary, name)
	}
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	c.diskMu.Lock()
	c.forgetDisk(key)
	c.disk[key] = c.diskLRU.PushFront(diskPoster{key: key, size: size, touched: time.Now()})
	c.diskBytes += size
	c.diskMu.Unlock()
}
