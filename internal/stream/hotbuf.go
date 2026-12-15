package stream

import (
	"container/list"
	"sync"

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
	key segKey
	seg *segData
}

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
	return el.Value.(*hotEntry).seg, true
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
	// A repaired span can cover many keys. Keep its existing shared
	// accounting in the small hot buffer.
	if !s.repairedSpan {
		var owners map[string]struct{}
		if len(aliases) > 0 {
			owners = aliases[0]
		}
		h.extended.PutUsenet(k.memoryKey(), s, int64(cap(s.data))+int64(len(s.name)), owners)
	} else {
		h.extended.Remove(k.memoryKey())
	}
	if h.limit <= 0 || int64(len(s.data)) > h.limit {
		// The old slot is superseded even when its replacement cannot fit.
		if el := h.items[k]; el != nil {
			h.remove(el)
		}
		return
	}
	if el, ok := h.items[k]; ok {
		old := el.Value.(*hotEntry)
		if old.seg != s {
			h.release(old.seg)
			h.retain(s)
			old.seg = s
		}
		h.ll.MoveToFront(el)
	} else {
		h.items[k] = h.ll.PushFront(&hotEntry{key: k, seg: s})
		h.retain(s)
	}
	for h.used > h.limit {
		el := h.ll.Back()
		if el == nil {
			break
		}
		h.remove(el)
	}
}

func (h *hotBuffer) retain(s *segData) {
	if h.refs[s] == 0 {
		h.used += int64(len(s.data))
	}
	h.refs[s]++
}

func (h *hotBuffer) release(s *segData) {
	if h.refs[s]--; h.refs[s] <= 0 {
		delete(h.refs, s)
		h.used -= int64(len(s.data))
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

func (h *hotBuffer) usage() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.used
}
