package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 80, `
CREATE TABLE catalog_identity (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 kind INTEGER NOT NULL,
 provider TEXT NOT NULL,
 provider_id TEXT NOT NULL,
 key INTEGER NOT NULL,
 created INTEGER NOT NULL,
 UNIQUE(kind,provider,provider_id)
);
CREATE INDEX catalog_identity_key ON catalog_identity(key,seq);
`)
}

func init() {
	store.Register("catalog", 82, `
CREATE TABLE catalog_identity_alias (
 old_key INTEGER PRIMARY KEY,
 canonical_key INTEGER NOT NULL
);
CREATE TABLE catalog_title_detail_source (
 key INTEGER PRIMARY KEY,
 provider TEXT NOT NULL,
 fetched_at INTEGER NOT NULL
);`)
}

type sourceIdentityRekey func(context.Context, *sql.Tx, *core.Title, *core.Title, []core.TitleKeyRange) (func(), error)

func (c *Catalog) SetSourceIdentityRekey(rekey func(context.Context, *sql.Tx, *core.Title, *core.Title, []core.TitleKeyRange) (func(), error)) {
	if rekey == nil {
		c.sourceIdentityRekey.Store(nil)
		return
	}
	fn := sourceIdentityRekey(rekey)
	c.sourceIdentityRekey.Store(&fn)
}

func (c *Catalog) MetadataSources() *core.MetadataSources { return c.metadataSources }

type identityDB interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func sourceIdentity(ctx context.Context, db identityDB, kind core.KeyKind, source core.MetadataSourceID, id string) (core.RatingKey, error) {
	var key core.RatingKey
	err := db.QueryRowContext(ctx, `SELECT key FROM catalog_identity WHERE kind=? AND provider=? AND provider_id=?`, kind, source, id).Scan(&key)
	return key, err
}

// putSourceIdentity must run in a write transaction. The unique remote reference
// serializes concurrent allocation, and every committed row has a stable key.
func putSourceIdentity(ctx context.Context, tx *sql.Tx, kind core.KeyKind, source core.MetadataSourceID, id string, preferred core.RatingKey, now int64) (core.RatingKey, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `INSERT INTO catalog_identity(kind,provider,provider_id,key,created) VALUES (?,?,?,?,?)
 ON CONFLICT(kind,provider,provider_id) DO NOTHING RETURNING seq`, kind, source, id, preferred, now).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return sourceIdentity(ctx, tx, kind, source, id)
	}
	if err != nil {
		return 0, err
	}
	if preferred != 0 {
		return preferred, nil
	}
	key, ok := core.AllocatedKey(kind, seq)
	if !ok {
		return 0, fmt.Errorf("catalog: allocated rating key range exhausted for kind %d", kind)
	}
	_, err = tx.ExecContext(ctx, `UPDATE catalog_identity SET key=? WHERE seq=?`, key, seq)
	return key, err
}

// AllocateIdentity reserves a stable key for a provider item.
func (c *Catalog) AllocateIdentity(ctx context.Context, kind core.KeyKind, source core.MetadataSourceID, id string) (core.RatingKey, error) {
	if source == "" || strings.TrimSpace(id) == "" || kind < core.KindMovie || kind > core.KindEpisode {
		return 0, core.ErrNotFound
	}
	key, err := sourceIdentity(ctx, c.db, kind, source, id)
	if !errors.Is(err, sql.ErrNoRows) {
		return key, err
	}
	return c.saveSourceIdentity(ctx, kind, source, id, 0)
}

func (c *Catalog) saveSourceIdentity(ctx context.Context, kind core.KeyKind, source core.MetadataSourceID, id string, preferred core.RatingKey) (core.RatingKey, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	key, err := putSourceIdentity(ctx, tx, kind, source, id, preferred, c.now().Unix())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return key, nil
}

func sourceTitleKind(typ core.MediaType) core.KeyKind {
	switch typ {
	case core.TypeMovie:
		return core.KindMovie
	case core.TypeShow:
		return core.KindShow
	}
	return 0
}

