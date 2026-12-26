package debrid

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// CacheHintCandidate is one torrent a cache-hint source is asked about: its
// info hash (lower case), whether any copy of it comes from a private
// tracker, and the enabled provider kinds with no answer of their own.
type CacheHintCandidate struct {
	InfoHash      string
	Private       bool
	ProviderKinds []string
}

// CacheHinter asks the sources that know which torrents a debrid service
// holds (plugins with the debrid_cache_hints capability). Enabled reports,
// without any I/O, whether any source would be asked. CacheHints calls found
// with each source's answer, info hash -> provider kinds holding it, as the
// answer arrives, and returns once every source answered or ctx ended.
type CacheHinter interface {
	Enabled() bool
	CacheHints(ctx context.Context, cands []CacheHintCandidate, found func(map[string][]string))
}

// SearchCacheHinter is a CacheHinter whose sources may also be asked when a
// title's search completes (plugins with the debrid_cache_hints_search
// capability). SearchReady reports, without any I/O, whether any source
// would be asked about the title named by key now. SearchCacheHints asks
// them about it as CacheHints does, checking each source again as it
// starts, and skips a source asked about that title recently or busy.
type SearchCacheHinter interface {
	SearchReady(key string) bool
	SearchCacheHints(ctx context.Context, key string, cands []CacheHintCandidate, found func(map[string][]string))
}

const (
	// cacheHintDeadline bounds the whole ask, from the first read to the
	// last hint written; Play never waits longer.
	cacheHintDeadline = 500 * time.Millisecond
	// maxCacheHintTorrents is the shortlist preparation looks at.
	maxCacheHintTorrents = 12
	// searchCacheHintDeadline bounds a search-time ask the same way
	// (wasm.CacheHintSearchDeadline is the plugin side of it).
	searchCacheHintDeadline = 2 * time.Second
	// maxSearchCacheHintTorrents is the most torrents a search-time ask
	// names.
	maxSearchCacheHintTorrents = 100
	// searchHintWorkers run the search-time asks; searchHintQueue more
	// wait. An ask that finds the queue full is dropped.
	searchHintWorkers = 2
	searchHintQueue   = 16
)

// SetCacheHinter attaches the cache-hint sources; nil detaches them.
func (s *Service) SetCacheHinter(h CacheHinter) {
	if h == nil {
		s.hinter.Store(nil)
		return
	}
	s.hinter.Store(&h)
}

func (s *Service) cacheHinter() CacheHinter {
	if h := s.hinter.Load(); h != nil {
		return *h
	}
	return nil
}

// explicitPlay reports whether ctx is a viewer's Play: marked by the start
// paths that serve one (core.WithExplicitPlay), never inferred from the
// playback purpose that downloads and failovers carry too, and not
// speculative, unattended, background or analysis work.
func explicitPlay(ctx context.Context) bool {
	return core.ExplicitPlay(ctx) && !core.PlayCacheHintsSuppressed(ctx) &&
		!core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx)
}

