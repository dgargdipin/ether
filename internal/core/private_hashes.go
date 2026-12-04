package core

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
)

// PrivateHashes is the set of lower-cased info hashes of the private
// torrent copies a search saw, kept beside its results: a later
// de-duplication or filter may drop a private copy while a public copy of
// the same torrent stays, and the search-time cache-hint ask must still
// leave that hash out. A record noted to also notes to its parent, so a
// query's own record (stored with its cached results) adds to its
// search's, and every note also reaches the process-wide record
// (PrivateHashSeen), so what one search, refill or preparation learns
// counts for every other.
type PrivateHashes struct {
	parent *PrivateHashes
	mu     sync.Mutex
	set    map[string]bool
}

type privateHashesKey struct{}

// WithPrivateHashes returns ctx carrying a new record, a child of ctx's.
func WithPrivateHashes(ctx context.Context) (context.Context, *PrivateHashes) {
	p := &PrivateHashes{parent: PrivateHashesFrom(ctx)}
	return context.WithValue(ctx, privateHashesKey{}, p), p
}

// PrivateHashesFrom returns ctx's record, or nil.
func PrivateHashesFrom(ctx context.Context) *PrivateHashes {
	p, _ := ctx.Value(privateHashesKey{}).(*PrivateHashes)
	return p
}

// NotePrivate records in ctx's record, if any, and in the process-wide
// record the hash of every private torrent in rels, fallbacks included.
func NotePrivate(ctx context.Context, rels []Release) {
	var hashes []string
	var walk func([]Release)
	walk = func(rels []Release) {
		for _, r := range rels {
			if r.Private && r.InfoHash != "" {
				hashes = append(hashes, r.InfoHash)
			}
			walk(r.Fallbacks)
		}
	}
	walk(rels)
	PrivateHashesFrom(ctx).add(hashes)
}

// NotePrivateHashes records hashes in ctx's record, if any, and in the
// process-wide record.
func NotePrivateHashes(ctx context.Context, hashes []string) {
	PrivateHashesFrom(ctx).add(hashes)
}

func (p *PrivateHashes) add(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	seenPrivate.add(hashes)
	for ; p != nil; p = p.parent {
		p.mu.Lock()
		if p.set == nil {
			p.set = map[string]bool{}
		}
		for _, h := range hashes {
			p.set[strings.ToLower(h)] = true
		}
		p.mu.Unlock()
	}
}

// Hashes returns the record's hashes, sorted; nil for a nil record.
func (p *PrivateHashes) Hashes() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.set) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.set))
	for h := range p.set {
		out = append(out, h)
	}
	slices.Sort(out)
	return out
}

// maxSeenPrivate bounds the process-wide record: past it the oldest hash
// is forgotten first. Each hash takes about 55 bytes (a 20-byte key in the
// set and in the eviction ring), about 11 MB when full.
const maxSeenPrivate = 200_000

// seenPrivate is the process-wide record: every private copy this process
// has seen, the root of every PrivateHashes record. It is in memory only;
// cached search results keep their own sets for a restart.
var seenPrivate privateRoot

type privateRoot struct {
	mu   sync.Mutex
	set  map[[20]byte]struct{}
	ring [][20]byte // insertion order; next is the oldest once full
	next int
}

// privateKey is a hex info hash's 20 bytes, or the SHA-1 of any other
// spelling, lower-cased.
func privateKey(hash string) [20]byte {
	hash = strings.ToLower(hash)
	var k [20]byte
	if len(hash) == 40 {
		if _, err := hex.Decode(k[:], []byte(hash)); err == nil {
			return k
		}
	}
	return sha1.Sum([]byte(hash))
}

func (r *privateRoot) add(hashes []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.set == nil {
		r.set = map[[20]byte]struct{}{}
	}
	for _, h := range hashes {
		k := privateKey(h)
		if _, ok := r.set[k]; ok {
			continue
		}
		if len(r.ring) < maxSeenPrivate {
			r.ring = append(r.ring, k)
		} else {
			delete(r.set, r.ring[r.next])
			r.ring[r.next] = k
			r.next = (r.next + 1) % maxSeenPrivate
		}
		r.set[k] = struct{}{}
	}
}

// PrivateHashSeen reports whether this process has seen a private copy of
// hash (any case), in any search, refill, preparation or cached answer.
func PrivateHashSeen(hash string) bool {
	if hash == "" {
		return false
	}
	k := privateKey(hash)
	seenPrivate.mu.Lock()
	defer seenPrivate.mu.Unlock()
	_, ok := seenPrivate.set[k]
	return ok
}

// ForgetPrivateHashes empties the process-wide record. Tests use it to
// start from a process that has seen nothing.
func ForgetPrivateHashes() {
	seenPrivate.mu.Lock()
	defer seenPrivate.mu.Unlock()
	seenPrivate.set, seenPrivate.ring, seenPrivate.next = nil, nil, 0
}
