package stream

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"log/slog"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

// The disk cache keeps a release's articles under that release's ID, and an
// ID names one indexer's listing. Two indexers listing the same posting give
// two IDs for the same articles, so a second viewer of the "same" release
// could miss every article the first viewer stored and fetch it again.
//
// A posted file's identity is its article list. Every source registers, per
// file, the cache namespace and slot base it reads and writes under (a file
// home). Before a fetch, a miss in the reader's own namespace tries the other
// homes of the same file, so each article is fetched from providers once
// while any listing of it is cached.
//
// A hit is used only if its article tag (segData.article) names one of the
// reader's own messages for that slot and its yEnc position fits the slot,
// so a stale or wrong home is an ordinary miss, never wrong bytes.
//
// Nothing is copied: read-ahead and play-ahead treat an article another
// listing holds on disk as covered. Only a managed preload, which pins and
// verifies its own release ID's copy, stores such an article again.

const (
	// maxFileHomes bounds the files remembered (a release has one to a few
	// hundred; an entry is about 150 bytes). Files opened or read recently
	// stay; an evicted file only loses cross-listing hits.
	maxFileHomes = 16384
	// maxHomesPerFile bounds the listings tried per miss.
	maxHomesPerFile = 4
	// maxHomeMisses drops a home after this many misses in a row when the
	// cache cannot say from memory whether its release is gone (a shared
	// cache, or a local one still counting itself at startup).
	maxHomeMisses = 32
)

type fileIdentity [sha256.Size]byte

type fileHome struct {
	cacheID string
	segBase int
}

type fileHomes struct {
	mu    sync.Mutex
	homes *lru.Cache[fileIdentity, []fileHome]

	// store keeps the homes across restarts (file_homes_store.go); nil
	// keeps them in memory only.
	store *homeStore
	// cached reports from memory whether the disk cache still holds a
	// release; nil never prunes on it.
	cached func(cacheID string) (cached, known bool)
	// misses counts each home's misses in a row (guarded by mu).
	misses map[homeKey]int
}

type homeKey struct {
	id   fileIdentity
	home fileHome
}

func newFileHomes(dir string, cached func(string) (bool, bool), log *slog.Logger) *fileHomes {
	h := &fileHomes{
		homes:  lru.New(lru.Options[fileIdentity, []fileHome]{MaxEntries: maxFileHomes}),
		cached: cached,
	}
	if dir != "" {
		h.store = newHomeStore(dir, log)
	}
	return h
}

// close waits for a running log compaction.
func (h *fileHomes) close() {
	if h != nil && h.store != nil {
		h.store.close()
	}
}

// evicted reports that the disk cache certainly no longer holds cacheID.
func (h *fileHomes) evicted(cacheID string) bool {
	_, gone := h.releaseGone(cacheID)
	return gone
}

func (h *fileHomes) releaseGone(cacheID string) (known, gone bool) {
	if h.cached == nil {
		return false, false
	}
	cached, known := h.cached(cacheID)
	return known, known && !cached
}

// missed notes that home held no copy of a slot of file id, and drops the
// home once it is certainly or very probably gone.
func (h *fileHomes) missed(id fileIdentity, home fileHome) {
	known, gone := h.releaseGone(home.cacheID)
	if known && !gone {
		return // the release is cached, just not this slot
	}
	h.mu.Lock()
	k := homeKey{id, home}
	if !gone {
		if h.misses == nil || len(h.misses) >= maxFileHomes {
			h.misses = map[homeKey]int{}
		}
		h.misses[k]++
		gone = h.misses[k] >= maxHomeMisses
	}
	if gone {
		delete(h.misses, k)
		h.dropLocked(id, home)
	}
	h.mu.Unlock()
}

// found resets home's misses.
func (h *fileHomes) found(id fileIdentity, home fileHome) {
	h.mu.Lock()
	delete(h.misses, homeKey{id, home})
	h.mu.Unlock()
}

// identity hashes the file's listed message-IDs in part order. It is
// computed once: the listing never changes after the release is parsed.
func (pf *postedFile) identity() (fileIdentity, bool) {
	pf.identOnce.Do(func() {
		listed := pf.file.SegmentCount()
		if listed <= 0 {
			return
		}
		h := sha256.New()
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(listed))
		h.Write(n[:])
		pf.mu.RLock()
		for i := range listed {
			if i < len(pf.slots) {
				h.Write([]byte(pf.slots[i].msgID))
			}
			h.Write([]byte{0})
		}
		pf.mu.RUnlock()
		h.Sum(pf.ident[:0])
		pf.identOK = true
	})
	return pf.ident, pf.identOK
}

// articleTag names the content of one article: the first 8 bytes of the
// SHA-256 of its message-ID, never 0.
func articleTag(msgID string) uint64 {
	if msgID == "" {
		return 0
	}
	sum := sha256.Sum256([]byte(msgID))
	return max(1, binary.LittleEndian.Uint64(sum[:8]))
}

// tag records the message seg was decoded from. seg may be nil.
func (seg *segData) tag(msgID string) {
	if seg != nil {
		seg.article = articleTag(msgID)
	}
}

