package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("catalog_person_profiles", 1, `CREATE TABLE catalog_person_profiles (
		person_tmdb BIGINT PRIMARY KEY, known_for TEXT NOT NULL, biography TEXT NOT NULL,
		birthday TEXT NOT NULL, fetched_at BIGINT NOT NULL
	);`)
}

func (c *Catalog) savePersonMetadata(ctx context.Context, personID int64, p *tmdb.Person) {
	if personID <= 0 || p == nil {
		return
	}
	ctx, release := withoutProviderBudget(ctx)
	defer release()
	_, err := c.db.ExecContext(ctx, `INSERT INTO catalog_person_profiles(person_tmdb,known_for,biography,birthday,fetched_at)
		VALUES(?,?,?,?,?) ON CONFLICT(person_tmdb) DO UPDATE SET known_for=excluded.known_for,
		biography=excluded.biography,birthday=excluded.birthday,fetched_at=excluded.fetched_at`,
		personID, strings.TrimSpace(p.KnownForDepartment), strings.TrimSpace(p.Biography),
		strings.TrimSpace(p.Birthday), c.now().Unix())
	if err != nil && ctx.Err() == nil {
		c.log.Debug("catalog: save person profile", "err", err)
	}
}

func (c *Catalog) invalidateChangedPeople(ctx context.Context, ids []int64) (refreshResult, error) {
	result := make(refreshResult, len(ids))
	for chunk := range store.Chunks(ids, 500) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_person_profiles SET fetched_at=0 WHERE person_tmdb IN (`+placeholders(len(args))+`) AND fetched_at<>0`, args...); err != nil {
			return result, err
		}
		for _, id := range chunk {
			result[id] = refreshProcessed
		}
	}
	return result, nil
}

// PersonMetadata returns cached provider profile metadata for a person and,
// unless prefetch is true, schedules a non-blocking background refresh when
// stale or absent. Reads never wait on the provider.
func (c *Catalog) PersonMetadata(ctx context.Context, personID int64, prefetch bool) core.PersonMetadata {
	if personID <= 0 {
		return core.PersonMetadata{}
	}
	var meta core.PersonMetadata
	var fetched int64
	err := c.db.QueryRowContext(ctx, `SELECT known_for,biography,birthday,fetched_at FROM catalog_person_profiles WHERE person_tmdb=?`,
		personID).Scan(&meta.KnownFor, &meta.Biography, &meta.Birthday, &fetched)
	if !prefetch && (errors.Is(err, sql.ErrNoRows) || err == nil && c.now().Sub(time.Unix(fetched, 0)) >= 30*24*time.Hour) {
		c.ensurePersonMetadata(ctx, personID)
	}
	return meta
}

func (c *Catalog) ensurePersonMetadata(ctx context.Context, personID int64) {
	client := c.tmdb()
	if personID <= 0 || !c.TMDBConfigured() {
		return
	}
	pd, ok := client.(personDetailsSource)
	if !ok {
		return
	}
	_ = c.hydrate(ctx, "person-meta:"+strconv.FormatInt(personID, 10), 0, func(hctx context.Context) error {
		bctx, cancel := context.WithTimeout(hctx, 3*time.Second)
		defer cancel()
		p, err := pd.PersonDetails(bctx, personID)
		if err == nil && p != nil {
			c.savePersonMetadata(hctx, personID, p)
		}
		return nil
	})
}
