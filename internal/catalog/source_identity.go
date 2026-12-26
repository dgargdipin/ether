package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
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

// These reserved providers identify the external ID itself across sources.
const (
	externalIMDb core.MetadataSourceID = "@imdb"
	externalTVDB core.MetadataSourceID = "@tvdb"
)

// CachedIMDbID reads the mirrored ID or a unique stored IMDb identity binding.
func (c *Catalog) CachedIMDbID(ctx context.Context, key core.RatingKey) string {
	key, err := c.ResolveTitleAlias(ctx, key)
	if err != nil || (key.Kind() != core.KindMovie && key.Kind() != core.KindShow) {
		return ""
	}
	if st, err := c.loadByKey(ctx, key); err == nil && st.t.IDs.IMDB != "" {
		return st.t.IDs.IMDB
	}
	rows, err := c.db.QueryContext(ctx, `SELECT provider_id FROM catalog_identity
 WHERE key=? AND kind=? AND provider=? LIMIT 2`, key, key.Kind(), externalIMDb)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var id string
	if !rows.Next() || rows.Scan(&id) != nil || rows.Next() || rows.Err() != nil {
		return ""
	}
	return id
}

func externalTitleRefs(typ core.MediaType, ids core.IDs) []core.ProviderRef {
	var refs []core.ProviderRef
	if strings.TrimSpace(ids.IMDB) != "" {
		refs = append(refs, core.ProviderRef{Source: externalIMDb, ID: strings.ToLower(strings.TrimSpace(ids.IMDB)), Type: typ})
	}
	if ids.TVDB > 0 {
		refs = append(refs, core.ProviderRef{Source: externalTVDB, ID: strconv.FormatInt(ids.TVDB, 10), Type: typ})
	}
	return refs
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
		key, err = c.ResolveTitleAlias(ctx, key)
		if err != nil {
			return 0, err
		}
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
	external := externalTitleRefs(ref.Type, ids)
	// Serialize overlapping sets of external IDs in a consistent order.
	// The unique provider mapping also arbitrates each reservation in SQL.
	for _, id := range external {
		if err := store.LockKey(ctx, store.DialectOf(c.db), tx, fmt.Sprintf("external-title:%d:%s:%s", kind, id.Source, id.ID)); err != nil {
			return 0, err
		}
	}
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
	now := c.now().Unix()
	for _, id := range external {
		mapped, err := sourceIdentity(ctx, tx, kind, id.Source, id.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if key == 0 {
			key = mapped
		}
	}
	if key != 0 {
		if err := store.LockKey(ctx, store.DialectOf(c.db), tx, "title-match:"+key.String()); err != nil {
			return 0, err
		}
		if _, _, err := lockTitleRow(ctx, tx, key, store.DialectOf(c.db) == store.Postgres); err != nil {
			return 0, err
		}
	}
	for _, id := range external {
		mapped, err := putSourceIdentity(ctx, tx, kind, id.Source, id.ID, key, now)
		if err != nil {
			return 0, err
		}
		if key == 0 {
			key = mapped
		}
	}
	key, err = putSourceIdentity(ctx, tx, kind, ref.Source, ref.ID, key, now)
	if err != nil {
		return 0, err
	}
	if key.Allocated() {
		key, err = sourceAliasKey(ctx, tx, key)
		if err != nil {
			return 0, err
		}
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

// ResolveTitleAlias resolves published aliases while retaining the old key
// in the durable allocation namespace.
func (c *Catalog) ResolveTitleAlias(ctx context.Context, key core.RatingKey) (core.RatingKey, error) {
	if !key.Allocated() {
		return key, nil
	}
	return sourceAliasKey(ctx, c.db, key)
}

// ResolveTitleAliasForWrite fences deferred watch writes against the binding
// move. SQLite already serializes the write transactions. On PostgreSQL both
// sides take the old key's advisory lock before reading or publishing an alias.
func (c *Catalog) ResolveTitleAliasForWrite(ctx context.Context, tx *sql.Tx, key core.RatingKey) (core.RatingKey, error) {
	for key.Allocated() {
		if err := lockSourceAlias(ctx, c.db, tx, key); err != nil {
			return 0, err
		}
		next, err := sourceAliasKey(ctx, tx, key)
		if err != nil || next == key {
			return next, err
		}
		key = next
	}
	return key, nil
}

// ResolveTitleAliasesForWrite holds the same alias locks as a single-key
// write. Publication locks affected legacy keys and flattens their redirects.
func (c *Catalog) ResolveTitleAliasesForWrite(ctx context.Context, tx *sql.Tx, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	var allocated, locks []int64
	pg := store.DialectOf(c.db) == store.Postgres
	for _, key := range keys {
		if key.Allocated() {
			allocated = append(allocated, int64(key))
			if pg {
				locks = append(locks, store.LockHash("catalog-source-alias:"+key.String()))
			}
		}
	}
	if len(allocated) == 0 {
		return nil, nil
	}
	// Acquire the locks in a separate statement so the subsequent reads
	// see any alias publication that committed while we were waiting.
	if pg {
		data, err := json.Marshal(locks)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(id) FROM (
SELECT DISTINCT CAST(value AS BIGINT) AS id FROM json_array_elements_text(CAST(? AS JSON)) ORDER BY id
) AS alias_locks`, string(data)); err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(allocated)
	if err != nil {
		return nil, err
	}
	source := `SELECT CAST(value AS BIGINT) FROM json_each(?)`
	if pg {
		source = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	}
	rows, err := tx.QueryContext(ctx, `SELECT old_key,canonical_key FROM catalog_identity_alias WHERE old_key IN (`+source+`)`, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.RatingKey]core.RatingKey)
	for rows.Next() {
		var old, canonical core.RatingKey
		if err := rows.Scan(&old, &canonical); err != nil {
			return nil, err
		}
		out[old] = canonical
	}
	return out, rows.Err()
}

func lockSourceAlias(ctx context.Context, db *sql.DB, tx *sql.Tx, key core.RatingKey) error {
	return store.LockKey(ctx, store.DialectOf(db), tx, "catalog-source-alias:"+key.String())
}

func sourceAliasKey(ctx context.Context, db identityDB, key core.RatingKey) (core.RatingKey, error) {
	var canonical core.RatingKey
	err := db.QueryRowContext(ctx, `SELECT canonical_key FROM catalog_identity_alias WHERE old_key=?`, key).Scan(&canonical)
	if errors.Is(err, sql.ErrNoRows) {
		return key, nil
	}
	return canonical, err
}

// ResolveTitleAliases resolves a page of client-held keys without per-item reads.
func (c *Catalog) ResolveTitleAliases(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	var allocated []core.RatingKey
	for _, key := range keys {
		if key.Allocated() {
			allocated = append(allocated, key)
		}
	}
	if len(allocated) == 0 {
		return nil, nil
	}
	member, args := c.keyMembership("old_key", false, allocated)
	query := "SELECT old_key,canonical_key FROM catalog_identity_alias WHERE " + member
	if len(allocated) > inlineKeyLimit && store.DialectOf(c.db) == store.Postgres {
		query = "SELECT a.old_key,a.canonical_key FROM " + pgKeySource + `
			CROSS JOIN LATERAL (SELECT old_key,canonical_key FROM catalog_identity_alias WHERE old_key=keys.key OFFSET 0) a`
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var redirects map[core.RatingKey]core.RatingKey
	for rows.Next() {
		var old, canonical core.RatingKey
		if err := rows.Scan(&old, &canonical); err != nil {
			return nil, err
		}
		if redirects == nil {
			redirects = make(map[core.RatingKey]core.RatingKey)
		}
		redirects[old] = canonical
	}
	return redirects, rows.Err()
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
	if _, _, err := lockTitleRow(ctx, tx, candidate, store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	if _, _, err := lockTitleRow(ctx, tx, oldKey, store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	ids, match, err := titleIdentityAt(ctx, tx, candidate, t.Type, t.IDs)
	if err != nil || !match.compatible() {
		return err
	}
	if !matchIdentity(old.IDs, mergeSourceIDs(t.IDs, ids)).compatible() {
		return core.ErrMetadataIdentity
	}
	after, err := c.linkSourceAlias(ctx, tx, &old, &row.t, ranges)
	if err != nil {
		return err
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return err
	}
	t.Key, t.IDs = candidate, mergeSourceIDs(t.IDs, ids)
	c.noteSearchWrites(ctx, []core.Title{old, row.t})
	if after != nil {
		after()
	}
	return nil
}

// linkSourceAlias publishes the redirect and moves existing bindings in the
// same transaction. The alias row also arbitrates concurrent reconciliation.
func (c *Catalog) linkSourceAlias(ctx context.Context, tx *sql.Tx, old, next *core.Title, ranges []core.TitleKeyRange) (func(), error) {
	for _, r := range ranges {
		key := core.RatingKey(r.First)
		if r.First == r.Last && key.Allocated() {
			if err := lockSourceAlias(ctx, c.db, tx, key); err != nil {
				return nil, err
			}
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES (?,?) ON CONFLICT(old_key) DO NOTHING`, old.Key, next.Key)
	if err != nil {
		return nil, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		var canonical core.RatingKey
		if err := tx.QueryRowContext(ctx, `SELECT canonical_key FROM catalog_identity_alias WHERE old_key=?`, old.Key).Scan(&canonical); err != nil {
			return nil, err
		}
		if canonical != next.Key {
			return nil, core.ErrMetadataIdentity
		}
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_identity_alias SET canonical_key=? WHERE canonical_key=?`, next.Key, old.Key); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_identity SET key=? WHERE key=?`, next.Key, old.Key); err != nil {
		return nil, err
	}
	ids := mergeSourceIDs(next.IDs, old.IDs)
	if ids != next.IDs {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET imdb=?,tvdb=? WHERE key=?`, ids.IMDB, ids.TVDB, next.Key); err != nil {
			return nil, err
		}
		next.IDs = ids
	}
	// Names previously searchable under the allocated key now find its
	// canonical title, including names supplied by only one provider.
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_alt_titles(key,title)
		SELECT CAST(? AS BIGINT),name FROM (
			SELECT title AS name FROM catalog_alt_titles WHERE key=?
			UNION SELECT title FROM catalog_titles WHERE key=?
			UNION SELECT english_title FROM catalog_titles WHERE key=?
			UNION SELECT original_title FROM catalog_titles WHERE key=?
		) names WHERE name<>'' ON CONFLICT DO NOTHING`, next.Key, old.Key, old.Key, old.Key, old.Key); err != nil {
		return nil, err
	}
	if store.DialectOf(c.db) == store.SQLite {
		if err := shortLiteralAlt.indexKeys(ctx, tx, int64(next.Key)); err != nil {
			return nil, err
		}
	}
	if old.Type == core.TypeShow {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_allocated_child SET show_key=?,parent_key=CASE WHEN parent_key=? THEN ? ELSE parent_key END WHERE show_key=?`, next.Key, old.Key, next.Key, old.Key); err != nil {
			return nil, err
		}
		for _, r := range ranges[1:] {
			if r.First == r.Last && core.RatingKey(r.First).Allocated() {
				if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES (?,?) ON CONFLICT(old_key) DO NOTHING`, r.First, r.First+r.Delta); err != nil {
					return nil, err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE catalog_identity_alias SET canonical_key=? WHERE canonical_key=?`, r.First+r.Delta, r.First); err != nil {
					return nil, err
				}
			}
		}
	}
	var after func()
	if rekey := c.sourceIdentityRekey.Load(); rekey != nil {
		after, err = (*rekey)(ctx, tx, old, next, ranges)
		if err != nil {
			return nil, err
		}
	} else if err := RekeyTitle(ctx, tx, ranges, next.Key); err != nil {
		return nil, err
	}
	if err := reconcileTitleLocks(ctx, tx, old.Key, next.Key, old.Type, store.DialectOf(c.db) == store.Postgres); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET browsable=0 WHERE key=? AND browsable<>0`, old.Key)
	return after, err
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
	var aliasLocks sourceAliasLocks
	return c.retryCatalogWrite(ctx, func(ctx context.Context) error {
		candidate := *t
		if err := c.tryStoreSourceDetails(ctx, &candidate, source, replace, &aliasLocks); err != nil {
			return err
		}
		*t = candidate
		return nil
	})
}

func (c *Catalog) tryStoreSourceDetails(ctx context.Context, t *core.Title, source core.MetadataSourceID, replace bool, aliasLocks *sourceAliasLocks) error {
	now := c.now().Unix()
	dialect := store.DialectOf(c.db)
	var opts *sql.TxOptions
	if dialect == store.Postgres && len(*aliasLocks) > 0 {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	tx, err := c.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, dialect, tx, "title-match:"+t.Key.String()); err != nil {
		return err
	}
	if dialect == store.Postgres && (t.Key.Allocated() || len(*aliasLocks) > 0) {
		original := t.Key
		key, err := sourceAliasKey(ctx, tx, original)
		if err != nil {
			return err
		}
		keys := aliasLocks.appendKeys([]int64{int64(original), int64(key)})
		if _, err := store.LockCatalogueTitles(ctx, tx, keys, nil, nil); err != nil {
			return err
		}
		if original.Allocated() {
			// Lock the alias row after the title rows. An alias changed since
			// a repeatable-read snapshot causes a serialization retry here.
			var current core.RatingKey
			err := tx.QueryRowContext(ctx, `SELECT canonical_key FROM catalog_identity_alias WHERE old_key=? FOR UPDATE`, original).Scan(&current)
			if errors.Is(err, sql.ErrNoRows) {
				current = original
			} else if err != nil {
				return err
			}
			if current != key {
				return errAliasLockScopeChanged
			}
		}
		t.Key = key
	} else {
		if _, _, err := lockTitleRow(ctx, tx, t.Key, dialect == store.Postgres); err != nil {
			return err
		}
		if t.Key.Allocated() {
			key, err := sourceAliasKey(ctx, tx, t.Key)
			if err != nil {
				return err
			}
			t.Key = key
		}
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
	if err := upsertOne(ctx, tx, *t, upsertOpts{browsable: t.IsReleased(c.now()), detail: true, replaceMetadata: replace, preserveCounts: preserveCounts, postgres: dialect == store.Postgres}, now); err != nil {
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
	aliases, err := c.reconcilePackedWrites(ctx, tx, packedWriteKeys([]core.Title{*t}), aliasLocks)
	if err != nil {
		return err
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return err
	}
	c.publishSourceAliases(ctx, aliases, []core.Title{*t})
	return nil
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
