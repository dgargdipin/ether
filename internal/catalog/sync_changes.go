package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// TMDB's /movie/changes and /tv/changes list the ids edited in a date
// range of at most 14 days. The sync refreshes the stored titles among
// them, and only those: a title TMDB did not edit is never refetched or
// rewritten for its metadata. A title with full details gets a full
// detail fetch; a summary row gets the lean fetch. Both write through
// upsertMany, which writes nothing when nothing changed.

// changesSource is the /changes endpoint (*tmdb.Client).
type changesSource interface {
	Changes(ctx context.Context, tv bool, start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error)
}

// Split date ranges at TMDB's documented page limit (error 22). Single-day
// change lists can serve more pages, so keep reading while they are available.
// The per-pass budget also defines the stride of already saved cursors.
const changesSplitPages = 500
const changesMaxPages = 1000
const changedTitlesPerPass = 250

type personChangesSource interface {
	PersonChanges(context.Context, time.Time, time.Time, int) (*tmdb.Paged[tmdb.ChangedID], error)
}

type personChangeFeed struct{ personChangesSource }

func (p personChangeFeed) Changes(ctx context.Context, _ bool, start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
	return p.PersonChanges(ctx, start, end, page)
}

// syncChanges refreshes stored titles TMDB changed since the last pass.
// The first pass only records today: the mirror was just filled.
func (c *Catalog) syncChanges(ctx context.Context) error {
	src, ok := c.tmdb().(changesSource)
	if !ok || !c.TMDBConfigured() {
		return nil
	}
	today := c.now().UTC().Truncate(24 * time.Hour)
	demand := c.tmdbDemand()
	// Progress is kept per type: a type with no library stops advancing, so
	// when a library brings it back the feed resumes from where it stopped
	// and the edits made meanwhile are read.
	var syncErr error
	for _, tv := range []bool{false, true} {
		if !demand.of(tv) {
			continue
		}
		syncErr = errors.Join(syncErr, c.syncChangesType(ctx, src, tv, today))
		if ctx.Err() != nil {
			break
		}
	}
	if people, ok := src.(personChangesSource); ok && demand.any() && ctx.Err() == nil {
		// The person feed only invalidates cached profiles. Credits in the
		// title mirror are refreshed through the movie and TV feeds.
		var cached int
		err := c.db.QueryRowContext(ctx, `SELECT 1 FROM catalog_person_profiles WHERE fetched_at<>0 LIMIT 1`).Scan(&cached)
		switch {
		case err == nil:
			syncErr = errors.Join(syncErr, c.syncChangeFeed(ctx, personChangeFeed{people}, false, today,
				"changes_since_person", "changes_state_person", c.invalidateChangedPeople))
		case !errors.Is(err, sql.ErrNoRows):
			syncErr = errors.Join(syncErr, err)
		}
	}
	return errors.Join(syncErr, ctx.Err())
}

// changesKey is the meta key holding one type's change-feed progress.
func changesKey(tv bool) string { return "changes_since_" + demandKey(tv) }

func changesStateKey(tv bool) string { return "changes_state_" + demandKey(tv) }

type changesState struct {
	Deferred []int64       `json:"deferred,omitempty"`
	Next     *changeCursor `json:"next,omitempty"`
}

type manualSyncKey struct{}

func (c *Catalog) syncChangesType(ctx context.Context, src changesSource, tv bool, today time.Time) error {
	// A type with no progress of its own inherits the day older versions shared.
	return c.syncChangeFeed(ctx, src, tv, today, changesKey(tv), changesStateKey(tv),
		func(ctx context.Context, ids []int64) (refreshResult, error) { return c.refreshChanged(ctx, tv, ids) },
		"changes_since")
}