type identityMatch uint8

const (
	identityExact identityMatch = iota
	identityPartial
	identityConflicting
	identityAmbiguous
)

// matchIdentity compares a record with the IDs supplied by the caller.
// Missing IDs can be filled in, while disagreement on any known ID blocks a link.
func matchIdentity(stored, supplied core.IDs) identityMatch {
	if (stored.TMDB != 0 && supplied.TMDB != 0 && stored.TMDB != supplied.TMDB) ||
		(stored.TVDB != 0 && supplied.TVDB != 0 && stored.TVDB != supplied.TVDB) ||
		(stored.IMDB != "" && supplied.IMDB != "" && stored.IMDB != supplied.IMDB) {
		return identityConflicting
	}
	if (supplied.TMDB != 0 && stored.TMDB == 0) || (supplied.TVDB != 0 && stored.TVDB == 0) ||
		(supplied.IMDB != "" && stored.IMDB == "") {
		return identityPartial
	}
	return identityExact
}

func (m identityMatch) compatible() bool { return m == identityExact || m == identityPartial }

func packedTitleKey(typ core.MediaType, id int64) core.RatingKey {
	if typ == core.TypeShow {
		return core.ShowKey(id)
	}
	return core.MovieKey(id)
}

// titleIdentityAt includes the TMDB ID encoded in a packed key even if an
// older row never stored it. A row that disagrees with its key is unsafe to link.
func titleIdentityAt(ctx context.Context, db identityDB, key core.RatingKey, typ core.MediaType, ids core.IDs) (core.IDs, identityMatch, error) {
	var stored core.IDs
	var storedType core.MediaType
	err := db.QueryRowContext(ctx, `SELECT type,tmdb_id,tvdb,imdb FROM catalog_titles WHERE key=?`, key).Scan(&storedType, &stored.TMDB, &stored.TVDB, &stored.IMDB)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return stored, identityConflicting, err
	}
	if (err == nil && storedType != typ) || key.Kind() != sourceTitleKind(typ) {
		return stored, identityConflicting, nil
	}
	if !key.Allocated() {
		if stored.TMDB != 0 && stored.TMDB != key.TMDB() {
			return stored, identityConflicting, nil
		}
		stored.TMDB = key.TMDB()
	}
	return stored, matchIdentity(stored, ids), err
}

