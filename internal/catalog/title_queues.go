package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// On SQLite the season and series dates and the episodes' copy of their
// series' sort title are written at commit (store.SQLiteKeyWork), from
// queues the title triggers fill: a season to recompute, a series whose
// latest episode to look up again, a series or an episode whose sort title
// to copy.
//
// As trigger bodies they were UPDATEs of catalog_titles. SQLite compiles
// the program of every trigger a statement can fire, and of every trigger
// those can fire, into the statement, so each of them put the cascade of a
// title UPDATE into every title upsert: 237 KiB of a 1,662 KiB upsert, for
// work that a movie never does. A trigger that queues a key compiles to a
// few hundred bytes, and the work runs once per transaction, a set of keys
// at a time, the same 40 episodes of a season refreshing it once instead of
// 40 times.

const (
	seasonSortQueue      = "catalog_season_sort_pending"
	showAddedQueue       = "catalog_show_added_pending"
	episodeShowSortQueue = "catalog_episode_show_sort_pending"
)

var seasonSortWork = store.SQLiteKeyWork{
	Name:    "season dates",
	Queue:   seasonSortQueue,
	Columns: []string{"show_key", "season"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		_, err := conn.Exec(ctx, sqliteSeasonSortApply, high)
		return err
	},
}

var showAddedWork = store.SQLiteKeyWork{
	Name:    "series latest episode",
	Queue:   showAddedQueue,
	Columns: []string{"key"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		_, err := conn.Exec(ctx, sqliteShowAddedApply, high)
		return err
	},
}

// episodeShowSortWork queues (series, episode) for an episode whose series
// changed, and (series, 0) for a series whose sort title changed.
var episodeShowSortWork = store.SQLiteKeyWork{
	Name:    "episode series sort title",
	Queue:   episodeShowSortQueue,
	Columns: []string{"show_key", "key"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		_, err := conn.Exec(ctx, sqliteEpisodeShowSortApply, high)
		return err
	},
}

func init() {
	seasonSortWork.Register()
	showAddedWork.Register()
	episodeShowSortWork.Register()
	for _, w := range []store.SQLiteKeyWork{seasonSortWork, showAddedWork, episodeShowSortWork} {
		store.RegisterLocalTable(w.Queue)
	}
	// The dump carries catalog_titles with the series dates and sort titles
	// already derived, as the trigger bodies this work replaced kept them
	// (writes to catalog_titles itself are never replayed). Claim the
	// queues so a restore does not replay the triggers that fill them and
	// derive every restored title again at commit. The season queue is
	// shared with PostgreSQL's season fold, whose hook claims it
	// (season_sort_store.go).
	store.RegisterRestore("catalog_title_queues", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, showAddedQueue, episodeShowSortQueue)
}

var (
	sqliteSeasonSortApply = func() string {
		added, premiere := sqliteSeasonSortDates(sqliteProjectionNow)
		return `UPDATE catalog_titles SET season_added_ts=` + added + `,season_premiere_ts=` + premiere + `
WHERE key IN (SELECT s.key FROM ` + store.SQLiteKeyQueued(seasonSortQueue) + ` q CROSS JOIN catalog_titles s
 WHERE q.id<=?1 AND s.type='season' AND s.show_key=q.show_key AND s.season=q.season)
 AND (season_added_ts IS NOT ` + added + ` OR season_premiere_ts IS NOT ` + premiere + `)`
	}()

	sqliteShowAddedApply = func() string {
		date := sqliteShowAddedDate(sqliteProjectionNow)
		// NOT INDEXED keeps the rowid lookup of each queued key: the
		// planner otherwise reads every series through a type index.
		return `UPDATE catalog_titles NOT INDEXED SET show_added_ts=` + date + `
WHERE type='show' AND key IN (SELECT q.key FROM ` + store.SQLiteKeyQueued(showAddedQueue) + ` q WHERE q.id<=?1) AND show_added_ts IS NOT ` + date
	}()

	sqliteEpisodeShowSortApply = func() string {
		const sort = `COALESCE((SELECT p.sort_title FROM catalog_titles p WHERE p.key=catalog_titles.show_key AND p.type='show'),'')`
		queued := store.SQLiteKeyQueued(episodeShowSortQueue)
		return `UPDATE catalog_titles SET episode_show_sort_title=` + sort + `
WHERE key IN (SELECT q.key FROM ` + queued + ` q WHERE q.id<=?1 AND q.key<>0
 UNION SELECT e.key FROM ` + queued + ` q CROSS JOIN catalog_titles e
 WHERE q.id<=?1 AND q.key=0 AND e.type='episode' AND likelihood(e.show_key=q.show_key, 0.000001))
 AND type='episode' AND episode_show_sort_title IS NOT ` + sort
	}()
)