func (c *Catalog) syncChangeFeed(ctx context.Context, src changesSource, tv bool, today time.Time, dayKey, stateKey string,
	refresh func(context.Context, []int64) (refreshResult, error), fallback ...string) error {
	c.setProgress(func(p *SyncProgress) { p.Phase = "changes" })
	var state *changesState
	var raw string
	var invalid error
	err := c.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, stateKey).Scan(&raw)
	hadState := err == nil
	switch {
	case hadState:
		invalid = json.Unmarshal([]byte(raw), &state)
		if invalid == nil && state == nil {
			invalid = errors.New("missing changes state")
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if state == nil {
		state = &changesState{}
	}
	since, err := c.readChangesSince(ctx, append([]string{dayKey}, fallback...)...)
	if err != nil {
		return err
	}
	if invalid == nil && state.Next != nil && !state.Next.valid(since, today) {
		invalid = errors.New("invalid changes continuation")
	}
	futureSince := since.After(today)
	if invalid == nil && futureSince {
		invalid = errors.New("changes checkpoint is ahead of today")
	}
	if invalid != nil {
		if ctx.Value(manualSyncKey{}) != true {
			return fmt.Errorf("catalog: read TMDB changes state: %w", invalid)
		}
		if hadState {
			if err := c.setMeta(ctx, stateKey+"_rejected", raw); err != nil {
				return fmt.Errorf("catalog: preserve TMDB changes state: %w", err)
			}
		}
		state.Next = nil
		if since.IsZero() || futureSince {
			// Without a usable committed day, recover one provider window.
			since = today.AddDate(0, 0, 1-int(tmdb.ChangesMaxWindow/(24*time.Hour)))
		}
		c.log.Warn("catalog: rebuilding TMDB changes checkpoint", "tv", tv, "start", since.Format(time.DateOnly),
			"retained_pending", len(state.Deferred), "err", invalid)
		// IDs that could not be decoded remain only in the archived value.
		// Replaying the feed recovers IDs still present in the window.
	}
	// Catch up at most one provider window in each pass. An oversized
	// day's continuation is still handled by changedIDs.
	if !since.IsZero() {
		end := since.Add(tmdb.ChangesMaxWindow - 24*time.Hour)
		if today.After(end) && (state.Next == nil || !state.Next.Day.After(end)) {
			today = end
		}
	}
	var ids []int64
	var feedErr error
	var next *changeCursor
	if state.Next != nil || !since.IsZero() {
		ids, next, feedErr = c.changedIDs(ctx, src, tv, since, today, state.Next)
	}
	if feedErr != nil && invalid != nil {
		// Keep the original active checkpoint until the replay can save
		// progress, including any pending IDs it recovered from that value.
		return feedErr
	}
	if feedErr == nil {
		state.Next = next
	}
	// Retry older failures even if the feed fails. Check each ID only once
	// when it also reappears in the current feed window.
	seen := make(map[int64]bool, len(ids)+len(state.Deferred))
	work := make([]int64, 0, len(ids)+len(state.Deferred))
	for _, list := range [][]int64{state.Deferred, ids} {
		for _, id := range list {
			if id > 0 && !seen[id] {
				seen[id] = true
				work = append(work, id)
			}
		}
	}
	result, refreshErr := refresh(ctx, work)
	state.Deferred = retryableIDs(result, work, func(id int64) int64 { return id })
	rawState, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var saveErr error
	if feedErr == nil && (state.Next == nil || futureSince) {
		// Commit the day and outstanding work together. Read the start day
		// again next time to pick up edits made later that day.
		day := today
		if state.Next != nil {
			// Replace an impossible future baseline along with the first
			// valid continuation so the next pass can use it.
			day = since
		}
		_, saveErr = c.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES (?,?), (?,?)
			ON CONFLICT(k) DO UPDATE SET v=excluded.v`, stateKey, string(rawState), dayKey, day.Format(time.DateOnly))
	} else {
		saveErr = c.setMeta(ctx, stateKey, string(rawState))
	}
	if len(state.Deferred) != 0 {
		c.log.Warn("catalog: TMDB changes deferred", "tv", tv, "count", len(state.Deferred))
	}
	return errors.Join(feedErr, refreshErr, saveErr)
}

func (c *Catalog) readChangesSince(ctx context.Context, keys ...string) (time.Time, error) {
	for _, key := range keys {
		var value string
		err := c.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, key).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return time.Time{}, err
		}
		if day, err := time.Parse(time.DateOnly, value); err == nil {
			return day, nil
		}
	}
	return time.Time{}, nil
}

// changeCursor resumes an oversized single day. Keep the highest advertised
// page so a shrinking or empty response cannot silently end the window.
type changeCursor struct {
	Day        time.Time
	Page       int
	TotalPages int
	Open       bool // the day could still gain edits when paging stopped
}

func (cur changeCursor) valid(since, today time.Time) bool {
	return !cur.Day.IsZero() && cur.Day.Equal(cur.Day.UTC().Truncate(24*time.Hour)) &&
		!cur.Day.Before(since) && !cur.Day.After(today) &&
		cur.Page > 1 && cur.Page <= cur.TotalPages && (cur.Page-1)%changesMaxPages == 0
}

// changedIDs reads inclusive UTC windows. It returns a continuation only
// after collecting every page up to that point; an error leaves the previous
// continuation safe to replay.
func (c *Catalog) changedIDs(ctx context.Context, src changesSource, tv bool, since, today time.Time, resume *changeCursor) ([]int64, *changeCursor, error) {
	seen := map[int64]bool{}
	var ids []int64
	readPage := func(start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := src.Changes(ctx, tv, start, end, page)
		if err != nil {
			return nil, fmt.Errorf("catalog: TMDB changes tv=%t %s..%s page %d: %w", tv, start.Format(time.DateOnly), end.Format(time.DateOnly), page, err)
		}
		if res == nil || res.Page != 0 && res.Page != page || res.TotalPages < 0 {
			return nil, fmt.Errorf("catalog: invalid TMDB changes page %d for %s..%s", page, start.Format(time.DateOnly), end.Format(time.DateOnly))
		}
		return res, nil
	}
	var readWindow func(time.Time, time.Time, int, int, *tmdb.Paged[tmdb.ChangedID]) (*changeCursor, error)
	readWindow = func(start, end time.Time, firstPage, total int, first *tmdb.Paged[tmdb.ChangedID]) (*changeCursor, error) {
		for page := firstPage; ; page++ {
			res := first
			first = nil
			if res == nil {
				var err error
				res, err = readPage(start, end, page)
				if err != nil {
					// A UTC day cannot be split further. Keep every ID we could
					// fetch and let later dates advance, including when an older
					// server saved a continuation at the first unavailable page.
					if start.Equal(end) && page > changesSplitPages && tmdb.IsInvalidPage(err) {
						c.log.Warn("catalog: TMDB rejected a changes page, some edits may be missing",
							"day", start.Format(time.DateOnly), "tv", tv, "first_unavailable_page", page, "reported_pages", total)
						return nil, nil
					}
					return nil, err
				}
			}
			total = max(total, res.TotalPages)
			if len(res.Results) == 0 && (page > 1 || total > 1) {
				return nil, fmt.Errorf("catalog: empty TMDB changes page %d of %d for %s..%s", page, total, start.Format(time.DateOnly), end.Format(time.DateOnly))
			}
			if total > changesSplitPages && start.Before(end) {
				days := int(end.Sub(start) / (24 * time.Hour))
				mid := start.AddDate(0, 0, days/2)
				next, err := readWindow(start, mid, 1, 0, nil)
				if err != nil || next != nil {
					return next, err
				}
				return readWindow(mid.AddDate(0, 0, 1), end, 1, 0, nil)
			}
			c.setProgress(func(p *SyncProgress) { p.LastProgressAt = c.now() })
			for _, ch := range res.Results {
				if ch.ID > 0 && !seen[ch.ID] {
					seen[ch.ID] = true
					ids = append(ids, ch.ID)
				}
			}
			if page >= total {
				return nil, nil
			}
			if page-firstPage+1 == changesMaxPages {
				return &changeCursor{Day: start, Page: page + 1, TotalPages: total, Open: start.Equal(today)}, nil
			}
		}
	}

	if resume != nil {
		day := resume.Day.UTC()
		firstPage, total := resume.Page, resume.TotalPages
		var replay *tmdb.Paged[tmdb.ChangedID]
		if day.Before(today) {
			if resume.Open {
				// Late edits can shift page boundaries. Replay the day once
				// it has closed before we move past it.
				firstPage, total = 1, 0
			} else {
				// Check page one before trusting a continuation for a closed
				// day. An out-of-range page alone cannot confirm shrinkage.
				first, err := readPage(day, day, 1)
				if err != nil {
					return nil, nil, err
				}
				if first.TotalPages < total {
					firstPage, total, replay = 1, 0, first
				}
			}
		}
		next, err := readWindow(day, day, firstPage, total, replay)
		if err != nil {
			return nil, nil, err
		}
		if next != nil {
			return ids, next, nil
		}
		since = day.AddDate(0, 0, 1)
	}
	span := int(tmdb.ChangesMaxWindow/(24*time.Hour)) - 1
	for start := since; !start.After(today); {
		end := start.AddDate(0, 0, span)
		if end.After(today) {
			end = today
		}
		next, err := readWindow(start, end, 1, 0, nil)
		if err != nil {
			return nil, nil, err
		}
		if next != nil {
			return ids, next, nil
		}
		start = end.AddDate(0, 0, 1)
	}
	return ids, nil, nil
}

// refreshChanged refetches the changed ids the mirror holds.
func (c *Catalog) refreshChanged(ctx context.Context, tv bool, ids []int64) (refreshResult, error) {
	if len(ids) == 0 {
		return nil, ctx.Err()
	}
	result := make(refreshResult, len(ids))
	stored := make(map[int64]bool)
	digital := !tv && c.config().ReleaseMode == config.ModeDigital
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = int64(titleKey(tv, id))
			result[id] = refreshRemoved
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key, detail, released_ts FROM catalog_titles WHERE key IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var detail int
			var released int64
			if err := rows.Scan(&key, &detail, &released); err != nil {
				rows.Close()
				return nil, err
			}
			id := core.RatingKey(key).TMDB()
			delete(result, id)
			stored[id] = detail != 0 || digital && released > 0
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var detailed []int64
	var lean []uint64
	for _, id := range ids {
		detail, exists := stored[id]
		if !exists {
			continue
		}
		if len(detailed)+len(lean) == changedTitlesPerPass {
			break
		}
		if detail {
			detailed = append(detailed, id)
		} else {
			lean = append(lean, packFill(0, id))
		}
	}
	c.log.Info("catalog: TMDB changes", "tv", tv, "changed", len(ids), "stored_detailed", len(detailed), "stored_summary", len(lean))
	summary, err := c.fillByID(core.WithMetadataRefresh(ctx), tv, lean, true, true)
	for id, outcome := range summary {
		result[id] = outcome
	}
	if err != nil {
		return result, err
	}
	details, err := c.refreshDetails(ctx, tv, detailed)
	for id, outcome := range details {
		result[id] = outcome
	}
	return result, err
}

// refreshDetails refetches full details, fillWorkers at a time. A title
// gone from TMDB keeps its stored row.
func (c *Catalog) refreshDetails(ctx context.Context, tv bool, ids []int64) (refreshResult, error) {
	if len(ids) == 0 || !c.TMDBConfigured() || !c.demanded(tv) {
		return nil, ctx.Err()
	}
	start := debuggate.Start(ctx, c.log)
	parent := ctx
	ctx, cancel := context.WithCancel(core.WithMetadataRefresh(ctx))
	defer cancel()
	jobs := make(chan int64)
	result := make(refreshResult, len(ids))
	var mu sync.Mutex
	var stopErr error
	var failures refreshFailures
	var wg sync.WaitGroup
	for range fillWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				var err error
				if tv {
					err = c.fetchShowDetails(ctx, id)
				} else {
					err = c.fetchMovieDetails(ctx, id)
				}
				mu.Lock()
				switch {
				case err == nil:
					result[id] = refreshProcessed
				case errors.Is(err, core.ErrNotFound):
					result[id] = refreshRemoved
				case ctx.Err() == nil && failures.stop(err):
					stopErr = fmt.Errorf("catalog: refresh changed details: %w", err)
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
send:
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	err := errors.Join(stopErr, parent.Err())
	if !start.IsZero() {
		c.log.DebugContext(ctx, "catalog: detail refresh batch", "tv", tv, "requested", len(ids), "failures", failures.count, "took", time.Since(start), "outcome", logredact.ErrorKind(err))
	}
	return result, err
}