type identityQueryDB interface {
	identityDB
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Each lookup is indexed and stops once it can distinguish unique from ambiguous.
func findTitleIdentity(ctx context.Context, db identityQueryDB, typ core.MediaType, ids core.IDs, exclude core.RatingKey) (core.RatingKey, identityMatch, error) {
	var key core.RatingKey
	result := identityPartial
	for _, external := range []struct {
		column  string
		value   any
		present bool
	}{
		{"tmdb_id", ids.TMDB, ids.TMDB > 0}, {"tvdb", ids.TVDB, ids.TVDB > 0}, {"imdb", ids.IMDB, ids.IMDB != ""},
	} {
		if !external.present {
			continue
		}
		rows, err := db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE `+external.column+`=? AND type=? AND manual_type='' AND key<>?
 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias WHERE old_key=catalog_titles.key) LIMIT 2`, external.value, typ, exclude)
		if err != nil {
			return 0, identityPartial, err
		}
		var candidate core.RatingKey
		for rows.Next() {
			if candidate != 0 {
				rows.Close()
				return 0, identityAmbiguous, nil
			}
			if err := rows.Scan(&candidate); err != nil {
				rows.Close()
				return 0, identityPartial, err
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return 0, identityPartial, err
		}
		if candidate == 0 {
			continue
		}
		if key != 0 && candidate != key {
			return 0, identityAmbiguous, nil
		}
		_, result, err = titleIdentityAt(ctx, db, candidate, typ, ids)
		if err != nil || !result.compatible() {
			return 0, result, err
		}
		key = candidate
	}
	return key, result, nil
}

func sourceReferenceIDs(ref core.ProviderRef, ids core.IDs) (core.IDs, error) {
	switch ref.Source {
	case core.MetadataTMDB:
		id, err := tmdbRefID(ref)
		if err != nil {
			return ids, err
		}
		if ids.TMDB != 0 && ids.TMDB != id {
			return ids, core.ErrMetadataIdentity
		}
		ids.TMDB = id
	case core.MetadataTVDB:
		id, _ := strconv.ParseInt(ref.ID, 10, 64)
		if id > 0 {
			if ids.TVDB != 0 && ids.TVDB != id {
				return ids, core.ErrMetadataIdentity
			}
			ids.TVDB = id
		}
	}
	return ids, nil
}

func (c *Catalog) sourceTitleKey(ctx context.Context, ref core.ProviderRef, ids core.IDs) (core.RatingKey, error) {
	kind := sourceTitleKind(ref.Type)
	if kind == 0 || ref.Source == "" || strings.TrimSpace(ref.ID) == "" {
		return 0, core.ErrNotFound
	}
	var err error
	ids, err = sourceReferenceIDs(ref, ids)
	if err != nil {
		return 0, err
	}
	var canonical core.RatingKey
	if ids.TMDB > 0 {
		canonical = packedTitleKey(ref.Type, ids.TMDB)
		if canonical.Kind() != kind || canonical.TMDB() != ids.TMDB {
			return 0, core.ErrMetadataIdentity
		}
	}
	key, err := sourceIdentity(ctx, c.db, kind, ref.Source, ref.ID)
	if err == nil {
		_, match, err := titleIdentityAt(ctx, c.db, key, ref.Type, ids)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if !match.compatible() {
			return 0, core.ErrMetadataIdentity
		}
		return key, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if ref.Source == core.MetadataTMDB && ids.TVDB == 0 && ids.IMDB == "" {
		return canonical, nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	key = 0
	if canonical != 0 {
		_, match, err := titleIdentityAt(ctx, tx, canonical, ref.Type, ids)
		switch {
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return 0, err
		case !match.compatible():
			if ref.Source == core.MetadataTMDB {
				return 0, core.ErrMetadataIdentity
			}
			canonical = 0
		case err == nil:
			key = canonical
		}
	}
	if key == 0 {
		key, _, err = findTitleIdentity(ctx, tx, ref.Type, ids, 0)
		if err != nil {
			return 0, err
		}
	}
	if key == 0 {
		key = canonical
	}
	if key != 0 {
		if err := store.LockKey(ctx, store.DialectOf(c.db), tx, "title-match:"+key.String()); err != nil {
			return 0, err
		}
		if _, _, err := lockTitleRow(ctx, tx, key, store.DialectOf(c.db) == store.Postgres); err != nil {
			return 0, err
		}
	}
	key, err = putSourceIdentity(ctx, tx, kind, ref.Source, ref.ID, key, c.now().Unix())
	if err != nil {
		return 0, err
	}
	_, match, err := titleIdentityAt(ctx, tx, key, ref.Type, ids)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if !match.compatible() {
		return 0, core.ErrMetadataIdentity
	}
	return key, tx.Commit()
}

// canonicalSourceKey resolves published aliases while retaining the old key
// in the durable allocation namespace.
func (c *Catalog) canonicalSourceKey(ctx context.Context, key core.RatingKey) (core.RatingKey, error) {
	if !key.Allocated() {
		return key, nil
	}
	var canonical core.RatingKey
	err := c.db.QueryRowContext(ctx, `SELECT canonical_key FROM catalog_identity_alias WHERE old_key=?`, key).Scan(&canonical)
	if errors.Is(err, sql.ErrNoRows) {
		return key, nil
	}
	return canonical, err
}

// PreviousTitleKeys returns the published keys replaced by a canonical title.
func (c *Catalog) PreviousTitleKeys(ctx context.Context, canonical core.RatingKey) ([]core.RatingKey, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT old_key FROM catalog_identity_alias WHERE canonical_key=? ORDER BY old_key`, canonical)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (c *Catalog) reconcileTitleIdentity(ctx context.Context, t *core.Title) error {
	oldKey := t.Key
	if !oldKey.Allocated() {
		return nil
	}
	var candidate core.RatingKey
	if t.IDs.TMDB > 0 {
		candidate = packedTitleKey(t.Type, t.IDs.TMDB)
	} else {
		var match identityMatch
		var err error
		candidate, match, err = findTitleIdentity(ctx, c.db, t.Type, t.IDs, oldKey)
		if err != nil {
			return err
		}
		if !match.compatible() {
			return nil
		}
	}
	if candidate == 0 || candidate.Allocated() {
		return nil
	}
	row, err := c.loadByKey(ctx, candidate)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, match, err := titleIdentityAt(ctx, c.db, candidate, t.Type, t.IDs); err != nil || !match.compatible() {
		return err
	}

	rekey := c.sourceIdentityRekey.Load()
	if rekey == nil {
		return fmt.Errorf("catalog: source identity rematch service unavailable")
	}
	old := *t
	ranges := []core.TitleKeyRange{{First: int64(oldKey), Last: int64(oldKey), Delta: int64(candidate - oldKey)}}
	if prior, err := c.loadByKey(ctx, oldKey); err == nil {
		old = prior.t
		ranges, err = c.EpisodeMatchRanges(ctx, oldKey, candidate)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		return err
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range []core.RatingKey{min(oldKey, candidate), max(oldKey, candidate)} {
		if err := store.LockKey(ctx, store.DialectOf(c.db), tx, "title-match:"+key.String()); err != nil {
			return err
		}
	}
	ids, match, err := titleIdentityAt(ctx, tx, candidate, t.Type, t.IDs)
	if err != nil || !match.compatible() {
		return err
	}
	if !matchIdentity(old.IDs, mergeSourceIDs(t.IDs, ids)).compatible() {
		return core.ErrMetadataIdentity
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES (?,?) ON CONFLICT(old_key) DO NOTHING`, oldKey, candidate)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var canonical core.RatingKey
		if err := tx.QueryRowContext(ctx, `SELECT canonical_key FROM catalog_identity_alias WHERE old_key=?`, oldKey).Scan(&canonical); err != nil {
			return err
		}
		if canonical != candidate {
			return core.ErrMetadataIdentity
		}
		t.Key, t.IDs = canonical, mergeSourceIDs(t.IDs, ids)
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_identity SET key=? WHERE key=?`, candidate, oldKey); err != nil {
		return err
	}
	if t.Type == core.TypeShow {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_allocated_child SET show_key=?,parent_key=CASE WHEN parent_key=? THEN ? ELSE parent_key END WHERE show_key=?`, candidate, oldKey, candidate, oldKey); err != nil {
			return err
		}
	}

	after, err := (*rekey)(ctx, tx, &old, &row.t, ranges)
	if err != nil {
		return err
	}
	if err := reconcileTitleLocks(ctx, tx, oldKey, candidate, t.Type, store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET browsable=0 WHERE key=?`, oldKey); err != nil {
		return err
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return err
	}
	t.Key, t.IDs = candidate, mergeSourceIDs(t.IDs, ids)
	if after != nil {
		after()
	}
	return nil
}

// SourceSummary assigns the identity of a hit without fetching or persisting title details.
func (c *Catalog) SourceSummary(ctx context.Context, hit core.MetadataHit) (core.Title, error) {
	if hit.Adult {
		return core.Title{}, core.ErrNotFound
	}
	key, err := c.sourceTitleKey(ctx, hit.Ref, hit.IDs)
	if err != nil {
		return core.Title{}, err
	}
	return core.Title{Key: key, Type: hit.Ref.Type, IDs: hit.IDs, Title: hit.Title, Summary: hit.Summary,
		PosterPath: hit.PosterPath, Year: hit.Year, Released: hit.Released, SortTitle: sortTitle(hit.Title)}, nil
}

// MaterializeSourceTitle fetches details for an explicitly opened provider reference.
func (c *Catalog) MaterializeSourceTitle(ctx context.Context, ref core.ProviderRef) (*core.Title, error) {
	source := c.metadataSources.Get(ref.Source)
	if source == nil || !source.Configured() {
		return nil, core.ErrUnsupported
	}
	t, err := source.Lookup(ctx, ref)
	if err != nil {
		return nil, err
	}
	if t == nil || t.Adult || t.Type != ref.Type {
		return nil, core.ErrNotFound
	}
	t.IDs, err = sourceReferenceIDs(ref, t.IDs)
	if err != nil {
		return nil, err
	}
	key, err := c.sourceTitleKey(ctx, ref, t.IDs)
	if err != nil {
		return nil, err
	}
	t.Key = key
	if err := c.reconcileTitleIdentity(ctx, t); err != nil {
		return nil, err
	}
	if err := c.storeSourceDetails(ctx, t, ref.Source, false); err != nil {
		return nil, err
	}

	return c.storedTitle(ctx, t.Key)
}

func (c *Catalog) storeSourceDetails(ctx context.Context, t *core.Title, source core.MetadataSourceID, replace bool) error {
	now := c.now().Unix()
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(c.db), tx, "title-match:"+t.Key.String()); err != nil {
		return err
	}
	if _, _, err := lockTitleRow(ctx, tx, t.Key, store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	ids, match, err := titleIdentityAt(ctx, tx, t.Key, t.Type, t.IDs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !match.compatible() {
		return core.ErrMetadataIdentity
	}
	t.IDs = mergeSourceIDs(t.IDs, ids)
	preserveCounts := replace && source != core.MetadataTMDB && t.ChildCount == 0 && t.LeafCount == 0
	if err := upsertOne(ctx, tx, *t, upsertOpts{browsable: t.IsReleased(c.now()), detail: true, replaceMetadata: replace, preserveCounts: preserveCounts, postgres: store.DialectOf(c.db) == store.Postgres}, now); err != nil {
		return err
	}
	if t.Key.Allocated() && t.IDs.TMDB > 0 {
		canonical := packedTitleKey(t.Type, t.IDs.TMDB)
		_, match, err := titleIdentityAt(ctx, tx, canonical, t.Type, t.IDs)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) && match.compatible() {
			if _, err := putSourceIdentity(ctx, tx, t.Key.Kind(), core.MetadataTMDB, strconv.FormatInt(t.IDs.TMDB, 10), t.Key, now); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_title_detail_source(key,provider,fetched_at) VALUES (?,?,?)
 ON CONFLICT(key) DO UPDATE SET provider=excluded.provider,fetched_at=excluded.fetched_at`, t.Key, source, now)
	if err != nil {
		return err
	}
	return c.commitOrderWrite(tx)
}

func mergeSourceIDs(ids, more core.IDs) core.IDs {
	if ids.TMDB == 0 {
		ids.TMDB = more.TMDB
	}
	if ids.TVDB == 0 {
		ids.TVDB = more.TVDB
	}
	if ids.IMDB == "" {
		ids.IMDB = more.IMDB
	}
	return ids
}

func (c *Catalog) openSourceTitle(ctx context.Context, key core.RatingKey, typ core.MediaType) (*core.Title, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT provider,provider_id FROM catalog_identity WHERE key=? ORDER BY seq`, key)
	if err != nil {
		return nil, err
	}
	var refs []core.ProviderRef
	for rows.Next() {
		ref := core.ProviderRef{Type: typ}
		if err := rows.Scan(&ref.Source, &ref.ID); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, ref)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if source := c.metadataSources.Get(ref.Source); source != nil && source.Configured() {
			if noReadWait(ctx) {
				wait := WithReadWaitBudget(ctx, hydrateWait)
				loaded, err := c.hydrateValue(wait, "source-open:"+key.String(), hydrateWait, func(bg context.Context) (any, error) {
					return c.MaterializeSourceTitle(bg, ref)
				})
				if err != nil {
					return nil, err
				}
				copy := cloneTitle(*loaded.(*core.Title))
				return &copy, nil
			}
			return c.MaterializeSourceTitle(ctx, ref)
		}
	}
	return nil, core.ErrNotFound
}
