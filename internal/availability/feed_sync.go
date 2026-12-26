package availability

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// With a tail, offset is the last covered row relative to the walk's head.
// Without a tail, offset is the next row to request.
type feedCursor struct {
	tail   string
	offset int
}

func (c feedCursor) resume(size int) int {
	if c.tail == "" {
		return c.offset
	}
	// Leave room for an unseen row after the saved boundary when possible.
	return max(0, c.offset-min(50, size/2, max(0, size-2)))
}

// During a burst, front walks toward bridge while the older cursor stays
// relative to bridge. On reaching it, rebase the older cursor and rejoin it.
type feedCheckpoint struct {
	head, target, bridge string
	feedCursor
	front           feedCursor
	oldest, started int64
	synced          int64
	stored          bool
}

func (c *feedCheckpoint) cursor() *feedCursor {
	if c.bridge != "" {
		return &c.front
	}
	return &c.feedCursor
}

const (
	bootstrapTarget = "__ether_recent_history__"
	feedCatchingUp  = "Catching up on recent releases; progress is saved and fresh arrivals are polled first"
)

func (s *Service) checkpoint(ctx context.Context, f core.ReleaseFeed) (feedCheckpoint, error) {
	var c feedCheckpoint
	var gap int
	err := s.db.QueryRowContext(ctx, `SELECT anchor,catchup_target,catchup_tail,catchup_offset,gap,catchup_oldest,catchup_started,synced_at,catchup_bridge,catchup_front_tail,catchup_front_offset FROM availability_feeds WHERE source_id=? AND generation=?`, f.ID, f.Generation).Scan(&c.head, &c.target, &c.tail, &c.offset, &gap, &c.oldest, &c.started, &c.synced, &c.bridge, &c.front.tail, &c.front.offset)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	c.stored = err == nil
	// Old versions advanced past gaps. With catch-up on, recover the recent
	// feed history instead of presenting the lost boundary as proof of
	// complete coverage.
	if gap != 0 && c.target == "" && s.cfg().Availability.CatchUp {
		c.target = bootstrapTarget
	}
	// Turning off history catch-up still leaves any newer gap to finish.
	if c.target == bootstrapTarget && !s.cfg().Availability.CatchUp {
		c.target, c.feedCursor = c.bridge, c.front
		c.bridge, c.front = "", feedCursor{}
	}
	return c, err
}

type feedMatch struct {
	release string
	title   core.RatingKey
}

type feedMatchBatch struct {
	query string
	args  []any
}

func (s *Service) saveCheckpoint(ctx context.Context, f core.ReleaseFeed, c feedCheckpoint, message string, matches []feedMatch, complete bool) error {
	var batches []feedMatchBatch
	for batch := range slices.Chunk(matches, 64) {
		args := make([]any, 0, len(batch)*4)
		for _, match := range batch {
			args = append(args, f.ID, f.Generation, match.release, match.title)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(batch)), ",")
		batches = append(batches, feedMatchBatch{`INSERT INTO availability_feed_matches(source_id,generation,release_id,rating_key) VALUES ` +
			values + ` ON CONFLICT(source_id,generation,release_id,rating_key) DO NOTHING`, args})
	}
	// Match insertion and cursor publication have to commit together:
	// discovered counts only rows this checkpoint actually inserted.
	err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
		return s.writeCheckpoint(ctx, tx, f, c, message, batches, complete)
	})
	if errors.Is(err, errFeedGenerationMigrated) {
		return nil
	}
	return err
}