// askCacheHints asks the cache-hint sources about a prepared shortlist on an
// explicit Play whose lead is not known cached, for the providers that have
// no answer of their own (neither in discovery memory nor remembered by the
// account). One cacheHintDeadline covers those reads, the lead lookup
// included, the ask and the writes: a read still blocked at the deadline
// ends the round, each positive for a pair it asked about goes through
// ApplyHints as it arrives, and nothing is written after the deadline.
// Misses, errors and late answers write nothing.
func (x *Indexer) askCacheHints(ctx context.Context, out []core.Release) {
	if len(out) == 0 || ctx.Err() != nil || !shadowed(ctx, lane.SiteHintsPlay, lane.PlayHints, lane.PluginProvider, explicitPlay(ctx)) {
		return
	}
	h := x.svc.cacheHinter()
	if h == nil || !h.Enabled() {
		return
	}
	var lead string
	if r := out[0]; r.Protocol == core.ProtocolTorrent && r.InfoHash != "" {
		lead = strings.ToLower(r.InfoHash)
	}
	var all []CacheHintCandidate
	seen := map[string]int{} // hash -> all index
	for _, r := range out {
		if r.Protocol != core.ProtocolTorrent || r.InfoHash == "" {
			continue
		}
		hash := strings.ToLower(r.InfoHash)
		if i, ok := seen[hash]; ok {
			all[i].Private = all[i].Private || r.Private
			continue
		}
		if len(all) == maxCacheHintTorrents {
			continue
		}
		seen[hash] = len(all)
		// A hash this process saw a private copy of is sent as private.
		all = append(all, CacheHintCandidate{InfoHash: hash, Private: r.Private || core.PrivateHashSeen(hash)})
	}
	if len(all) == 0 {
		return
	}
	started := time.Now()
	var answers atomic.Int64
	var asked atomic.Bool
	x.svc.askHints(ctx, cacheHintDeadline, lead, all, func(ctx context.Context, cands []CacheHintCandidate, found func(map[string][]string)) {
		asked.Store(true)
		h.CacheHints(ctx, cands, func(answer map[string][]string) {
			answers.Add(int64(len(answer)))
			found(answer)
		})
	})
	// asked is false when every account already had an answer or the
	// lead is known cached: the reads alone decided.
	x.svc.log.Info("debrid: play cache hints", "torrents", len(all), "asked", asked.Load(), "answers", answers.Load(),
		"elapsed_ms", time.Since(started).Milliseconds())
}

// AskSearchCacheHints asks the search-time cache-hint sources about a
// title's completed search results, for the providers that have no answer
// of their own: up to maxSearchCacheHintTorrents distinct torrent hashes,
// lower case, in the order found. A hash is left out if any copy of it in
// rels, fallbacks included, is marked private, wherever that copy comes, or
// if the search's gather (core.SearchGather.PrivateHashes) or this process
// (core.PrivateHashSeen) saw a private copy of it that a de-duplication or
// filter dropped before rels.
// key names the title (and episode); without one, or when no source would
// be asked about it now, nothing is read or asked. A lead known cached
// does not end the round. The caller decides when a search asks.
//
// It only picks the hashes and hands the ask to the background runner,
// then returns: the caller never waits, and its results are ranked with
// the hints already known. The ask runs on the service's own context,
// with ctx's purpose and background budget but not its cancellation; one
// searchCacheHintDeadline covers the reads, the ask and the writes, as on
// Play: each positive for a pair it asked about goes through ApplyHints as
// it arrives, for later reads to see, and nothing is written after the
// deadline. An ask for a key already queued or running, or one that finds
// the queue full or the service closed, is dropped and reserves nothing.
func (s *Service) AskSearchCacheHints(ctx context.Context, rels []core.Release, key string) {
	if len(rels) == 0 || key == "" || ctx.Err() != nil || !s.Enabled() {
		return
	}
	h, ok := s.cacheHinter().(SearchCacheHinter)
	if !ok || !h.SearchReady(key) {
		return
	}
	// skip holds the hashes not to send: every private one, before the
	// cap, then each one already listed.
	skip := map[string]bool{}
	for _, hash := range core.SearchGatherFrom(ctx).PrivateHashes() {
		skip[hash] = true
	}
	var private func([]core.Release)
	private = func(rels []core.Release) {
		for _, r := range rels {
			if r.Private {
				skip[strings.ToLower(r.InfoHash)] = true
			}
			private(r.Fallbacks)
		}
	}
	private(rels)
	var all []CacheHintCandidate
	for _, r := range rels {
		if len(all) == maxSearchCacheHintTorrents {
			break
		}
		hash := strings.ToLower(r.InfoHash)
		if r.Protocol != core.ProtocolTorrent || hash == "" || skip[hash] || core.PrivateHashSeen(hash) {
			continue
		}
		skip[hash] = true
		all = append(all, CacheHintCandidate{InfoHash: hash})
	}
	if len(all) == 0 {
		return
	}
	s.hintJobs.enqueue(ctx, key, func(ctx context.Context) {
		// A private copy learned while the ask waited counts too.
		all := slices.DeleteFunc(all, func(c CacheHintCandidate) bool { return core.PrivateHashSeen(c.InfoHash) })
		if len(all) == 0 || !h.SearchReady(key) {
			return
		}
		s.askHints(ctx, searchCacheHintDeadline, "", all, func(ctx context.Context, cands []CacheHintCandidate, found func(map[string][]string)) {
			// The last check, after the account reads and right before
			// the plugins are called.
			cands = slices.DeleteFunc(slices.Clone(cands), func(c CacheHintCandidate) bool { return core.PrivateHashSeen(c.InfoHash) })
			if len(cands) > 0 {
				h.SearchCacheHints(ctx, key, cands, found)
			}
		})()
	})
}

