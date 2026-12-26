package stream

import (
	"sync"
	"sync/atomic"
)

// sessionTally counts, for one playback session reading a source, the
// article bytes its reads obtained, each article once however often it is
// re-read: fetched from providers for this session, or from a cache.
//
// A session remembers the slots fetched from providers for it (its reads,
// read-ahead and play-ahead) until it reads them, from memory or from the
// disk the play-ahead wrote them to; they count as fetched then. Any other
// session counts those articles as from the cache, as it does disk-cache
// hits, another listing's copy and a shared fetch it joined. An article
// fetched for no session (while opening the release, an early opening read,
// a probe) is marked on the segment (segData.fetched) and counts as fetched
// for the first session that reads it.
type sessionTally struct {
	playID          string
	fetched, cached atomic.Int64

	mu      sync.Mutex
	seen    map[*postedFile][]uint64 // slots counted, per file
	pending map[*postedFile][]uint64 // slots fetched for this session, not yet read
}

// fetchedSlot marks seg, just fetched from providers for slot i of pf, as
// fetched for t (nil: for no session). It must be called before seg is
// published.
func (t *sessionTally) fetchedSlot(pf *postedFile, i int, seg *segData) {
	if seg == nil {
		return
	}
	seg.fetchedBy(t)
	if t == nil || i < 0 {
		return
	}
	t.mu.Lock()
	t.pending = setSlot(t.pending, pf, i, true)
	t.mu.Unlock()
}

// setSlot sets (or clears) slot i of pf in bits and reports the map.
func setSlot(bits map[*postedFile][]uint64, pf *postedFile, i int, on bool) map[*postedFile][]uint64 {
	if bits == nil {
		bits = map[*postedFile][]uint64{}
	}
	b := bits[pf]
	w, bit := i/64, uint64(1)<<(i%64)
	if w >= len(b) {
		if !on {
			return bits
		}
		b = append(b, make([]uint64, max(w+1, (pf.numSlots()+63)/64)-len(b))...)
		bits[pf] = b
	}
	if on {
		b[w] |= bit
	} else {
		b[w] &^= bit
	}
	return bits
}

func hasSlot(bits map[*postedFile][]uint64, pf *postedFile, i int) bool {
	b := bits[pf]
	w := i / 64
	return w < len(b) && b[w]&(uint64(1)<<(i%64)) != 0
}

type providerFetch struct {
	session   *sessionTally // nil: for no session
	unclaimed atomic.Bool
}

// fetchedBy marks seg as just fetched from providers for t (nil: for no
// session). It must be called before seg is published.
func (seg *segData) fetchedBy(t *sessionTally) {
	if seg != nil {
		seg.fetched = &providerFetch{session: t}
		seg.fetched.unclaimed.Store(true)
	}
}

// claim reports whether t is the session seg was fetched for, at most once.
func (seg *segData) claim(t *sessionTally) bool {
	f := seg.fetched
	return f != nil && (f.session == nil || f.session == t) && f.unclaimed.CompareAndSwap(true, false)
}

// obtained counts seg, which a read of the session got for slot i of pf.
// copied is what the read took from it; a repaired span covering several
// slots counts that instead of its whole length.
func (t *sessionTally) obtained(pf *postedFile, i int, seg *segData, copied int) {
	if t == nil || seg == nil || i < 0 {
		return
	}
	t.mu.Lock()
	counted := hasSlot(t.seen, pf, i)
	t.seen = setSlot(t.seen, pf, i, true)
	mine := hasSlot(t.pending, pf, i)
	if mine {
		t.pending = setSlot(t.pending, pf, i, false)
	}
	t.mu.Unlock()
	if counted {
		return
	}
	n := int64(len(seg.data))
	if seg.repairedSpan {
		n = int64(copied)
	}
	if seg.claim(t) || mine {
		t.fetched.Add(n)
	} else {
		t.cached.Add(n)
	}
}

// sessionTallies holds one tally per playback session that read a source.
// Sessions open and close a shared source a bounded number of times, so
// entries live as long as the source.
type sessionTallies struct {
	mu sync.Mutex
	by map[string]*sessionTally
}

// of returns the tally of playID, nil for reads outside a playback session.
func (t *sessionTallies) of(playID string) *sessionTally {
	if playID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.by == nil {
		t.by = map[string]*sessionTally{}
	}
	tally := t.by[playID]
	if tally == nil {
		tally = &sessionTally{playID: playID}
		t.by[playID] = tally
	}
	return tally
}

func (t *sessionTallies) bytes(playID string) (fetched, cached int64) {
	t.mu.Lock()
	tally := t.by[playID]
	t.mu.Unlock()
	if tally == nil {
		return 0, 0
	}
	return tally.fetched.Load(), tally.cached.Load()
}

// SessionSourceBytes implements core.SessionSourceReporter.
func (s *source) SessionSourceBytes(playID string) (fetched, cached int64) {
	return s.sessions.bytes(playID)
}

// SessionSourceBytes implements core.SessionSourceReporter over every volume.
func (a *archiveVolumesSource) SessionSourceBytes(playID string) (fetched, cached int64) {
	for _, v := range a.vols {
		f, c := v.SessionSourceBytes(playID)
		fetched += f
		cached += c
	}
	return fetched, cached
}
