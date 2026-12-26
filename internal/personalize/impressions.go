package personalize

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

// impression is one served hubs response, compacted for the recorder.
type impression struct {
	userID        int64
	app           string
	surface       string
	home          bool
	at            time.Time
	observedAt    time.Time
	analyticsOnly bool
	hc            core.HubContext
	rows          []servedRow
}

func (imp impression) observationTime() time.Time {
	if !imp.observedAt.IsZero() {
		return imp.observedAt
	}
	return imp.at
}

type servedRow struct {
	hubID, kind, title string
	position           int
	itemsOnly          bool
	itemOffset         int
	skipAnalytics      bool
	keys               []core.RatingKey
	features           []homeRankItem
}

// recorder holds one batch for replay and a bounded buffer of newer
// impressions. Recording does not wait for the database.
type recorder struct {
	store            *sqlStore
	log              *slog.Logger
	ch               chan impression
	flushReq         chan impressionFlush
	every            time.Duration
	maxBatch         int
	now              func() time.Time
	mu               sync.Mutex
	closed           bool
	home             map[homeWindowKey]*homeWindow
	homePendingItems int
	dropped          atomic.Int64
	written          atomic.Int64

	// Only the recorder loop updates the Home flush retry schedule.
	homeRetryAt    time.Time
	homeRetryDelay time.Duration
}

func newRecorder(st *sqlStore, log *slog.Logger, buffer int, every time.Duration) *recorder {
	return &recorder{store: st, log: log, ch: make(chan impression, buffer), flushReq: make(chan impressionFlush),
		every: every, maxBatch: 256, now: time.Now, home: make(map[homeWindowKey]*homeWindow)}
}

// record keeps the newest impressions when the buffer fills. The writer
// owns any batch it already took and retries it independently.
func (r *recorder) record(imp impression) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	select {
	case r.ch <- imp:
		return
	default:
	}
	select {
	case <-r.ch:
		if count := r.dropped.Add(1); count == 1 || count%1024 == 0 {
			r.log.Warn("personalize: impressions buffer full; replaced an older impression", "count", count)
		}
	default:
	}
	r.ch <- imp
}

// flush writes everything queued so far and returns when done (tests,
// shutdown, and admin reads that want fresh numbers).
type impressionFlush struct {
	accounting context.Context
	done       chan struct{}
	viewer     int64
}

func (r *recorder) flush(ctx context.Context) {
	r.flushViewer(ctx, 0)
}