// Close stops the search-time asks: queued ones are dropped, running ones
// cancelled and waited for. Pending verdict writes are drained. It is safe
// to call more than once.
func (s *Service) Close() {
	s.endLife()
	s.hintJobs.close()
	s.verdictWriter.close()
	// The removal work was cancelled first and never waits on a write once
	// cancelled: it ends, then what it wrote last (a taken item settled
	// kept) drains with the rest, before the database closes.
	s.cleanups.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), claimDrainWait)
	defer cancel()
	s.claims.close(ctx)
}

// WaitSearchCacheHints blocks until no search-time ask is queued or
// running, or the service is closed, so a test can look at an ask's
// effect.
func (s *Service) WaitSearchCacheHints() { s.hintJobs.wait() }

// hintRunner runs the search-time asks: searchHintWorkers at a time,
// searchHintQueue more waiting, at most one queued or running per key. Its
// workers start with the first ask.
type hintRunner struct {
	mu     sync.Mutex
	idle   sync.Cond
	ctx    context.Context
	cancel context.CancelFunc
	jobs   chan hintJob
	keys   map[string]bool // queued or running
	closed bool
	wg     sync.WaitGroup
}

type hintJob struct {
	key string
	src context.Context // the purpose and budget the ask runs with
	run func(context.Context)
}

// enqueue hands run to a worker, unless key is already queued or running,
// the queue is full or the runner closed.
func (r *hintRunner) enqueue(src context.Context, key string, run func(context.Context)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.keys[key] {
		return
	}
	if r.jobs == nil {
		r.ctx, r.cancel = context.WithCancel(context.Background())
		r.jobs = make(chan hintJob, searchHintQueue)
		r.keys = map[string]bool{}
		r.idle.L = &r.mu
		for range searchHintWorkers {
			r.wg.Add(1)
			go r.work()
		}
	}
	select {
	case r.jobs <- hintJob{key: key, src: src, run: run}:
		r.keys[key] = true
	default:
	}
}

func (r *hintRunner) work() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case j := <-r.jobs:
			if r.ctx.Err() == nil {
				ctx := core.InheritBackground(core.InheritIndexerPurpose(r.ctx, j.src), j.src)
				if core.KeptBackground(j.src) {
					ctx = core.WithKeptBackground(ctx)
				}
				j.run(ctx)
			}
			r.mu.Lock()
			delete(r.keys, j.key)
			if len(r.keys) == 0 {
				r.idle.Broadcast()
			}
			r.mu.Unlock()
		}
	}
}

// close drops the queued jobs, releasing their contexts, cancels the
// running ones and waits for them; every caller returns only after that
// wait.
func (r *hintRunner) close() {
	r.mu.Lock()
	var cancel context.CancelFunc
	if !r.closed {
		r.closed = true
		cancel = r.cancel
		for drained := false; !drained; {
			select {
			case j := <-r.jobs:
				delete(r.keys, j.key)
			default:
				drained = true
			}
		}
		if r.idle.L != nil {
			r.idle.Broadcast()
		}
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

func (r *hintRunner) wait() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.keys) > 0 && !r.closed {
		r.idle.Wait()
	}
}