// sharesSlot reports whether another listing's copy can stand in for listed
// slot i of pf: it must be the content of one of pf's own messages for the
// slot (the listed article or a repost), and its position must come from
// the article itself and agree with everything pf already knows.
func (pf *postedFile) sharesSlot(i int, seg *segData) bool {
	if seg == nil || seg.article == 0 || seg.repairedSpan || !seg.rangeExact || seg.untrustedMeta {
		return false
	}
	match := seg.article == articleTag(pf.msgID(i))
	for _, alt := range pf.alternates(i) {
		match = match || seg.article == articleTag(alt)
	}
	return match && pf.fitsSlot(i, seg) && pf.acceptCachedSegment(i, seg)
}

// registerHomes records where a playback open of rel reads and writes its
// files. Health checks and probes of releases nobody plays would only crowd
// out the files being watched, and a pass-through cache keeps nothing.
func (e *Engine) registerHomes(ctx context.Context, rel *release, cacheID string) {
	if e == nil || e.cache == nil || core.IsBackgroundCheck(ctx) || ctx.Value(healthWorkKey{}) == true || ctx.Value(probeOpenKey{}) == true {
		return
	}
	if pt, ok := e.cache.(interface{ PassThrough() bool }); ok && pt.PassThrough() {
		return
	}
	e.homes.register(rel, cacheID)
}

// register records that cacheID holds rel's files at their slot bases.
func (h *fileHomes) register(rel *release, cacheID string) {
	if h == nil || cacheID == "" {
		return
	}
	var added []storedHome
	for _, pf := range rel.files {
		if pf == nil {
			continue
		}
		id, ok := pf.identity()
		if !ok {
			continue
		}
		home := fileHome{cacheID: cacheID, segBase: pf.segBase}
		h.mu.Lock()
		list, _ := h.homes.Get(id) // also makes the file the most recent
		if !slices.Contains(list, home) {
			added = append(added, storedHome{id, home})
		}
		if len(list) == 0 || list[0] != home {
			h.homes.Add(id, withHome(list, home))
		}
		h.mu.Unlock()
	}
	if len(added) > 0 && h.store != nil {
		h.store.append(added, h)
	}
}

// withHome returns list with home first, bounded to maxHomesPerFile.
func withHome(list []fileHome, home fileHome) []fileHome {
	next := make([]fileHome, 0, min(len(list)+1, maxHomesPerFile))
	next = append(next, home)
	for _, other := range list {
		if other != home && len(next) < maxHomesPerFile {
			next = append(next, other)
		}
	}
	return next
}

// drop forgets one home of a file.
func (h *fileHomes) drop(id fileIdentity, home fileHome) {
	h.mu.Lock()
	delete(h.misses, homeKey{id, home})
	h.dropLocked(id, home)
	h.mu.Unlock()
}

// dropLocked forgets one home of a file. h.mu must be held.
func (h *fileHomes) dropLocked(id fileIdentity, home fileHome) {
	list, ok := h.homes.Peek(id)
	if !ok {
		return
	}
	next := slices.DeleteFunc(slices.Clone(list), func(other fileHome) bool { return other == home })
	if len(next) == 0 {
		h.homes.Remove(id)
	} else {
		h.homes.Add(id, next)
	}
}

// others returns the homes of pf other than (cacheID, pf.segBase).
func (h *fileHomes) others(pf *postedFile, cacheID string) []fileHome {
	if h == nil {
		return nil
	}
	id, ok := pf.identity()
	if !ok {
		return nil
	}
	if h.store != nil {
		h.store.load(h) // lazily, on the first lookup
	}
	h.mu.Lock()
	list, _ := h.homes.Get(id) // a file being read stays remembered
	h.mu.Unlock()
	out := make([]fileHome, 0, len(list))
	for _, home := range list {
		if home.cacheID != cacheID || home.segBase != pf.segBase {
			out = append(out, home)
		}
	}
	return out
}

// coveredByOtherListing reports whether another listing's home of pf holds
// listed slot i on disk. It reads no article; a copy that later fails the
// reader's checks is fetched by the reader as usual.
func (e *Engine) coveredByOtherListing(pf *postedFile, i int, cacheID string) bool {
	hc, _ := e.cache.(hasCache)
	if hc == nil || i < 0 || i >= pf.file.SegmentCount() {
		return false
	}
	for _, home := range e.homes.others(pf, cacheID) {
		if hc.Has(home.cacheID, home.segBase+i) {
			return true
		}
	}
	return false
}

// sharedFileSegment reads listed slot i of pf from another listing's cache
// namespace. A hit passes the same identity check as an ordinary cache hit;
// repaired spans and span references stay with their own listing.
func (e *Engine) sharedFileSegment(ctx context.Context, cacheID string, pf *postedFile, i int) (*segData, bool) {
	if e.cache == nil || i < 0 || i >= pf.file.SegmentCount() {
		return nil, false
	}
	homes := e.homes.others(pf, cacheID)
	if len(homes) == 0 {
		return nil, false
	}
	id, _ := pf.identity()
	hc, _ := e.cache.(hasCache)
	for _, home := range homes {
		slot := home.segBase + i
		if hc != nil && !hc.Has(home.cacheID, slot) {
			e.homes.missed(id, home)
			continue
		}
		b, ok := core.GetCachedSegment(ctx, e.cache, home.cacheID, slot)
		if !ok {
			e.homes.missed(id, home)
			continue
		}
		seg, ok := decodeSegment(b)
		if !ok || !pf.sharesSlot(i, seg) {
			// A wrong home (or one holding copies without article tags):
			// an ordinary miss, and not tried again.
			e.homes.drop(id, home)
			continue
		}
		e.homes.found(id, home)
		e.sharedHits.Add(1)
		return seg, true
	}
	return nil, false
}
