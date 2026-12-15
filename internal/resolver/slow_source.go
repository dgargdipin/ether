package resolver

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

// A source that answers after the others, Play after Play, and never adds a
// release that becomes a playable candidate (an add-on whose only stream has
// no info hash, say) held every search that waits for the whole fleet. Once
// it has done so sourceWaitSkipAfter times in a row, Play stops waiting for
// it when every other source has answered and the arrived rows already hold
// something to play. It is still asked every time: its late rows join the
// search cache and later Plays, and one playable row makes Play wait for it
// again.
const (
	sourceWaitSkipAfter = 5
	// sourceLateMargin is how far behind the sources that supplied Play's
	// candidates an answer must be to count as late.
	sourceLateMargin = 500 * time.Millisecond
	// sourceWaitSettle lets the last waited-for source's rows reach the
	// arrived set before Play stops waiting (an add-on's rows follow its
	// status).
	sourceWaitSettle    = 100 * time.Millisecond
	maxSourceWaitStreak = 1000
)

func init() {
	store.Register("resolver_source_wait", 1, `
CREATE TABLE resolver_source_wait (
  source_id TEXT PRIMARY KEY,
  useless_streak INTEGER NOT NULL DEFAULT 0,
  not_waited INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);`)
}

// sourceWaitState is one source's run of consecutive late Play searches
// without a playable contribution.
type sourceWaitState struct {
	streak    int
	notWaited bool // Play does not wait for it once the others have answered
}

