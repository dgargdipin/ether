package availability

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const moviePublicationBackfill = "availability_movie_publication_backfill"

// moviePublicationTitles is the most catalogue titles one chunk covers.
const moviePublicationTitles = 2000

func init() {
	const component = "availability_movie_publication"
	store.RegisterAfter(component, "availability_gate", "availability_home_release_sources", "availability_torrent_file_evidence", "catalog_section_hub_revision")
	// The recheck reads every movie, so it runs after the server listens, in
	// chunks of movie keys. Until a chunk reaches a movie, the movie keeps
	// the admission v0.4.1 gave it.
	store.Register(component, 1, store.BackfillPending(moviePublicationBackfill))
	store.RegisterBackfill(moviePublicationBackfill, component, 1, moviePublicationChunk(store.SQLite), moviePublicationChunk(store.Postgres))
}

func moviePublicationChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "catalog_titles", "t", "key", cursor, moviePublicationTitles)
		if err != nil {
			return "", false, err
		}
		for _, statement := range recheckMoviePublication(d, r.Where) {
			if _, err := tx.ExecContext(ctx, statement, r.Args...); err != nil {
				return "", false, err
			}
		}
		return r.Next, r.Last, nil
	}
}

// pendingMoviesSQL is the movies, of the catalogue titles t that match
// where, still awaiting their home release. checked=0 marks a recent movie
// whose release dates were never read: nothing speaks against its copies. A
// home date more than a year after the cinema date is a new edition's, and so is
// any date more than two years after the film's year (too_late), as in
// releasepolicy.MoviePublicationFor.
func pendingMoviesSQL(d store.Dialect, where string) string {
	now := "(" + store.ClockMillisSQL(d) + ")/1000"
	return `WITH known_dates AS (
 SELECT t.key,t.released_ts,COALESCE(h.checked,0) AS checked,COALESCE(h.theatrical,-1) AS theatrical,
 CASE WHEN t.year>0 THEN (CAST(t.year AS BIGINT)-1967)*31556952 ELSE 9223372036854775807 END AS too_late,
 COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=t.key AND kind BETWEEN 1 AND 3),0) AS cinema,
 COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=t.key AND kind IN (4,5)),
 CASE WHEN h.theatrical=-1 AND NOT EXISTS (SELECT 1 FROM catalog_home_release_dates WHERE key=t.key) THEN h.earliest_ts ELSE 0 END) AS home
 FROM catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key WHERE t.type='movie' AND ` + where + `
 ), first_dates AS (
 SELECT key,checked,theatrical,CASE WHEN released_ts>=too_late THEN 0 ELSE released_ts END AS released_ts,
 CASE WHEN cinema>=too_late THEN 0 ELSE cinema END AS cinema,CASE WHEN home>=too_late THEN 0 ELSE home END AS home
 FROM known_dates
 ), cinema_dates AS (
 SELECT key,released_ts,checked,theatrical,cinema,home,
 CASE WHEN released_ts=0 OR (cinema<>0 AND cinema>released_ts) THEN cinema ELSE released_ts END AS in_cinemas
 FROM first_dates
 ), movie_dates AS (
 SELECT key,released_ts,checked,theatrical,cinema,
 CASE WHEN in_cinemas<>0 AND home>in_cinemas+31622400 THEN 0 ELSE home END AS home
 FROM cinema_dates
 ), pending_movies AS (
 SELECT key,checked FROM movie_dates WHERE home>(` + now + `)+259200
 OR (home=0 AND (checked=0 OR theatrical=1) AND ((released_ts<>0 AND released_ts>=(` + now + `)-2592000) OR (cinema<>0 AND cinema>=(` + now + `)-2592000)))
 )
 `
}

// Sticky openings and the home-source flag predate the publication check.
// Clear admissions for movies still awaiting home release, then let the
// normal queue rejudge each retained descriptor before reusing its check.
// Each statement takes the arguments of where once.
func recheckMoviePublication(d store.Dialect, where string) []string {
	pending := pendingMoviesSQL(d, where)
	return []string{
		pending + `DELETE FROM availability_gate WHERE closed=0 AND rating_key IN (SELECT key FROM pending_movies WHERE checked=1)`,
		pending + `UPDATE catalog_section_hub_revision SET generation=generation+1,visibility=visibility+1
 WHERE media='movie' AND EXISTS (SELECT 1 FROM catalog_home_release_sources WHERE key IN (SELECT key FROM pending_movies WHERE checked=1))`,
		pending + `DELETE FROM catalog_home_release_sources WHERE key IN (SELECT key FROM pending_movies WHERE checked=1)`,
		pending + `UPDATE availability_releases SET next_check=0 WHERE rating_key IN (SELECT key FROM pending_movies)`,
	}
}

// withoutPendingMovies keeps the keys of movies known to be out at home, or
// too old to wait for a date.
func withoutPendingMovies(ctx context.Context, tx *sql.Tx, d store.Dialect, keys []int64) ([]int64, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = key
	}
	in := "t.key IN (" + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + ")"
	rows, err := tx.QueryContext(ctx, pendingMoviesSQL(d, in)+"SELECT key FROM pending_movies", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := map[int64]bool{}
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		pending[key] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kept := keys[:0]
	for _, key := range keys {
		if !pending[key] {
			kept = append(kept, key)
		}
	}
	return kept, nil
}
