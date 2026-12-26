package availability

import (
	"context"
	"crypto/sha256"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

type discoveryMemoKey struct{}

type discoveryMemo struct {
	mu       sync.Mutex
	ready    bool
	snap     discoverySnapshot
	evidence core.SearchMemo
}

// decisionSetKey names one availability policy's decisions at one
// visibility revision in a frontend.VisibilityDecisions.
type decisionSetKey struct {
	service  *Service
	revision uint64
	policy   string
}

// decisionSet is a request's discovery decisions under one policy and
// revision, by title facts (a digest of the title). It remembers every title
// the request asked about, and a check that finds any of its own titles
// undecided decides every remembered undecided title at once: a page that
// checks its rows, then its cards, then validates its rows reads once, not
// once per card or row.
type decisionSet struct {
	// deciding is held while a batch is decided. Checks that arrive
	// meanwhile remember their titles first, so the next batch takes all of
	// them.
	deciding sync.Mutex

	mu      sync.Mutex // guards known, order and decided
	known   map[[sha256.Size]byte]core.Title
	order   [][sha256.Size]byte
	decided map[[sha256.Size]byte]bool
}

func newDecisionSet() any {
	return &decisionSet{known: map[[sha256.Size]byte]core.Title{}, decided: map[[sha256.Size]byte]bool{}}
}

// allowed answers pending (one title per key, named by facts) from the set,
// deciding first, together with every other remembered undecided title, when
// any of them is undecided. A batch cut short by its context is used for this
// check only and decided again by the next.
func (d *decisionSet) allowed(pending []core.Title, facts map[core.RatingKey][sha256.Size]byte, decide func([]core.Title) (map[core.RatingKey]bool, bool)) map[core.RatingKey]bool {
	d.mu.Lock()
	for _, t := range pending {
		digest := facts[t.Key]
		if _, done := d.decided[digest]; done {
			continue
		}
		if _, queued := d.known[digest]; !queued {
			d.known[digest] = t
			d.order = append(d.order, digest)
		}
	}
	d.mu.Unlock()

	d.deciding.Lock()
	defer d.deciding.Unlock()
	d.mu.Lock()
	if out, ok := d.answer(pending, facts); ok {
		d.mu.Unlock()
		return out
	}
	// This check's titles first. A remembered title that shares a key with
	// one already in the batch (another projection of the same title) waits
	// for the next batch: decisions come back by key.
	batch := make([]core.Title, 0, len(d.known))
	digests := make([][sha256.Size]byte, 0, len(d.known))
	inBatch := make(map[core.RatingKey]bool, len(d.known))
	add := func(digest [sha256.Size]byte) {
		t, queued := d.known[digest]
		if !queued || inBatch[t.Key] {
			return
		}
		inBatch[t.Key] = true
		batch = append(batch, t)
		digests = append(digests, digest)
	}
	for _, t := range pending {
		add(facts[t.Key])
	}
	for _, digest := range d.order {
		add(digest)
	}
	d.mu.Unlock()

	allowed, complete := decide(batch)
	if !complete {
		out := make(map[core.RatingKey]bool, len(pending))
		for _, t := range pending {
			out[t.Key] = allowed[t.Key]
		}
		return out
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, t := range batch {
		d.decided[digests[i]] = allowed[t.Key]
		delete(d.known, digests[i])
	}
	order := d.order[:0]
	for _, digest := range d.order {
		if _, queued := d.known[digest]; queued {
			order = append(order, digest)
		}
	}
	d.order = order
	out, _ := d.answer(pending, facts)
	return out
}

// answer reports pending's decisions when every one is decided. d.mu is held.
func (d *decisionSet) answer(pending []core.Title, facts map[core.RatingKey][sha256.Size]byte) (map[core.RatingKey]bool, bool) {
	out := make(map[core.RatingKey]bool, len(pending))
	for _, t := range pending {
		allowed, done := d.decided[facts[t.Key]]
		if !done {
			return nil, false
		}
		out[t.Key] = allowed
	}
	return out, true
}

// WithDiscoveryMemo shares one availability snapshot for the rest of this
// request. Home authorizes the same titles many times, and each check was
// cloning config and feed settings.
func WithDiscoveryMemo(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := discoveryMemoFrom(ctx); ok {
		return ctx
	}
	return context.WithValue(ctx, discoveryMemoKey{}, &discoveryMemo{})
}

func discoveryMemoFrom(ctx context.Context) (*discoveryMemo, bool) {
	if ctx == nil {
		return nil, false
	}
	memo, ok := ctx.Value(discoveryMemoKey{}).(*discoveryMemo)
	return memo, ok && memo != nil
}

func (s *Service) snapshotFor(ctx context.Context) discoverySnapshot {
	memo, ok := discoveryMemoFrom(ctx)
	if !ok {
		return s.discoverySnapshot()
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if !memo.ready {
		memo.snap = s.discoverySnapshot()
		memo.ready = true
	}
	return memo.snap
}
