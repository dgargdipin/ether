package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The fill fetches titles the export lists and the mirror lacks, one id a
// request, most popular first. It asks for the lean /movie/{id} and
// /tv/{id} (with title translations and aliases only) and stores a summary
// row, the shape a /discover result gives: title, original title, overview, release date,
// popularity, votes, rating, adult, original language, genres, poster and
// backdrop, plus the IMDb id, runtime and status. Credits, keywords,
// content rating, logos, collections, TVDB ids and
// seasons arrive when WarmDetails or a Get fetches details, as for any
// discovered title.
//
// A fetched title that does not meet the browse bar (unreleased, undated)
// is stored too, not browsable, so it is not fetched again;
// promoteReleased lists it when its date passes, and /changes refreshes it
// when TMDB edits it.

// summarySource is the lean per-id fetch (*tmdb.Client).
type summarySource interface {
	MovieSummary(ctx context.Context, id int64) (*tmdb.MovieDetails, error)
	TVSummary(ctx context.Context, id int64) (*tmdb.TVDetails, error)
}

// fillWorkers keeps TMDB's 40 requests a second busy at ~200 ms latency.
const fillWorkers = 8

// syncFillBudget is how many ids a sync fetches itself; the rest of the
// backlog is fetched by fillLoop between syncs, so a first sync under Off
// (about 1.5M ids) does not hold the sync for hours.
const syncFillBudget = 5000

// bulkFillGap is the backlog from which a /discover walk (20 titles a
// request) runs before the per-id fill (1 a request).
const bulkFillGap = 2000

// fillState is the backlog left for fillLoop.
type fillState struct {
	batch   sync.Mutex // separates a background batch from a foreground pass
	mu      sync.Mutex
	backlog map[bool][]uint64 // by tv; packFill, most popular first
	retryAt map[bool]time.Time
	day     map[bool]time.Time
	missed  map[bool]map[int64]bool
	wake    chan struct{}
}

const fillRetryDelay = time.Minute

func (f *fillState) set(tv bool, v []uint64, retry bool) {
	f.mu.Lock()
	if f.backlog == nil {
		f.backlog = map[bool][]uint64{}
		f.retryAt = map[bool]time.Time{}
	}
	f.backlog[tv] = v
	delete(f.retryAt, tv)
	if retry {
		f.retryAt[tv] = time.Now().Add(fillRetryDelay)
	}
	wake := f.wake
	f.mu.Unlock()
	if wake != nil && len(v) > 0 {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// take removes up to n ready IDs, or returns the delay until one type is ready.
func (f *fillState) take(n int) (bool, []uint64, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var wait time.Duration
	for _, tv := range []bool{false, true} {
		v := f.backlog[tv]
		if len(v) == 0 {
			continue
		}
		if delay := time.Until(f.retryAt[tv]); delay > 0 {
			if wait == 0 || delay < wait {
				wait = delay
			}
			continue
		}
		n = min(n, len(v))
		out := append([]uint64(nil), v[:n]...)
		f.backlog[tv] = v[n:]
		return tv, out, 0
	}
	return false, nil, wait
}

func (f *fillState) pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.backlog[false]) + len(f.backlog[true])
}

func (f *fillState) resetMisses(tv bool, day time.Time, full bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.day == nil {
		f.day = map[bool]time.Time{}
		f.missed = map[bool]map[int64]bool{}
	}
	if full || !day.Equal(f.day[tv]) {
		delete(f.missed, tv)
		f.day[tv] = day
	}
}

func (f *fillState) miss(tv bool, id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missed == nil {
		f.missed = map[bool]map[int64]bool{}
	}
	if f.missed[tv] == nil || len(f.missed[tv]) >= 50000 {
		f.missed[tv] = map[int64]bool{}
	}
	f.missed[tv][id] = true
}

func (f *fillState) wasMissed(tv bool, id int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.missed[tv][id]
}

// FillPending is how many export ids the mirror still has to fetch.
func (c *Catalog) FillPending() int { return c.fill.pending() }