func (s *Service) writeCheckpoint(ctx context.Context, tx *sql.Tx, f core.ReleaseFeed, c feedCheckpoint, message string, batches []feedMatchBatch, complete bool) error {
	if err := s.guardLegacyFeedWrite(ctx, tx, f); err != nil {
		return err
	}
	if !c.stored {
		if _, err := tx.ExecContext(ctx, `DELETE FROM availability_feed_matches WHERE source_id=? AND generation<>?`, f.ID, f.Generation); err != nil {
			return err
		}
	}
	var count int64
	for _, batch := range batches {
		result, err := tx.ExecContext(ctx, batch.query, batch.args...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		count += inserted
	}
	synced := int64(0)
	if complete {
		synced = s.now().Unix()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO availability_feeds(source_id,generation,anchor,checked_at,synced_at,gap,message,discovered,catchup_target,catchup_tail,catchup_offset,catchup_oldest,catchup_started,last_new_at,catchup_bridge,catchup_front_tail,catchup_front_offset) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(source_id) DO UPDATE SET generation=excluded.generation,anchor=excluded.anchor,checked_at=excluded.checked_at,
 synced_at=CASE WHEN excluded.synced_at>0 THEN excluded.synced_at WHEN availability_feeds.generation<>excluded.generation THEN 0 ELSE availability_feeds.synced_at END,
 gap=excluded.gap,message=excluded.message,discovered=CASE WHEN availability_feeds.generation=excluded.generation THEN availability_feeds.discovered ELSE 0 END+excluded.discovered,
 last_new_at=CASE WHEN excluded.anchor<>'' AND (availability_feeds.anchor<>excluded.anchor OR availability_feeds.generation<>excluded.generation) THEN excluded.checked_at WHEN availability_feeds.generation<>excluded.generation THEN 0 ELSE availability_feeds.last_new_at END,
 catchup_target=excluded.catchup_target,catchup_tail=excluded.catchup_tail,catchup_offset=excluded.catchup_offset,
 catchup_oldest=excluded.catchup_oldest,catchup_started=excluded.catchup_started,
 catchup_bridge=excluded.catchup_bridge,catchup_front_tail=excluded.catchup_front_tail,catchup_front_offset=excluded.catchup_front_offset`, f.ID, f.Generation, c.head, s.now().Unix(), synced, store.BoolInt(c.target != ""), message, count, c.target, c.tail, c.offset, c.oldest, c.started, observedNewAt(c.head, s.now()), c.bridge, c.front.tail, c.front.offset)
	return err
}

func observedNewAt(head string, now time.Time) int64 {
	if head != "" {
		return now.Unix()
	}
	return 0
}

func pageSize(f core.ReleaseFeed) int {
	if f.PageMax >= 1 && f.PageMax <= 100 {
		return f.PageMax
	}
	return 100
}

// syncFeed spends at most MaxPages on a scheduled head poll and catch-up.
// A one-page budget leaves continuation to the cycles between head polls.
func (s *Service) syncFeed(parent context.Context, f core.ReleaseFeed, scheduled bool) error {
	parent = store.WithSQLiteBackgroundWriter(parent)
	c, err := s.checkpoint(parent, f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	limit := min(20, max(1, s.budgets().MaxPages))
	if f.SinglePage {
		limit = 1
	}
	size := pageSize(f)
	var matches []feedMatch
	save := func(message string, complete bool) error {
		return s.saveCheckpoint(parent, f, c, message, matches, complete)
	}
	finish := func() error {
		c = feedCheckpoint{head: c.head, stored: c.stored}
		return save("Feed is current within the recent-release window", true)
	}
	initial := c.head == "" && c.target == ""
	if initial && s.cfg().Availability.CatchUp {
		c.target = bootstrapTarget
	}
	saved := c
	// A stable feed either advances its active cursor, completes, or records
	// the reason it cannot continue. A failed boundary check replaces the
	// stale cursor with a rescan starting from a page we actually covered.
	headPollDue := scheduled || limit > 1 || c.target == ""
	offset, expected := 0, ""
	var headPage feedCursor
	resume := func(after int) {
		cursor := c.cursor()
		offset = max(after, cursor.resume(size))
		expected = ""
		if cursor.tail != "" && cursor.offset >= after {
			expected = cursor.tail
		}
	}
	if !headPollDue {
		resume(0)
	}
	policy := s.policy()
	for page := 0; page < limit; page++ {
		atHead := offset == 0 && expected == ""
		requestCtx := s.budgetContext(ctx, feedPage)
		if page == 0 && scheduled {
			requestCtx = s.budgetContext(ctx, headPoll)
		}
		requestCtx, coverage := core.WithSearchCoverage(requestCtx)
		releases, e := s.d.Feeds.Recent(requestCtx, f.ID, offset, size)
		if e != nil {
			if parent.Err() == nil {
				_ = save(safeReason(e), false)
			}
			return e
		}
		if atHead && len(releases) < size && !f.SinglePage {
			// Recent may have loaded page limits after the descriptor was read.
			for _, source := range s.feedSources() {
				if source.ID == f.ID {
					size = min(size, pageSize(source))
					break
				}
			}
		}
		incomplete := coverage.Incomplete()
		if !incomplete && expected != "" && feedIndex(releases, expected) < 0 {
			*c.cursor() = headPage
			if e = save(feedCatchingUp, false); e != nil {
				return e
			}
			c.stored = true
			saved = c
			matches = nil
			expected = ""
			offset = 0
			if headPage.tail != "" {
				offset = headPage.offset + 1
			}
			continue
		}
		if !incomplete && expected != "" && size == 1 {
			// A one-row page verifies the cursor by itself. Persist the next
			// offset even if this request used the last available page.
			offset++
			*c.cursor() = feedCursor{offset: offset}
			expected = ""
			continue
		}
		if !incomplete && len(releases) == 0 {
			return finish()
		}

		oldPage := true
		// A page entirely older than the previous sync can close a gap
		// whose target was deleted. Finish a pending historical walk first.
		pastGap := c.target != bootstrapTarget && c.synced > 0
		for i := range releases {
			r := &releases[i]
			r.Info = releaseparse.Parse(r.Name)
			if !r.PubDate.IsZero() && (c.oldest == 0 || r.PubDate.Unix() < c.oldest) {
				c.oldest = r.PubDate.Unix()
			}
			if r.PubDate.IsZero() || r.PubDate.After(s.now().Add(-time.Duration(max(60, s.cfg().Availability.EffectiveMovieEvidenceDays())+1)*24*time.Hour)) {
				oldPage = false
			}
			if r.PubDate.IsZero() || r.PubDate.After(time.Unix(c.synced, 0).Add(-24*time.Hour)) {
				pastGap = false
			}
		}
		eligible := feedCategories(f, releases)
		if e = s.retainFeed(ctx, f, eligible); e != nil {
			return e
		}
		if len(eligible) > 0 {
			matched, e := s.d.Catalog.ReleaseMatches(ctx, eligible)
			if e != nil {
				return e
			}
			for i, r := range eligible {
				for _, t := range matched[i] {
					if e = s.remember(ctx, f, t, r, policy); e != nil {
						return e
					}
					matches = append(matches, feedMatch{release: r.ID, title: t.Key})
				}
			}
		}
		if incomplete {
			// Retain useful rows and matches while keeping the last saved
			// boundaries. A partial response cannot verify or reset a cursor.
			return s.saveCheckpoint(parent, f, saved, safeReason(core.ErrSourceUnavailable), matches, false)
		}

		end := offset + len(releases)
		tail := feedCursor{tail: releases[len(releases)-1].ID, offset: end - 1}
		if atHead {
			headPage = tail
			previous := c.head
			c.head = releases[0].ID
			if previous != "" {
				switch i := feedIndex(releases, previous); {
				case i >= 0:
					if c.target == "" {
						return finish()
					}
					c.cursor().offset += i
				case c.target == "":
					c.target = previous
				case c.bridge == "" && c.feedCursor != (feedCursor{}):
					c.bridge = previous
				default:
					// Another burst arrived during the front walk. Read
					// through to the original bridge from this new head.
					*c.cursor() = feedCursor{}
				}
			}
		}
		if feedIndex(releases, c.target) >= 0 || len(releases) < size || oldPage ||
			(offset > 0 && pastGap) || (initial && c.target == "") || f.SinglePage {
			return finish()
		}
		rejoined := false
		if i := feedIndex(releases, c.bridge); i >= 0 {
			c.offset += offset + i
			c.bridge, c.front = "", feedCursor{}
			rejoined = true
		}
		if (atHead || rejoined) && c.cursor().offset >= end {
			resume(end - 1)
			continue
		}
		*c.cursor() = tail
		offset, expected = end, ""
	}
	if c.started == 0 {
		c.started = s.now().Unix()
	}
	return save(feedCatchingUp, false)
}

func feedIndex(releases []core.Release, id string) int {
	if id != "" {
		for i, r := range releases {
			if r.ID == id {
				return i
			}
		}
	}
	return -1
}

// Pagination always counts the raw page, including excluded categories. A page
// full of non-video releases must not look like the end of the movie/TV feed.
func feedCategories(f core.ReleaseFeed, rs []core.Release) []core.Release {
	if len(f.Categories) == 0 {
		return rs
	}
	out := make([]core.Release, 0, len(rs))
	for _, r := range rs {
		allowed := r.Category == 0 // some otherwise-valid APIs omit category attributes
		for _, cat := range f.Categories {
			if r.Category == cat || (cat%1000 == 0 && r.Category/1000 == cat/1000) {
				allowed = true
			}
		}
		if allowed {
			out = append(out, r)
		}
	}
	return out
}