func (s *Service) loadSourceWait(ctx context.Context) {
	if s.db == nil {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT source_id, useless_streak, not_waited FROM resolver_source_wait`)
	if err != nil {
		return
	}
	defer rows.Close()
	loaded := map[string]sourceWaitState{}
	for rows.Next() {
		var id string
		var st sourceWaitState
		var notWaited int
		if rows.Scan(&id, &st.streak, &notWaited) == nil && id != "" {
			st.notWaited = notWaited == 1
			loaded[id] = st
		}
	}
	s.sourceWaitMu.Lock()
	if s.sourceWait == nil {
		s.sourceWait = loaded
	} else {
		for id, st := range loaded {
			if _, ok := s.sourceWait[id]; !ok {
				s.sourceWait[id] = st
			}
		}
	}
	s.sourceWaitMu.Unlock()
}

// notWaitedSources returns the sources Play does not wait for.
func (s *Service) notWaitedSources() map[string]bool {
	s.sourceWaitMu.Lock()
	defer s.sourceWaitMu.Unlock()
	var out map[string]bool
	for id, st := range s.sourceWait {
		if st.notWaited {
			if out == nil {
				out = map[string]bool{}
			}
			out[id] = true
		}
	}
	return out
}

func (s *Service) sourceWaitFor(id string) sourceWaitState {
	s.sourceWaitMu.Lock()
	defer s.sourceWaitMu.Unlock()
	return s.sourceWait[id]
}

// sourceOutcome is one source's part in a completed Play search.
type sourceOutcome struct {
	id, name string
	useful   bool // supplied a playable candidate (or a Newznab hit)
	late     bool // answered after every source that supplied one
}

// recordSourceOutcomes advances each late, useless source's streak and
// resets a source that supplied a playable candidate.
func (s *Service) recordSourceOutcomes(ctx context.Context, outcomes []sourceOutcome) {
	var changed []string
	s.sourceWaitMu.Lock()
	for _, o := range outcomes {
		if o.id == "" {
			continue
		}
		prev := s.sourceWait[o.id]
		next := prev
		switch {
		case o.useful:
			next = sourceWaitState{}
		case o.late:
			next.streak = min(next.streak+1, maxSourceWaitStreak)
			if next.streak >= sourceWaitSkipAfter {
				next.notWaited = true
			}
		}
		if next == prev {
			continue
		}
		if s.sourceWait == nil {
			s.sourceWait = map[string]sourceWaitState{}
		}
		if next == (sourceWaitState{}) {
			delete(s.sourceWait, o.id)
		} else {
			s.sourceWait[o.id] = next
		}
		changed = append(changed, o.id)
		attrs := []any{"source", logredact.Source(o.id), "name", logredact.Source(o.name), "streak", next.streak}
		switch {
		case next.notWaited && !prev.notWaited:
			s.logger().Info("play no longer waits for a slow source that adds nothing playable", append(attrs, "after_plays", sourceWaitSkipAfter)...)
		case o.useful && prev.notWaited:
			s.logger().Info("play waits for source again: it supplied a playable release", "source", logredact.Source(o.id), "name", logredact.Source(o.name), "previous_streak", prev.streak)
		case o.useful:
			s.logger().Info("slow source streak reset: it supplied a playable release", "source", logredact.Source(o.id), "name", logredact.Source(o.name), "previous_streak", prev.streak)
		}
	}
	s.sourceWaitMu.Unlock()
	if len(changed) == 0 || s.db == nil {
		return
	}
	s.persistWrite(ctx, func(ctx context.Context) error {
		now := s.now().Unix()
		for _, id := range changed {
			// Write the current state, so a reordered write is never stale.
			st := s.sourceWaitFor(id)
			var err error
			if st == (sourceWaitState{}) {
				_, err = s.db.ExecContext(ctx, `DELETE FROM resolver_source_wait WHERE source_id=?`, id)
			} else {
				_, err = s.db.ExecContext(ctx,
					`INSERT INTO resolver_source_wait(source_id, useless_streak, not_waited, updated_at) VALUES (?,?,?,?)
				 ON CONFLICT(source_id) DO UPDATE SET useless_streak=excluded.useless_streak, not_waited=excluded.not_waited, updated_at=excluded.updated_at`,
					id, st.streak, store.BoolInt(st.notWaited), now)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// sourceRound follows the sources of one Play search as they answer.
type sourceRound struct {
	svc       *Service
	started   time.Time
	notWaited map[string]bool // read-only after creation

	mu         sync.Mutex
	sources    map[string]roundSource
	lastWaited time.Time // newest answer from a source Play waits for
	handoff    time.Time // when Play stopped waiting; zero while it waits

	// Guarded by the searchPreparation's mu: the arrived row count the
	// slot offer was last looked up at, and whether it was found.
	offerRows int
	offerOK   bool
}

type roundSource struct {
	name, kind string
	status     string
	results    int
	at         time.Time
}

// watchSources follows each source's answer in a viewer's Play search. It
// needs the fleet's source list; without one Play waits as before.
func (p *searchPreparation) watchSources(ctx context.Context) (context.Context, *sourceRound) {
	if p.svc == nil || p.svc.indexer == nil || !playbackSearch(p.ctx) {
		return ctx, nil
	}
	dir, ok := p.svc.indexer.(core.IndexerDirectory)
	if !ok {
		return ctx, nil
	}
	listed := dir.EnabledIndexers()
	if len(listed) < 2 {
		return ctx, nil
	}
	notWaited := p.svc.notWaitedSources()
	round := &sourceRound{svc: p.svc, started: time.Now(), sources: make(map[string]roundSource, len(listed)), notWaited: map[string]bool{}}
	for _, e := range listed {
		if e.IndexerID == "" {
			continue
		}
		round.sources[e.IndexerID] = roundSource{name: e.Indexer, kind: e.Kind}
		if notWaited[e.IndexerID] {
			round.notWaited[e.IndexerID] = true
		}
	}
	parent := ctx
	return core.WithIndexerStatusObserver(ctx, func(st core.IndexerSearchStatus) {
		core.ObserveIndexerStatus(parent, st)
		round.observe(st)
	}), round
}

func (r *sourceRound) observe(st core.IndexerSearchStatus) {
	now := time.Now()
	r.mu.Lock()
	src, ok := r.sources[st.IndexerID]
	if !ok || src.status != "" {
		r.mu.Unlock()
		return
	}
	src.status, src.results, src.at = st.Status, st.Results, now
	r.sources[st.IndexerID] = src
	skipped := st.Status == core.IndexerStatusSkipped
	if !r.notWaited[st.IndexerID] && !skipped && now.After(r.lastWaited) {
		r.lastWaited = now
	}
	handoff := r.handoff
	r.mu.Unlock()
	if r.notWaited[st.IndexerID] && !handoff.IsZero() && !skipped {
		r.svc.logger().Info("play did not wait for a slow source",
			"source", logredact.Source(st.IndexerID), "name", logredact.Source(src.name),
			"saved_ms", now.Sub(handoff).Milliseconds(), "status", st.Status, "results", st.Results,
			"streak", r.svc.sourceWaitFor(st.IndexerID).streak)
	}
}

// pendingNotWaited returns the sources still pending when every source
// Play waits for has answered (and settled), or nil.
func (r *sourceRound) pendingNotWaited(now time.Time) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastWaited.IsZero() || now.Sub(r.lastWaited) < sourceWaitSettle {
		return nil
	}
	var pending []string
	for id, src := range r.sources {
		if src.status != "" {
			continue
		}
		if !r.notWaited[id] {
			return nil
		}
		pending = append(pending, id)
	}
	slices.Sort(pending)
	return pending
}

// unwaitedResults hands Play the arrived rows once only sources it does not
// wait for are still searching, provided those rows already hold something
// to play. The search keeps running and caches the late rows. Speculative
// and background work keeps waiting for the fleet.
func (p *searchPreparation) unwaitedResults(ctx context.Context, round *sourceRound) []core.Release {
	if round == nil || len(round.notWaited) == 0 || core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled || p.refreshingProfile || p.first.IsZero() || len(p.all) == 0 || time.Since(p.first) < discoveryWindow {
		return nil
	}
	if p.preferredID != "" && !p.seen[p.preferredID] {
		return nil
	}
	now := time.Now()
	pending := round.pendingNotWaited(now)
	if len(pending) == 0 || !p.playableArrivedLocked(round) {
		return nil
	}
	round.mu.Lock()
	if round.handoff.IsZero() {
		round.handoff = now
	}
	names := make([]string, 0, len(pending))
	for _, id := range pending {
		names = append(names, logredact.Source(round.sources[id].name))
	}
	round.mu.Unlock()
	p.svc.logger().Info("play stopped waiting for slow sources that add nothing playable",
		"sources", names, "candidates", len(p.all), "elapsed_ms", now.Sub(round.started).Milliseconds())
	return append([]core.Release(nil), p.all...)
}

// playableArrivedLocked reports whether the arrived rows hold something Play
// can try: a ranked candidate whose early check has not failed, or the
// picked version slot when its check has not failed.
func (p *searchPreparation) playableArrivedLocked(round *sourceRound) bool {
	if p.offerReady != nil {
		if p.slotGaveUp || p.slotOffer == nil {
			return false
		}
		if c := p.slotCheck; c != nil {
			select {
			case <-c.done:
				if c.result.err != nil || !c.result.healthy {
					return false
				}
			default:
			}
		}
		if round.offerRows != len(p.all) {
			round.offerRows = len(p.all)
			_, round.offerOK = p.slotOffer(p.all)
		}
		return round.offerOK
	}
	for _, c := range p.ranked {
		if p.svc.isBadRelease(c.rel) {
			continue
		}
		f := p.byID[c.rel.ID]
		if f == nil {
			f = p.byIdentity[discoveryIdentity(c.rel)]
		}
		if f == nil {
			return true
		}
		select {
		case <-f.done:
			if f.result.err == nil && f.result.healthy {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// noteSourceAnswers scores each source of a completed Play search: whether
// its rows became a playable candidate, and whether it answered after the
// sources whose rows did. rows is the complete, normalized answer.
func (p *searchPreparation) noteSourceAnswers(ctx context.Context, round *sourceRound, req core.SearchRequest, rows []core.Release, cutoff bool) {
	if round == nil || cutoff || len(rows) == 0 {
		return
	}
	round.mu.Lock()
	sources := make(map[string]roundSource, len(round.sources))
	byName := make(map[string]string, len(round.sources))
	for id, src := range round.sources {
		sources[id] = src
		if src.name != "" {
			byName[src.name] = id
		}
	}
	round.mu.Unlock()
	// Judge rows by the viewer's filters as Auto would, whichever version
	// was picked.
	rankReq := p.req
	rankReq.Prefer, rankReq.PreferredOnly = "", false
	rankCtx := core.WithLocalResponse(context.WithoutCancel(p.ctx))
	ranked, _, err := p.svc.rankCandidatesLocal(rankCtx, rankReq, req, p.profile, rows, nil, "", false)
	if err != nil {
		return
	}
	useful := map[string]bool{}
	mark := func(r core.Release) {
		if r.IndexerID != "" {
			useful[r.IndexerID] = true
		} else if id := byName[r.Indexer]; id != "" {
			useful[id] = true
		}
	}
	for _, c := range ranked {
		mark(c.rel)
		for _, f := range c.fallbacks {
			mark(f.rel)
		}
	}
	var lastUseful time.Time
	for id, src := range sources {
		if useful[id] && src.at.After(lastUseful) {
			lastUseful = src.at
		}
	}
	outcomes := make([]sourceOutcome, 0, len(sources))
	for id, src := range sources {
		if src.status == "" || src.status == core.IndexerStatusSkipped {
			continue // not asked in this search
		}
		o := sourceOutcome{id: id, name: src.name, useful: useful[id]}
		if !o.useful && (src.kind == "newznab" || src.kind == "torznab") && src.results > 0 {
			// A Newznab indexer with real hits is never held back.
			o.useful = true
		}
		o.late = !o.useful && !lastUseful.IsZero() && src.at.Sub(lastUseful) > sourceLateMargin
		outcomes = append(outcomes, o)
	}
	slices.SortFunc(outcomes, func(a, b sourceOutcome) int { return cmp.Compare(a.id, b.id) })
	p.svc.recordSourceOutcomes(ctx, outcomes)
}