func (r *recorder) flushViewer(ctx context.Context, viewer int64) {
	done := make(chan struct{})
	select {
	case r.flushReq <- impressionFlush{done: done, viewer: viewer, accounting: store.CarryQueryStats(context.Background(), ctx)}:
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// run keeps the active batch until it commits. Shutdown stops accepting
// impressions and gives remaining writes a separate, bounded drain.
func (r *recorder) run(ctx context.Context) {
	ctx = perftrace.WithOrigin(ctx, "personalize impressions")
	t := time.NewTicker(r.every)
	defer t.Stop()
	batch := make([]impression, 0, r.maxBatch)
	write := func(ctx context.Context) bool {
		if len(batch) == 0 {
			return true
		}
		if err := r.writeBatch(ctx, batch); err != nil {
			return false
		}
		r.written.Add(int64(len(batch)))
		clear(batch)
		batch = batch[:0]
		return true
	}
	drain := func(ctx context.Context, count int) bool {
		for range count {
			batch = append(batch, <-r.ch)
			if len(batch) >= r.maxBatch && !write(ctx) {
				return false
			}
		}
		return write(ctx)
	}
	defer func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		r.flushHome(shutdown, -1)
		if !write(shutdown) || !drain(shutdown, len(r.ch)) {
			r.log.Warn("personalize: impressions still pending at shutdown", "served", len(batch)+len(r.ch))
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case imp := <-r.ch:
			batch = append(batch, imp)
			if len(batch) >= r.maxBatch && !write(ctx) {
				return
			}
		case <-t.C:
			r.flushHome(ctx, 0)
			if !write(ctx) {
				return
			}
		case request := <-r.flushReq:
			// An explicit flush can have a waiting admin request. Charge it
			// for the drain without tying the writer to its cancellation.
			flushCtx := store.CarryQueryStats(ctx, request.accounting)
			r.flushHome(flushCtx, request.viewer)
			ok := drain(flushCtx, len(r.ch))
			close(request.done)
			if !ok {
				return
			}
		}
	}
}

func (r *recorder) writeBatch(ctx context.Context, batch []impression) error {
	rows, items := aggregate(batch, r.store.loc)
	apply := func(attempt context.Context) error {
		return r.store.writeImpressions(attempt, rows, items, batch)
	}
	for ctx.Err() == nil {
		err := store.RetryWrite(ctx, 30*time.Second, apply)
		if err == nil || ctx.Err() != nil {
			return err
		}
		// A rejecting trigger or a temporarily unavailable dependency can
		// recover without the database being marked busy.
		r.log.Warn("personalize: impressions still pending", "err", err, "served", len(batch))
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

// aggregate compacts a batch: one row per (user, day, hub) and per (user,
// day, item, hub), however many times the client polled.
func aggregate(batch []impression, loc *time.Location) ([]rowAgg, []itemAgg) {
	type rk struct {
		user int64
		day  int
		hub  string
	}
	type ik struct {
		user int64
		day  int
		key  core.RatingKey
		hub  string
	}
	rowIdx := map[rk]int{}
	itemIdx := map[ik]int{}
	var rows []rowAgg
	var items []itemAgg
	for _, imp := range batch {
		if imp.analyticsOnly {
			continue
		}
		observed := imp.observationTime()
		day := dayOf(observed, loc)
		at := ms(observed)
		for _, sr := range imp.rows {
			if !sr.itemsOnly {
				k := rk{imp.userID, day, sr.hubID}
				if i, ok := rowIdx[k]; ok {
					r := &rows[i]
					r.serves++
					r.bestPosition = min(r.bestPosition, sr.position)
					r.first, r.last = min(r.first, at), max(r.last, at)
					r.hc, r.title = imp.hc, sr.title
				} else {
					rowIdx[k] = len(rows)
					rows = append(rows, rowAgg{userID: imp.userID, day: day, hubID: sr.hubID, kind: sr.kind, title: sr.title,
						serves: 1, bestPosition: sr.position, first: at, last: at, hc: imp.hc})
				}
			}
			for idx, key := range sr.keys {
				rank := sr.position*1000 + sr.itemOffset + idx
				k := ik{imp.userID, day, key, sr.hubID}
				if i, ok := itemIdx[k]; ok {
					it := &items[i]
					it.shows++
					it.bestRank = min(it.bestRank, rank)
					it.first, it.last = min(it.first, at), max(it.last, at)
				} else {
					itemIdx[k] = len(items)
					items = append(items, itemAgg{userID: imp.userID, day: day, key: key, hubID: sr.hubID, kind: sr.kind,
						shows: 1, bestRank: rank, first: at, last: at})
				}
			}
		}
	}
	return rows, items
}

// kindOfHub maps a served hub id to its row kind. Rows the engine built
// are registered at assembly; the Plex front end's own rows and rows from
// before a restart are recognised by their id scheme.
func (e *Engine) kindOfHub(hubID string) string {
	e.hubMu.RLock()
	k, ok := e.hubKinds[hubID]
	e.hubMu.RUnlock()
	if ok {
		return k
	}
	return parseHubKind(hubID)
}

func parseHubKind(hubID string) string {
	switch {
	case core.IsLiveHomeSource(hubID):
		return hubID
	case hubID == "home.continue" || hubID == "continueWatching" || strings.Contains(hubID, ".inprogress"):
		return KindContinue
	case strings.Contains(hubID, ".recentlyadded"):
		return KindRecentlyAdded
	case hubID == "home.playlists":
		return KindPlaylists
	case isAvailabilityHub(hubID):
		kind, _ := sourceOf(hubID, "")
		return kind
	}
	stem := hubID
	for _, p := range []string{"home.", "movie.", "tv."} {
		if s, ok := strings.CutPrefix(hubID, p); ok {
			stem = s
			break
		}
	}
	best := ""
	for _, k := range kinds {
		if stem == k.slug || (k.dynamic && strings.HasPrefix(stem, k.slug+".")) {
			if len(k.slug) > len(best) {
				best = k.kind
			}
		}
	}
	if best != "" {
		return best
	}
	if strings.HasPrefix(stem, "collection.") {
		return KindCollectionPrefix + strings.TrimPrefix(stem, "collection.")
	}
	return "other"
}

func (e *Engine) registerHub(hubID, kind string) {
	e.hubMu.Lock()
	if len(e.hubKinds) > 20000 {
		e.hubKinds = map[string]string{}
	}
	e.hubKinds[hubID] = kind
	e.hubMu.Unlock()
}

// RecordImpressions implements core.ImpressionSink: it records what a user
// was shown, asynchronously. It never blocks.
func (e *Engine) RecordImpressions(user *core.User, hc core.HubContext, hubs []core.Hub) {
	e.recordPlexImpressions(user, hc, hubs, false)
}

// RecordHomeImpressions captures a delivered Plex shelf in the bounded Home recorder.
func (e *Engine) RecordHomeImpressions(user *core.User, hc core.HubContext, hubs []core.Hub) {
	e.recordPlexImpressions(user, hc, hubs, true)
}

func (e *Engine) recordPlexImpressions(user *core.User, hc core.HubContext, hubs []core.Hub, homeDelivery bool) {
	if user == nil || len(hubs) == 0 {
		return
	}
	at := hc.Now
	if at.IsZero() {
		at = e.now()
	}
	imp := impression{userID: user.ID, app: "plex", home: hc.SectionID == 0 || hc.HomeScoped, at: at, hc: hc, rows: make([]servedRow, 0, len(hubs))}
	for i, h := range hubs {
		keys := make([]core.RatingKey, 0, len(h.Items))
		for _, t := range h.Items {
			keys = append(keys, t.Key)
		}
		imp.rows = append(imp.rows, servedRow{hubID: h.ID, kind: e.kindOfHub(h.ID), title: h.Title, position: i, keys: keys})
	}
	if homeDelivery {
		e.noteImpressionViewer(user, imp)
		e.attachHomeFeatures(&imp, user, hubs)
		e.rec.recordHome(imp)
		return
	}
	e.queueImpression(user, imp)
	e.rankerRecordServe(user, hc, hubs, at)
}

func (e *Engine) queueImpression(user *core.User, imp impression) {
	e.noteImpressionViewer(user, imp)
	e.rec.record(imp)
}

func (e *Engine) noteImpressionViewer(user *core.User, imp impression) {
	e.mu.Lock()
	hc := imp.hc
	hc.Now = imp.observationTime()
	if prev := e.lastCtx[user.ID]; !hc.Now.Before(prev.Now) {
		e.lastCtx[user.ID] = hc
	}
	if _, ok := e.users[user.ID]; !ok {
		e.users[user.ID] = *user
	}
	e.mu.Unlock()
}