// askHints is one round under deadline: the reads (cacheHintCandidates with
// lead), the ask and the writes. A read still blocked at the deadline ends
// the round. The returned wait blocks until the round's reads and ask have
// returned, which may be after the round ended.
func (s *Service) askHints(ctx context.Context, deadline time.Duration, lead string, all []CacheHintCandidate, ask func(context.Context, []CacheHintCandidate, func(map[string][]string))) (wait func()) {
	hctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	var wg sync.WaitGroup
	wait = wg.Wait
	read := make(chan []CacheHintCandidate, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		read <- s.cacheHintCandidates(hctx, lead, all)
	}()
	var cands []CacheHintCandidate
	select {
	case cands = <-read:
	case <-hctx.Done():
		return
	}
	if len(cands) == 0 || hctx.Err() != nil {
		return
	}
	index := make(map[string]int, len(cands)) // hash -> cands index
	for i, c := range cands {
		index[c.InfoHash] = i
	}
	var mu sync.Mutex
	open := true
	found := func(answer map[string][]string) {
		mu.Lock()
		if !open || hctx.Err() != nil {
			mu.Unlock()
			return
		}
		var hinted []core.Release
		for hash, kinds := range answer {
			i, ok := index[strings.ToLower(hash)]
			if !ok {
				continue
			}
			var asked []string
			for _, k := range kinds {
				if slices.Contains(cands[i].ProviderKinds, k) && !slices.Contains(asked, k) {
					asked = append(asked, k)
				}
			}
			if len(asked) > 0 {
				hinted = append(hinted, core.Release{Protocol: core.ProtocolTorrent, InfoHash: cands[i].InfoHash, Private: cands[i].Private, DebridCached: asked})
			}
		}
		mu.Unlock()
		if len(hinted) > 0 {
			s.ApplyHints(hctx, hinted) // writes nothing once hctx ended
		}
	}
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		ask(hctx, slices.Clone(cands), found)
	}()
	select {
	case <-done:
	case <-hctx.Done():
	}
	mu.Lock()
	open = false
	mu.Unlock()
	return
}

// cacheHintCandidates does the reads before an ask: nil when the lead is
// known cached, in discovery memory or remembered cached by an account,
// otherwise the shortlist entries with at least one provider kind whose
// account has no answer of its own. It reads each account's remembered
// answers for the whole shortlist at once. It owns all.
func (s *Service) cacheHintCandidates(ctx context.Context, lead string, all []CacheHintCandidate) []CacheHintCandidate {
	if lead != "" && s.KnownCached(lead) {
		return nil
	}
	hashes := make([]string, len(all))
	for i, c := range all {
		hashes[i] = c.InfoHash
	}
	for _, e := range s.active() {
		kind := s.kindOf(e)
		known := s.knownAvailability(ctx, e, hashes)
		remembered := e.rememberedAnswers(ctx, hashes)
		if lead != "" && remembered[lead].verdict == answerCached {
			return nil
		}
		for i, c := range all {
			if _, ok := known[c.InfoHash]; ok || slices.Contains(c.ProviderKinds, kind) || remembered[c.InfoHash].verdict != "" {
				continue
			}
			all[i].ProviderKinds = append(all[i].ProviderKinds, kind)
		}
	}
	if s.hintsReadHook != nil {
		s.hintsReadHook()
	}
	if ctx.Err() != nil {
		return nil
	}
	var cands []CacheHintCandidate
	for _, c := range all {
		if len(c.ProviderKinds) > 0 {
			cands = append(cands, c)
		}
	}
	return cands
}

// kindOf reads e's configured kind under the lock UpdateConfig holds while
// it replaces the configuration.
func (s *Service) kindOf(e *entry) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return e.config().Kind
}