// fillLoop fetches the backlog while no sync runs.
func (c *Catalog) fillLoop(ctx context.Context) {
	ctx = store.WithSQLiteBackgroundWriter(ctx)
	c.fill.mu.Lock()
	if c.fill.wake == nil {
		c.fill.wake = make(chan struct{}, 1)
	}
	wake := c.fill.wake
	c.fill.mu.Unlock()
	for ctx.Err() == nil {
		c.fill.batch.Lock()
		if c.syncing.Load() {
			c.fill.batch.Unlock()
			if !sleepCtx(ctx, 5*time.Second) {
				return
			}
			continue
		}
		tv, chunk, delay := c.fill.take(500)
		if len(chunk) > 0 {
			c.fillBatch(ctx, tv, chunk)
			c.fill.batch.Unlock()
			continue
		}
		c.fill.batch.Unlock()
		var retry <-chan time.Time
		var timer *time.Timer
		if delay > 0 {
			timer = time.NewTimer(delay)
			retry = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (c *Catalog) fillBatch(ctx context.Context, tv bool, chunk []uint64) {
	if !c.demanded(tv) {
		c.fill.set(tv, nil, false)
		return
	}
	result, err := c.fillByID(ctx, tv, chunk, false, false)
	pending := retryableIDs(result, chunk, fillID)
	if len(pending) == 0 {
		return
	}
	c.log.Warn("catalog: titles still needed from the TMDB export", "tv", tv, "pending", len(pending), "err", err)
	c.fill.mu.Lock()
	defer c.fill.mu.Unlock()
	c.fill.backlog[tv] = append(pending, c.fill.backlog[tv]...)
	c.fill.retryAt[tv] = time.Now().Add(fillRetryDelay)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// fillByID fetches and stores IDs (packFill values), overlapping fetching with
// batched writes. Export fills remember 404s for the current export day.
// Change events always check the provider again.
func (c *Catalog) fillByID(ctx context.Context, tv bool, ids []uint64, changed, report bool) (refreshResult, error) {
	if len(ids) == 0 || !c.TMDBConfigured() || !c.demanded(tv) {
		return nil, ctx.Err()
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int64)
	type fetched struct {
		id  int64
		t   core.Title
		err error
	}
	results := make(chan fetched, fillWorkers*2)
	var wg sync.WaitGroup
	var checked atomic.Int64
	for range fillWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				var t core.Title
				var err error
				if !changed && c.fill.wasMissed(tv, id) {
					err = core.ErrNotFound
				} else {
					checked.Add(1)
					t, err = c.fetchSummary(ctx, tv, id)
				}
				select {
				case results <- fetched{id: id, t: t, err: err}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, v := range ids {
			select {
			case jobs <- fillID(v):
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	result := make(refreshResult, len(ids))
	w := newSyncWriter(c)
	w.report = report
	w.exportFill = !changed && !report
	w.onCommitted = func(t core.Title, outcome refreshOutcome) { result[t.IDs.TMDB] = outcome }
	var failures refreshFailures
	var stopErr error
	for r := range results {
		if stopErr != nil || parent.Err() != nil {
			continue
		}
		switch {
		case errors.Is(r.err, core.ErrNotFound):
			if !changed && !c.fill.wasMissed(tv, r.id) {
				c.fill.miss(tv, r.id)
			}
			result[r.id] = refreshRemoved
		case r.err != nil:
			if failures.stop(r.err) {
				stopErr = fmt.Errorf("catalog: fill by id: %w", r.err)
				cancel()
			}
		default:
			if err := w.add(ctx, r.t, c.meetsThreshold(r.t)); err != nil {
				stopErr = err
				cancel()
			}
		}
	}
	if err := w.flush(parent); err != nil {
		stopErr = errors.Join(stopErr, err)
	}
	if report {
		c.setProgress(func(p *SyncProgress) { p.SummariesChecked += int(checked.Load()) })
	}
	return result, errors.Join(stopErr, parent.Err())
}

// fetchSummary is the lean fetch of one title as a summary row.
func (c *Catalog) fetchSummary(ctx context.Context, tv bool, id int64) (core.Title, error) {
	client := c.tmdb()
	lean, ok := client.(summarySource)
	if tv {
		var d *tmdb.TVDetails
		var err error
		if ok {
			d, err = lean.TVSummary(ctx, id)
		} else {
			d, err = client.TVDetails(ctx, id)
		}
		if err != nil {
			return core.Title{}, err
		}
		if d == nil || d.ID != id {
			return core.Title{}, fmt.Errorf("catalog: invalid TV summary for %d", id)
		}
		return c.tvSummaryToTitle(ctx, d), nil
	}
	var d *tmdb.MovieDetails
	var err error
	if ok {
		d, err = lean.MovieSummary(ctx, id)
	} else {
		d, err = client.MovieDetails(ctx, id)
	}
	if err != nil {
		return core.Title{}, err
	}
	if d == nil || d.ID != id {
		return core.Title{}, fmt.Errorf("catalog: invalid movie summary for %d", id)
	}
	return c.movieSummaryToTitle(ctx, d), nil
}

// movieSummaryToTitle is a /discover-shaped row from a lean movie fetch.
func (c *Catalog) movieSummaryToTitle(ctx context.Context, d *tmdb.MovieDetails) core.Title {
	t := c.movieToTitle(ctx, d.Movie)
	c.applyTranslatedNames(&t, d.Translations, d.AlternativeTitles)
	t.SummaryLanguage, _ = d.Translations.DescriptionLanguages(t.Summary, "")
	t.IDs.IMDB = d.IMDBID
	t.Status = d.Status
	t.PosterBrand = &core.PosterBrand{}
	if len(d.ProductionCompany) > 0 {
		brand := d.ProductionCompany[0]
		t.PosterBrand = posterBrand(brand.ID, brand.Name, brand.LogoPath)
	}
	if d.Runtime > 0 {
		t.Runtime = time.Duration(d.Runtime) * time.Minute
	}
	return t
}

// tvSummaryToTitle is a /discover-shaped row from a lean series fetch.
func (c *Catalog) tvSummaryToTitle(ctx context.Context, d *tmdb.TVDetails) core.Title {
	t := c.tvToTitle(ctx, d.TVShow)
	c.applyTranslatedNames(&t, d.Translations, d.AlternativeTitles)
	t.SummaryLanguage, _ = d.Translations.DescriptionLanguages(t.Summary, "")
	t.Status = d.Status
	t.PosterBrand = &core.PosterBrand{}
	if len(d.Networks) > 0 {
		brand := d.Networks[0]
		t.PosterBrand = posterBrand(brand.ID, brand.Name, brand.LogoPath)
	}
	t.LastAirDate = tmdb.ParseDate(d.LastAirDate)
	if len(d.EpisodeRunTime) > 0 && d.EpisodeRunTime[0] > 0 {
		t.Runtime = time.Duration(d.EpisodeRunTime[0]) * time.Minute
	}
	return t
}

// syncWriter batches synced titles into upsertMany transactions sized to
// hold the write lock about syncWriteHold, behind WAL back-pressure.
// onFlush runs after each stored batch (the
// /discover walk saves its resume point there).
type syncWriter struct {
	c           *Catalog
	show        []core.Title
	hide        []core.Title
	onFlush     func(context.Context) error
	onStored    func(core.Title)
	onCommitted func(core.Title, refreshOutcome)
	report      bool
	exportFill  bool
}

func newSyncWriter(c *Catalog) *syncWriter { return &syncWriter{c: c, report: true} }

func (w *syncWriter) add(ctx context.Context, t core.Title, browsable bool) error {
	if browsable {
		w.show = append(w.show, t)
	} else {
		w.hide = append(w.hide, t)
	}
	if len(w.show)+len(w.hide) >= syncWriteBatch {
		return w.flush(ctx)
	}
	return nil
}

func (w *syncWriter) pending() int { return len(w.show) + len(w.hide) }

func (w *syncWriter) setFlushHook(fn func(context.Context) error) { w.onFlush = fn }

type exportFillWriteKey struct{}

func (w *syncWriter) flush(ctx context.Context) error {
	sqliteFill := w.exportFill && store.DialectOf(w.c.db) == store.SQLite
	if sqliteFill {
		ctx = context.WithValue(ctx, exportFillWriteKey{}, true)
	}
	n := len(w.show) + len(w.hide)
	if n > 0 {
		// Back-pressure, not failure: wait for a long read to finish and
		// the checkpoint to drain.
		if n == 1 {
			if err := store.WaitWALBudget(ctx, w.c.db); err != nil {
				w.show, w.hide = w.show[:0], w.hide[:0] // the retry fetches them again
				return err
			}
		}
		var counts [refreshUnchanged + 1]int
		var addedTitles []core.Title
		added := 0
		committed := func(t core.Title, outcome refreshOutcome, visibleAdded bool) {
			counts[outcome]++
			if visibleAdded {
				added++
				if w.c.onTitlesAdded != nil {
					addedTitles = append(addedTitles, t)
				}
			}
			if w.onStored != nil {
				w.onStored(t)
			}
			if w.onCommitted != nil {
				w.onCommitted(t, outcome)
			}
		}
		items := make([]upsertItem, 0, n)
		for _, t := range w.show {
			items = append(items, upsertItem{t: t, o: upsertOpts{browsable: true}, committed: committed})
		}
		for _, t := range w.hide {
			items = append(items, upsertItem{t: t, committed: committed})
		}
		err := w.c.upsertSummaryChunks(ctx, items)
		w.show, w.hide = w.show[:0], w.hide[:0]
		if w.report {
			w.c.setProgress(func(p *SyncProgress) {
				p.TitlesAdded += added
				p.TitlesInserted += counts[refreshInserted]
				p.TitlesPromoted += counts[refreshPromoted]
				p.TitlesUpdated += counts[refreshUpdated]
				p.TitlesUnchanged += counts[refreshUnchanged]
			})
			if err == nil {
				w.c.clearSyncError(ctx)
			}
		}
		if len(addedTitles) > 0 {
			w.c.onTitlesAdded(addedTitles)
		}
		if err != nil {
			return err
		}
	}
	if w.onFlush != nil {
		return w.onFlush(ctx)
	}
	return nil
}