// sqliteTitleQueueTriggers replaces the season date, series date and
// episode sort title triggers with ones that queue their keys. The bulk
// season write (local_detail_write.go) still computes its own season and
// series dates and writes the sort title with its rows; while it holds the
// guard, the triggers queue nothing.
func sqliteTitleQueueTriggers() string {
	const idle = " AND " + sqliteBulkSeasonIdle
	const seasonChanged = "OLD.type IS NOT NEW.type OR OLD.show_key IS NOT NEW.show_key OR OLD.season IS NOT NEW.season OR " +
		"OLD.released_ts IS NOT NEW.released_ts OR OLD.release_known IS NOT NEW.release_known OR OLD.adult IS NOT NEW.adult"
	const oldShow = "CASE WHEN OLD.type='show' THEN OLD.key WHEN OLD.type='episode' THEN OLD.show_key END"
	const newShow = "CASE WHEN NEW.type='show' THEN NEW.key WHEN NEW.type='episode' THEN NEW.show_key END"
	season := seasonSortWork.Enqueue
	return seasonSortWork.Schema() + showAddedWork.Schema() + episodeShowSortWork.Schema() + `
DROP TRIGGER IF EXISTS catalog_season_sort_insert;
DROP TRIGGER IF EXISTS catalog_season_sort_delete;
DROP TRIGGER IF EXISTS catalog_season_sort_update;
DROP TRIGGER IF EXISTS catalog_show_added_insert;
DROP TRIGGER IF EXISTS catalog_show_added_delete;
DROP TRIGGER IF EXISTS catalog_show_added_update;
DROP TRIGGER IF EXISTS catalog_episode_show_sort_insert;
DROP TRIGGER IF EXISTS catalog_episode_show_sort_reparent;
DROP TRIGGER IF EXISTS catalog_episode_show_sort_parent_insert;
DROP TRIGGER IF EXISTS catalog_episode_show_sort_parent_update;
CREATE TRIGGER catalog_season_sort_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type IN ('season','episode')` + idle + ` BEGIN ` + season("NEW.show_key", "NEW.season") + ` END;
CREATE TRIGGER catalog_season_sort_delete AFTER DELETE ON catalog_titles
 WHEN OLD.type='episode'` + idle + ` BEGIN ` + season("OLD.show_key", "OLD.season") + ` END;
CREATE TRIGGER catalog_season_sort_update AFTER UPDATE OF type,show_key,season,released_ts,adult,release_epoch ON catalog_titles
 WHEN (` + seasonChanged + `)` + idle + ` BEGIN
 ` + seasonSortWork.EnqueueWhen("NEW.type IN ('season','episode')", "NEW.show_key", "NEW.season") + `
 ` + seasonSortWork.EnqueueWhen("OLD.type IN ('season','episode') AND (OLD.show_key IS NOT NEW.show_key OR OLD.season IS NOT NEW.season OR NEW.type NOT IN ('season','episode'))",
		"OLD.show_key", "OLD.season") + `
END;
CREATE TRIGGER catalog_show_added_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type IN ('show','episode')` + idle + ` BEGIN ` + showAddedWork.Enqueue(newShow) + ` END;
CREATE TRIGGER catalog_show_added_delete AFTER DELETE ON catalog_titles
 WHEN OLD.type='episode'` + idle + ` BEGIN ` + showAddedWork.Enqueue("OLD.show_key") + ` END;
CREATE TRIGGER catalog_show_added_update AFTER UPDATE OF type,show_key,released_ts,release_epoch ON catalog_titles
 WHEN (` + oldShow + ` IS NOT ` + newShow + ` OR OLD.type IS NOT NEW.type OR OLD.released_ts IS NOT NEW.released_ts OR OLD.release_known IS NOT NEW.release_known)` + idle + ` BEGIN
 ` + showAddedWork.EnqueueWhen(oldShow+" IS NOT NULL", oldShow) + `
 ` + showAddedWork.EnqueueWhen(newShow+" IS NOT NULL", newShow) + `
END;
CREATE TRIGGER catalog_episode_show_sort_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type='episode'` + idle + ` BEGIN ` + episodeShowSortWork.Enqueue("NEW.show_key", "NEW.key") + ` END;
CREATE TRIGGER catalog_episode_show_sort_reparent AFTER UPDATE OF show_key,type ON catalog_titles
 WHEN NEW.type='episode' AND (OLD.show_key<>NEW.show_key OR OLD.type<>NEW.type)` + idle + ` BEGIN ` + episodeShowSortWork.Enqueue("NEW.show_key", "NEW.key") + ` END;
CREATE TRIGGER catalog_episode_show_sort_parent_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type='show' BEGIN ` + episodeShowSortWork.Enqueue("NEW.key", "0") + ` END;
CREATE TRIGGER catalog_episode_show_sort_parent_update AFTER UPDATE OF sort_title,type ON catalog_titles
 WHEN NEW.type='show' AND (OLD.sort_title<>NEW.sort_title OR OLD.type<>NEW.type) BEGIN ` + episodeShowSortWork.Enqueue("NEW.key", "0") + ` END;
`
}
