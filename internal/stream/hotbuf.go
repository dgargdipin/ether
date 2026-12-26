package stream

import (
	"container/list"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/ramcache"
)

// segKey identifies a decoded segment in memory: the release state (by NZB
// digest) and the global segment number.
type segKey struct {
	rel string
	seg int
}

// segData is a decoded segment plus where it sits in its posted file.
//
// data is immutable once a segData is published (to the hot buffer, the RAM
// cache or a caller): reads lend it to response writers as views (see
// ReadViewsAtContext) that may outlive its place in any cache. Never write
// to it, and never give its memory back to a pool; eviction only drops the
// reference.
type segData struct {
	repairedSpan  bool // verified bytes covering several absent article slots
	rangeExact    bool // decoded length matches an explicit yEnc part range
	untrustedMeta bool // accepted bytes with discarded yEnc file metadata
	crcChecked    bool // this copy passed a trailer CRC that applies to it (core.ArticlePart.CRCChecked)
	data          []byte
	begin         int64 // 0-based offset of data[0] in the posted file
	fileSize      int64 // 0 if unknown
	total         int   // parts in the post, 0 if unknown
	name          string
	// article tags the message the bytes were decoded from (articleTag of
	// its message-ID), 0 if unknown. Another listing's copy is used only
	// when its tag names one of the reader's own messages for the slot.
	article uint64
	// fetched is set when the bytes were just fetched from providers: for
	// which playback session, until a session claims them (session_tally.go).
	fetched *providerFetch
}

func (s *segData) end() int64 { return s.begin + int64(len(s.data)) }

// hotBuffer is a byte-bounded LRU of decoded segments shared by every
// source of an Engine. A repaired span is stored under each slot it covers;
// its bytes are charged once, while any of those keys holds it.
type hotBuffer struct {
	extended *ramcache.Cache
	mu       sync.Mutex
	limit    int64
	used     int64
	ll       *list.List
	items    map[segKey]*list.Element
	refs     map[*segData]int
}

type hotEntry struct {
	key  segKey
	seg  *segData
	read time.Time // last put or get; the list is in this order
}

// hotIdle is how long an unread segment stays once no source has its release
// open. The disk cache still serves a play that comes back later.
const hotIdle = 5 * time.Minute

func newHotBuffer(limit int64) *hotBuffer {
	return &hotBuffer{limit: limit, ll: list.New(), items: map[segKey]*list.Element{}, refs: map[*segData]int{}}
}

func (k segKey) memoryKey() ramcache.Key {
	return ramcache.Key{Kind: ramcache.Usenet, ID: k.rel, Index: int64(k.seg)}
}

func (h *hotBuffer) get(k segKey) (*segData, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	el, ok := h.items[k]
	if !ok {
		seg, ok := h.extended.Get(k.memoryKey()).(*segData)
		return seg, ok
	}
	h.ll.MoveToFront(el)
	entry := el.Value.(*hotEntry)
	entry.read = time.Now()
	return entry.seg, true
}

func (h *hotBuffer) has(k segKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.items[k]
	return ok || h.extended.Get(k.memoryKey()) != nil
}

func (h *hotBuffer) put(k segKey, s *segData, aliases ...map[string]struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Preserve the first resident copy and its position in the LRU.
	if h.items[k] != nil {
		return
	}
	if s.repairedSpan {
		// Repaired spans stay in the local buffer, where their aliases
		// share a single byte charge.
		if h.extended.Has(k.memoryKey()) {
			return
		}
	} else {
		var owners map[string]struct{}
		if len(aliases) > 0 {
			owners = aliases[0]
		}
		if h.extended.PutUsenet(k.memoryKey(), s, int64(cap(s.data))+int64(len(s.name)), owners) {
			return
		}
	}
	limit := h.budget()
	if limit <= 0 || int64(cap(s.data)) > limit {
		return
	}
	h.items[k] = h.ll.PushFront(&hotEntry{key: k, seg: s, read: time.Now()})
	h.retain(s)
	h.trimLocked(limit)
}

// budget also caps the near read-ahead window, so readers do not fill a
// window larger than the buffer can hold.
func (h *hotBuffer) budget() int64 {
	return max(0, min(h.limit, hoststat.OptionalMemoryLimit()/8))
}

func (h *hotBuffer) trim() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.trimLocked(h.budget())
}

func (h *hotBuffer) trimLocked(limit int64) {
	for h.used > limit {
		h.remove(h.ll.Back())
	}
}

func (h *hotBuffer) retain(s *segData) {
	if h.refs[s] == 0 {
		h.used += int64(cap(s.data))
	}
	h.refs[s]++
}

func (h *hotBuffer) release(s *segData) {
	// These refs count cached keys only. Readers and lent slices hold Go
	// references of their own, so releasing a key only changes accounting.
	if h.refs[s]--; h.refs[s] <= 0 {
		delete(h.refs, s)
		h.used -= int64(cap(s.data))
	}
}

func (h *hotBuffer) remove(el *list.Element) {
	e := el.Value.(*hotEntry)
	h.ll.Remove(el)
	delete(h.items, e.key)
	h.release(e.seg)
}

// dropRelease removes every segment of a release state.
func (h *hotBuffer) dropRelease(rel string) {
	h.evict(map[string]bool{rel: true}, nil)
}

func (h *hotBuffer) evict(digests, protected map[string]bool) (freed int64, retained bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before := h.used
	for el := h.ll.Front(); el != nil; {
		next := el.Next()
		digest := el.Value.(*hotEntry).key.rel
		if digests == nil || digests[digest] {
			if protected[digest] {
				retained = true
			} else {
				h.remove(el)
			}
		}
		el = next
	}
	return before - h.used, retained
}

// evictUnread removes the segments nothing read since before, except those of
// the open releases: a paused play keeps what it has buffered.
func (h *hotBuffer) evictUnread(before time.Time, open map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for el := h.ll.Back(); el != nil; {
		prev := el.Prev()
		entry := el.Value.(*hotEntry)
		if !entry.read.Before(before) {
			return
		}
		if !open[entry.key.rel] {
			h.remove(el)
		}
		el = prev
	}
}

func (h *hotBuffer) usage() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.used
}
