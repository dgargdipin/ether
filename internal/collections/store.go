package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	libraryfilter.RegisterMediaTypeMigration("collections", 9, "collections_specs", "spec_json", "id")
	// Profile membership checks seek one title within a collection, independent of its size.
	store.Register("collections", 8, `CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared);`)

	store.Register("collections", 2, `
CREATE TABLE collections_specs (
  id INTEGER PRIMARY KEY,
  slug TEXT NOT NULL DEFAULT '',
  builtin INTEGER NOT NULL DEFAULT 0,
  owner_user_id INTEGER NOT NULL DEFAULT 0,
  spec_json TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0,
  last_built_at INTEGER NOT NULL DEFAULT 0,
  item_count INTEGER NOT NULL DEFAULT 0,
  warnings_json TEXT NOT NULL DEFAULT '[]',
  build_hash TEXT NOT NULL DEFAULT '',
  changed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX collections_specs_slug ON collections_specs(slug);
CREATE TABLE collections_members (
  spec_id INTEGER NOT NULL,
  pos INTEGER NOT NULL,
  key INTEGER NOT NULL,
  PRIMARY KEY (spec_id, pos)
);
CREATE TABLE collections_names (
  kind TEXT NOT NULL,
  query TEXT NOT NULL,
  id INTEGER NOT NULL DEFAULT 0,
  name TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (kind, query)
);
CREATE TABLE collections_external (
  source TEXT NOT NULL,
  ext TEXT NOT NULL,
  key INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (source, ext)
);
CREATE TABLE collections_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL DEFAULT '');
`)
	// shared=0 marks a member of a match-"any" collection that met none of
	// the shared rules: it is shown only to viewers a per-user rule admits.
	store.Register("collections", 3, `ALTER TABLE collections_members ADD COLUMN shared INTEGER NOT NULL DEFAULT 1;`)
	// Builds stored before v3 mark every member shared; rebuild them all so
	// match-"any" collections with per-viewer rules serve correctly.
	store.Register("collections", 4, `UPDATE collections_specs SET build_hash='';`)
	// Version 5 formerly created collections_defaults.
	store.Register("collections", 5, "SELECT 1;")
	store.Register("collections", 29, `
DROP TABLE IF EXISTS collections_defaults;
DROP TABLE IF EXISTS collections_legacy_plugin_sections;
`)
	store.Register("collections", 6, `CREATE TABLE collections_air_dates (show_key INTEGER PRIMARY KEY, episode_ts INTEGER NOT NULL, premiere_ts INTEGER NOT NULL, fetched_at INTEGER NOT NULL, attempted_at INTEGER NOT NULL, failed INTEGER NOT NULL);`)
	store.Register("collections", 7, repairNanoStampsSQL)
	store.RegisterDialect("collections", 12, store.SQLite, `CREATE INDEX collections_card_name ON collections_specs
		(json_extract(spec_json, '$.name') COLLATE NOCASE, id) WHERE enabled=1 AND owner_user_id=0;`)
	store.RegisterDialect("collections", 12, store.Postgres, `CREATE INDEX collections_card_name ON collections_specs
		(LOWER(spec_json::jsonb->>'name') COLLATE "C", id) WHERE enabled=1 AND owner_user_id=0;`)
}

// repairNanoStampsSQL converts stamps written in nanoseconds back to
// seconds. Migration imports stamped collections_specs in nanoseconds; read
// as seconds those land past year 9999, which JSON cannot encode, so the
// console's collection list failed (GitHub #180). 253402300799 is
// maxUnixStamp.
const repairNanoStampsSQL = `UPDATE collections_specs SET
  created_at = CASE WHEN created_at > 253402300799 THEN created_at / 1000000000 ELSE created_at END,
  updated_at = CASE WHEN updated_at > 253402300799 THEN updated_at / 1000000000 ELSE updated_at END,
  last_built_at = CASE WHEN last_built_at > 253402300799 THEN last_built_at / 1000000000 ELSE last_built_at END,
  changed_at = CASE WHEN changed_at > 253402300799 THEN changed_at / 1000000000 ELSE changed_at END;`

// builtinBase keeps shipped collections' ids far above owner ids.
const builtinBase int64 = 900_000

// specRow is one persisted collection.
type specRow struct {
	id        int64
	slug      string
	builtin   bool
	owner     int64
	spec      core.CollectionSpec
	rawSpec   string
	createdAt time.Time
	updatedAt time.Time
	lastBuilt time.Time
	itemCount int
	warnings  []string
	buildHash string
	changedAt time.Time // last build whose members differed from the one before
}

func (r *specRow) key() core.RatingKey { return core.SmartKey(r.id) }

// stamp is when what Plex shows last changed: an edit, or a build with
// different members. Rebuilding an unchanged collection keeps the stamp,
// so clients keep their cached artwork.
func (r *specRow) stamp() time.Time {
	if r.updatedAt.After(r.changedAt) {
		return r.updatedAt
	}
	return r.changedAt
}

// publicID is the id clients use: the slug for built-ins, the number otherwise.
func (r *specRow) publicID() string {
	if r.slug != "" {
		return r.slug
	}
	return strconv.FormatInt(r.id, 10)
}

// view is the spec as the API returns it, with server-maintained fields.
func (r *specRow) view() core.CollectionSpec {
	s := cloneSpec(r.spec)
	s.ID = r.publicID()
	s.BuiltIn = r.builtin
	s.OwnerUserID = r.owner
	s.RatingKey = r.key().String()
	s.ItemCount = r.itemCount
	s.Warnings = append([]string(nil), r.warnings...)
	if !r.updatedAt.IsZero() {
		t := r.updatedAt.UTC()
		s.UpdatedAt = &t
	}
	if !r.lastBuilt.IsZero() {
		t := r.lastBuilt.UTC()
		s.LastBuiltAt = &t
	} else {
		s.LastBuiltAt = nil
	}
	return s
}

const specCols = `id,slug,builtin,owner_user_id,spec_json,created_at,updated_at,last_built_at,item_count,warnings_json,build_hash,changed_at`

func scanSpecRow(sc interface{ Scan(...any) error }, extra ...any) (*specRow, error) {
	var r specRow
	var builtin int
	var specJSON, warnJSON string
	var created, updated, built, changed int64
	dest := []any{&r.id, &r.slug, &builtin, &r.owner, &specJSON, &created, &updated, &built,
		&r.itemCount, &warnJSON, &r.buildHash, &changed}
	if err := sc.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(specJSON), &r.spec); err != nil {
		return &r, fmt.Errorf("collections: spec %d: %w", r.id, err)
	}
	r.rawSpec = specJSON
	r.builtin = builtin != 0
	r.createdAt = unixStamp(created)
	r.updatedAt = unixStamp(updated)
	r.lastBuilt = unixStamp(built)
	r.changedAt = unixStamp(changed)
	_ = json.Unmarshal([]byte(warnJSON), &r.warnings)
	r.warnings = normalizeStoredSpec(&r.spec, r.warnings)
	return &r, nil
}

// normalizeStoredSpec is shared by readers and the browse projection.
func normalizeStoredSpec(spec *core.CollectionSpec, warnings []string) []string {
	Normalize(spec)
	spec.Rules, warnings = sanitizeStoredRules(spec.Rules, warnings)
	spec.Exclude, warnings = sanitizeStoredRules(spec.Exclude, warnings)
	return warnings
}

// maxUnixStamp is 9999-12-31T23:59:59Z, the last second JSON can encode.
const maxUnixStamp = 253402300799

// unixStamp reads a stored unix-seconds column. Zero (never) and values no
// clock could have written read as the zero time, so one damaged stamp can
// never make a collection unencodable.
func unixStamp(v int64) time.Time {
	if v <= 0 || v > maxUnixStamp {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// sanitizeStoredRules drops stored rules whose JSON value is damaged or cannot
// be compiled, appending a warning instead of failing collection builds.
func sanitizeStoredRules(rules []core.CollectionRule, warnings []string) ([]core.CollectionRule, []string) {
	if len(rules) == 0 {
		return rules, warnings
	}
	out := make([]core.CollectionRule, 0, len(rules))
	for _, r := range rules {
		if (len(r.Value) > 0 && !json.Valid(r.Value)) || func() bool { _, err := compileRule(r); return err != nil }() {
			msg := fmt.Sprintf("Rule %q has a damaged value and was skipped. Edit the collection to set it again.", r.Field)
			has := false
			for _, w := range warnings {
				if w == msg {
					has = true
					break
				}
			}
			if !has {
				warnings = append(warnings, msg)
			}
			continue
		}
		out = append(out, r)
	}
	return out, warnings
}

func (s *Service) loadRows(ctx context.Context) ([]*specRow, error) {
	rows, err := reqmemo.Do(ctx, fmt.Sprintf("collections-rows:%p", s), func() ([]*specRow, error) { return s.readRows(ctx) })
	// List sorts its result; keep the memoized order private.
	return append([]*specRow(nil), rows...), err
}

func (s *Service) forgetRowMemo(ctx context.Context) {
	reqmemo.Forget(ctx, fmt.Sprintf("ether-row-specs:%p", s))
	reqmemo.Forget(ctx, fmt.Sprintf("collections-rows:%p", s))
	reqmemo.ForgetPrefix(ctx, fmt.Sprintf("collections-name-candidates:%p:", s))
	reqmemo.ForgetPrefix(ctx, fmt.Sprintf("collections-lastchance:%p:", s))
}

// A folded ASCII query can match an ASCII title only if it contains the
// query's letters and digits in order. Unicode titles pass through for the
// searcher's own folding and scoring.
func (s *Service) loadNameCandidates(ctx context.Context, foldedName string) ([]*specRow, error) {
	if foldedName == "" || strings.ContainsFunc(foldedName, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		return s.loadRows(ctx)
	}
	var pattern strings.Builder
	for _, r := range foldedName {
		pattern.WriteByte('%')
		pattern.WriteRune(r)
	}
	pattern.WriteByte('%')
	name := "CASE WHEN json_valid(spec_json) THEN COALESCE(json_extract(spec_json, '$.name'),'') ELSE '' END"
	unicodeName := "(" + name + ") GLOB '*[^ -~]*'"
	if store.DialectOf(s.db) == store.Postgres {
		name = "COALESCE(spec_json::jsonb->>'name','') COLLATE \"C\""
		unicodeName = "(" + name + ") ~ '[^ -~]'"
	}
	rows, err := reqmemo.Do(ctx, fmt.Sprintf("collections-name-candidates:%p:%s", s, foldedName), func() ([]*specRow, error) {
		return s.readSpecRows(ctx, " WHERE ("+unicodeName+" OR LOWER("+name+") LIKE ?)", pattern.String())
	})
	return append([]*specRow(nil), rows...), err
}

func (s *Service) readRows(ctx context.Context) ([]*specRow, error) {
	return s.readSpecRows(ctx, "")
}

func (s *Service) readSpecRows(ctx context.Context, filter string, args ...any) ([]*specRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+specCols+` FROM collections_specs`+filter+` ORDER BY builtin ASC, id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*specRow
	for rows.Next() {
		r, err := scanSpecRow(rows)
		if err != nil {
			s.log.Warn("collections: skipping unreadable collection", "err", err)
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	orderRowsForDisplay(out)
	return out, nil
}

// orderRowsForDisplay keeps built-ins partitioned after owner collections while
// keeping collections from the same add-on import or folder grouped at their
// earliest member's position and ordered by SortOrder (1-based) then id.
// Collections without a folder or add-on sync preserve exact id order.
func orderRowsForDisplay(rows []*specRow) {
	if len(rows) < 2 {
		return
	}
	groupOf := func(r *specRow) string { return browseGroup(r.builtin, r.spec) }
	hasGrouped := false
	anchors := map[string]int64{}
	for _, r := range rows {
		g := groupOf(r)
		if g == "" {
			continue
		}
		hasGrouped = true
		if cur, ok := anchors[g]; !ok || r.id < cur {
			anchors[g] = r.id
		}
	}
	if !hasGrouped {
		return
	}
	anchorOf := func(r *specRow) int64 {
		if g := groupOf(r); g != "" {
			return anchors[g]
		}
		return r.id
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.builtin != b.builtin {
			return !a.builtin
		}
		aa, ab := anchorOf(a), anchorOf(b)
		if aa != ab {
			return aa < ab
		}
		ao, bo := a.spec.SortOrder, b.spec.SortOrder
		if (ao > 0) != (bo > 0) {
			return ao > 0
		}
		if ao != bo {
			return ao < bo
		}
		return a.id < b.id
	})
}

// rowByID finds a row by public id (number or built-in slug).
func (s *Service) rowByID(ctx context.Context, id string) (*specRow, error) {
	id = strings.TrimSpace(id)
	var row *sql.Row
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		row = s.db.QueryRowContext(ctx, `SELECT `+specCols+` FROM collections_specs WHERE id=?`, n)
	} else if id != "" {
		row = s.db.QueryRowContext(ctx, `SELECT `+specCols+` FROM collections_specs WHERE slug=? AND builtin=1`, id)
	} else {
		return nil, core.ErrNotFound
	}
	r, err := scanSpecRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	return r, err
}

// rowsByIDs reads multiple spec rows by integer ID in one query per chunk.
func (s *Service) rowsByIDs(ctx context.Context, ids []int64) (map[int64]*specRow, error) {
	return s.readRowsByIDs(ctx, ids, false)
}

func (s *Service) readRowsByIDs(ctx context.Context, ids []int64, skipUnreadable bool) (map[int64]*specRow, error) {
	out := make(map[int64]*specRow, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	unique := make([]any, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	for chunk := range store.Chunks(unique, 400) {
		rows, err := s.db.QueryContext(ctx, `SELECT `+specCols+` FROM collections_specs WHERE id IN (`+store.Placeholders(len(chunk))+`)`, chunk...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r, err := scanSpecRow(rows)
			if err != nil {
				if skipUnreadable && r != nil {
					s.log.Warn("collections: skipping unreadable collection", "err", err)
					continue
				}
				rows.Close()
				return nil, err
			}
			out[r.id] = r
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) rowByKey(ctx context.Context, key core.RatingKey) (*specRow, error) {
	if key.Kind() != core.KindSmart {
		return nil, core.ErrNotFound
	}
	return s.rowByID(ctx, strconv.FormatInt(key.TMDB(), 10))
}

func (s *Service) nextID(ctx context.Context, tx *sql.Tx) (int64, error) { return nextSpecID(ctx, tx) }

// nextSpecID allocates an owner collection id. Touching the counter row
// before reading it takes its row lock, so creators on different nodes
// allocate one at a time and never hand out the same id.
func nextSpecID(ctx context.Context, tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_meta(k,v) VALUES('next_id','0') ON CONFLICT(k) DO NOTHING`); err != nil {
		return 0, err
	}
	var v string
	if err := tx.QueryRowContext(ctx, `UPDATE collections_meta SET v=v WHERE k='next_id' RETURNING v`).Scan(&v); err != nil {
		return 0, err
	}
	next, _ := strconv.ParseInt(v, 10, 64)
	var maxID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM collections_specs WHERE id<?`, builtinBase).Scan(&maxID); err != nil {
		return 0, err
	}
	if next <= maxID {
		next = maxID + 1
	}
	if next >= builtinBase {
		return 0, fmt.Errorf("collections: id space exhausted")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE collections_meta SET v=? WHERE k='next_id'`, strconv.FormatInt(next+1, 10)); err != nil {
		return 0, err
	}
	return next, nil
}

func specJSON(sp core.CollectionSpec) (string, error) {
	if len(sp.ContentScope) == 0 {
		sp.ContentScope = scopeForType(sp.MediaType)
	}
	// Server-maintained fields are columns, not part of the document.
	sp.ID, sp.UpdatedAt, sp.LastBuiltAt, sp.ItemCount = "", nil, nil, 0
	sp.BuiltIn, sp.RatingKey, sp.Warnings, sp.OwnerUserID = false, "", nil, 0
	sp.RowPluginID, sp.RowPluginName, sp.Updates = "", "", ""
	b, err := json.Marshal(sp)
	return string(b), err
}

func (s *Service) insertRow(ctx context.Context, sp core.CollectionSpec, owner int64) (*specRow, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := s.insertSpecTx(ctx, tx, sp, owner)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.forgetRowMemo(ctx)
	return s.rowByID(ctx, strconv.FormatInt(id, 10))
}

// insertSpecTx stores a new owner collection inside tx and returns its id.
func (s *Service) insertSpecTx(ctx context.Context, tx *sql.Tx, sp core.CollectionSpec, owner int64) (int64, error) {
	id, err := s.nextID(ctx, tx)
	if err != nil {
		return 0, err
	}
	js, err := specJSON(sp)
	if err != nil {
		return 0, err
	}
	now := s.now().Unix()
	args := append([]any{id, owner, now, now}, specDocumentArgs(js)...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_specs(id,slug,builtin,owner_user_id,created_at,updated_at,spec_json,browse_group,browse_rank,browse_type,browse_mode,card_name_folded)
		VALUES(?, '', 0, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, args...); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Service) updateRow(ctx context.Context, id int64, sp core.CollectionSpec, keepBuild bool) error {
	return s.updateRowWarnings(ctx, id, sp, keepBuild, nil, false)
}

func (s *Service) updateRowWarnings(ctx context.Context, id int64, sp core.CollectionSpec, keepBuild bool, warnings []string, setWarnings bool) error {
	if err := s.writeSpecUpdateOn(ctx, s.db, id, sp, keepBuild, warnings, setWarnings, nil); err != nil {
		return err
	}
	s.forgetRowMemo(ctx)
	return nil
}

func (s *Service) writeSpecUpdateOn(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id int64, sp core.CollectionSpec, keepBuild bool, warnings []string, setWarnings bool, expected *specRow) error {
	js, err := specJSON(sp)
	if err != nil {
		return err
	}
	q := `UPDATE collections_specs SET ` + specDocumentColumns + `,updated_at=?`
	args := append(specDocumentArgs(js), s.now().Unix())
	if setWarnings {
		wj, _ := json.Marshal(warnings)
		if warnings == nil {
			wj = []byte("[]")
		}
		q += `,warnings_json=?`
		args = append(args, string(wj))
	}
	if !keepBuild {
		q += `,build_hash=''`
		if expected != nil {
			q += `,rebuild_queued=1`
		}
	}
	q += ` WHERE id=?`
	args = append(args, id)
	if expected != nil {
		q += ` AND spec_json=?`
		args = append(args, expected.rawSpec)
	}
	res, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if expected != nil {
			return conflictError{errors.New("the collection changed during the update")}
		}
		return core.ErrNotFound
	}
	return nil
}

// SetCollectionPageCleanup wires the page engine before the collection service is served.
func (s *Service) SetCollectionPageCleanup(run func(context.Context, func() error) error) {
	s.withCollectionPageCleanup = run
}

func (s *Service) deleteRow(ctx context.Context, id int64) error {
	return s.deleteRowMatching(ctx, id, nil, nil)
}

func (s *Service) deleteRowMatching(ctx context.Context, id int64, expected *specRow, check func() error) error {
	remove := func() error {
		if check != nil {
			if err := check(); err != nil {
				return err
			}
		}
		if expected == nil {
			return s.deleteRowTx(ctx, id, s.withCollectionPageCleanup != nil)
		}
		return s.deleteMatchingRowTx(ctx, id, s.withCollectionPageCleanup != nil, expected)
	}
	if s.withCollectionPageCleanup != nil {
		return s.withCollectionPageCleanup(ctx, remove)
	}
	return remove()
}

func (s *Service) deleteRowTx(ctx context.Context, id int64, prunePages bool) error {
	return s.deleteMatchingRowTx(ctx, id, prunePages, nil)
}

func (s *Service) deleteMatchingRowTx(ctx context.Context, id int64, prunePages bool, expected *specRow) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	query := `DELETE FROM collections_specs WHERE id=? AND builtin=0`
	args := []any{id}
	if expected != nil {
		query += ` AND spec_json=? AND updated_at=?`
		args = append(args, expected.rawSpec, expected.updatedAt.Unix())
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if expected != nil {
			return conflictError{errors.New("the collection changed")}
		}
		return core.ErrNotFound
	}
	if err := s.clearStoredMembersTx(ctx, tx, id); err != nil {
		return err
	}
	if prunePages {
		if err := pruneCollectionPageRows(ctx, tx, func(src core.RowSource) bool {
			return src.ReferencesCollection(func(ref string) bool {
				n, err := strconv.ParseInt(strings.TrimSpace(ref), 10, 64)
				return err == nil && n == id
			})
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var errIncompleteBuild = upstreamError{core.ErrSourceUnavailable}

// saveBuild persists a build's members and report.
func (s *Service) saveBuild(ctx context.Context, id int64, expected, resolved string, keys []core.RatingKey, unshared map[core.RatingKey]bool, itemCount int, warnings []string, hash string, at time.Time) (time.Time, error) {
	changedAt, _, err := s.saveBuildWithRefs(ctx, id, expected, resolved, keys, unshared, itemCount, warnings, hash, at, false)
	return changedAt, err
}

func (s *Service) saveBuildWithRefs(ctx context.Context, id int64, expected, resolved string, keys []core.RatingKey, unshared map[core.RatingKey]bool, itemCount int, warnings []string, hash string, at time.Time, incomplete bool) (time.Time, []string, error) {
	wj, _ := json.Marshal(warnings)
	if warnings == nil {
		wj = []byte("[]")
	}
	var pluginIDs map[core.RatingKey]PluginItemIdentity
	if _, plugKeys := splitPluginKeys(keys); len(plugKeys) > 0 {
		if pc := s.pluginCatalog(); pc != nil {
			var err error
			pluginIDs, err = pc.Identities(ctx, plugKeys)
			if err != nil {
				return time.Time{}, nil, err
			}
		}
	}
	type prevMember struct {
		key    int64
		shared int
	}
	var preHash string
	var preLoaded bool
	var preMembers map[int]prevMember
	if err := s.db.QueryRowContext(ctx, `SELECT build_hash FROM collections_specs WHERE id=? AND spec_json=?`, id, expected).Scan(&preHash); err == nil && preHash != "" && preHash != hash {
		// Preload current membership on a read connection before acquiring the
		// single SQLite writer so changed builds only write modified positions.
		if rows, qerr := s.db.QueryContext(ctx, `SELECT pos,key,shared FROM collections_members WHERE spec_id=?`, id); qerr == nil {
			preMembers = make(map[int]prevMember)
			for rows.Next() {
				var pos int
				var pm prevMember
				if rows.Scan(&pos, &pm.key, &pm.shared) == nil {
					preMembers[pos] = pm
				}
			}
			if rows.Err() == nil {
				preLoaded = true
			}
			rows.Close()
		}
	}
	releaseBG, err := store.BackgroundWrite(ctx, s.db)
	if err != nil {
		return time.Time{}, nil, err
	}
	defer releaseBG()
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return time.Time{}, nil, err
	}
	defer finish()
	var existingHash string
	var existingChangedAt int64
	checkQ := `SELECT build_hash, changed_at FROM collections_specs WHERE id=? AND spec_json=?`
	if incomplete {
		checkQ += ` AND last_built_at=0`
	}
	if err := tx.QueryRowContext(ctx, checkQ, id, expected).Scan(&existingHash, &existingChangedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if incomplete {
				return time.Time{}, nil, errIncompleteBuild
			}
			return time.Time{}, nil, errBuildSuperseded
		}
		return time.Time{}, nil, err
	}
	// Fast path: unchanged membership & spec with no plugin pick side-effects.
	// Avoid rewriting thousands of identical collections_members rows under
	// the single SQLite writer lock.
	if existingHash != "" && existingHash == hash && resolved == expected && len(pluginIDs) == 0 && !incomplete {
		var changedAt int64
		if err := tx.QueryRowContext(ctx, `UPDATE collections_specs SET last_built_at=?, item_count=?, warnings_json=? WHERE id=? RETURNING changed_at`,
			at.Unix(), itemCount, string(wj), id).Scan(&changedAt); err != nil {
			return time.Time{}, nil, err
		}
		if err := tx.Commit(); err != nil {
			return time.Time{}, nil, err
		}
		s.forgetRowMemo(ctx)
		return unixStamp(changedAt), nil, nil
	}
	if resolved != expected {
		q := `UPDATE collections_specs SET ` + specDocumentColumns + ` WHERE id=? AND spec_json=?`
		args := specDocumentArgs(resolved)
		if incomplete {
			q += ` AND last_built_at=0`
		}
		result, err := tx.ExecContext(ctx, q, append(args, id, expected)...)
		if err != nil {
			return time.Time{}, nil, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return time.Time{}, nil, err
		} else if n != 1 {
			if incomplete {
				return time.Time{}, nil, errIncompleteBuild
			}
			return time.Time{}, nil, errBuildSuperseded
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=? AND (pos<0 OR pos>=?)`, id, len(keys)); err != nil {
		return time.Time{}, nil, err
	}
	useDiff := preLoaded && existingHash == preHash
	type memberRow struct {
		pos    int
		key    int64
		shared int
	}
	const memberBatch = 50
	pending := make([]memberRow, 0, memberBatch)
	flushMembers := func() error {
		if len(pending) == 0 {
			return nil
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES `)
		args := make([]any, 0, len(pending)*4)
		for idx, m := range pending {
			if idx > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`(?,?,?,?)`)
			args = append(args, id, m.pos, m.key, m.shared)
		}
		sb.WriteString(` ON CONFLICT(spec_id,pos) DO UPDATE SET key=excluded.key,shared=excluded.shared WHERE collections_members.key<>excluded.key OR collections_members.shared<>excluded.shared`)
		_, err := tx.ExecContext(ctx, sb.String(), args...)
		pending = pending[:0]
		return err
	}
	// Keep identical positions intact. Deleting and reinserting them would
	// invalidate every policy snapshot on each scheduled refresh.
	if _, err := tx.ExecContext(ctx, `DELETE FROM collections_plugin_members WHERE spec_id=?`, id); err != nil {
		return time.Time{}, nil, err
	}
	var itemRefs []string
	var indexed []core.CollectionItemPick
	partPositions := make(map[core.MediaType]int)
	if len(pluginIDs) > 0 {
		itemRefs = make([]string, len(keys))
	}
	for i, k := range keys {
		shared := store.BoolInt(!unshared[k])
		kv := int64(k)
		if !useDiff {
			pending = append(pending, memberRow{pos: i, key: kv, shared: shared})
		} else if pm, ok := preMembers[i]; !ok || pm.key != kv || pm.shared != shared {
			pending = append(pending, memberRow{pos: i, key: kv, shared: shared})
		}
		if len(pending) >= memberBatch {
			if err := flushMembers(); err != nil {
				return time.Time{}, nil, err
			}
		}
		if pid, ok := pluginIDs[k]; ok {
			ref := string(pid.ItemRef)
			token := ref
			partPos := -1
			if pid.Part {
				token = k.String()
				if shared == 1 {
					kind := core.PluginMediaType(pid.PluginID, pid.KindKey)
					partPos = partPositions[kind]
					partPositions[kind]++
				}
			}
			if shared == 1 {
				pick := core.CollectionItemPick{Ref: pid.ItemRef}
				if pid.Part {
					pick.Part, pick.Title, pick.Index = k, pid.PartTitle, pid.PartIndex
				}
				indexed = append(indexed, pick)
			}
			itemRefs[i] = token
			if _, err := tx.ExecContext(ctx, `INSERT INTO collections_plugin_members
				(spec_id,pos,shared,plugin_id,kind_key,item_ref,token,part_pos,part_title) VALUES(?,?,?,?,?,?,?,?,?)`,
				id, i, shared, pid.PluginID, pid.KindKey, ref, token, partPos, strings.ToLower(pid.PartTitle)); err != nil {
				return time.Time{}, nil, err
			}
		}
	}
	if err := flushMembers(); err != nil {
		return time.Time{}, nil, err
	}
	if len(partPositions) > 0 {
		if _, err := tx.ExecContext(ctx, `WITH ranked AS (
			SELECT pos,ROW_NUMBER() OVER(PARTITION BY plugin_id,kind_key ORDER BY part_title,part_pos)-1 AS ordinal
			FROM collections_plugin_members WHERE spec_id=? AND part_pos>=0
		)
		UPDATE collections_plugin_members AS p SET part_title_pos=r.ordinal FROM ranked r WHERE p.spec_id=? AND p.pos=r.pos`, id, id); err != nil {
			return time.Time{}, nil, err
		}
	}
	if writer, ok := s.pluginCatalog().(pluginCollectionIndexWriter); ok {
		if err := writer.ReplaceCollectionPicksTx(ctx, tx, id, indexed); err != nil {
			return time.Time{}, nil, err
		}
	}
	var changedAt int64
	if err := tx.QueryRowContext(ctx, `UPDATE collections_specs SET changed_at=CASE WHEN build_hash<>? THEN ? ELSE changed_at END,
		last_built_at=?, item_count=?, warnings_json=?, build_hash=? WHERE id=? RETURNING changed_at`,
		hash, at.Unix(), at.Unix(), itemCount, string(wj), hash, id).Scan(&changedAt); err != nil {
		return time.Time{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, nil, err
	}
	s.forgetRowMemo(ctx)
	return unixStamp(changedAt), itemRefs, nil
}

func (s *Service) loadMembers(ctx context.Context, id int64) ([]core.RatingKey, map[core.RatingKey]bool, error) {
	keys, _, unshared, err := s.loadMembersWithRefs(ctx, id)
	return keys, unshared, err
}

func (s *Service) loadMembersWithRefs(ctx context.Context, id int64) ([]core.RatingKey, []string, map[core.RatingKey]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.key,m.shared,COALESCE(p.token,'') FROM collections_members m LEFT JOIN collections_plugin_members p ON p.spec_id=m.spec_id AND p.pos=m.pos WHERE m.spec_id=? ORDER BY m.pos`, id)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	var raw []storedMemberRow
	for rows.Next() {
		var k int64
		var shared int
		var itemRef string
		if err := rows.Scan(&k, &shared, &itemRef); err != nil {
			return nil, nil, nil, err
		}
		raw = append(raw, storedMemberRow{specID: id, key: core.RatingKey(k), shared: shared, itemRef: itemRef})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	resolved, err := s.resolveStoredMemberRows(ctx, raw)
	if err != nil {
		return nil, nil, nil, err
	}
	var out []core.RatingKey
	var outRefs []string
	hasPluginRef := false
	for _, r := range resolved {
		if r.itemRef != "" {
			hasPluginRef = true
			break
		}
	}
	if hasPluginRef {
		outRefs = make([]string, 0, len(resolved))
	}
	var unshared map[core.RatingKey]bool
	for _, r := range resolved {
		out = append(out, r.key)
		if hasPluginRef {
			outRefs = append(outRefs, r.itemRef)
		}
		if r.shared == 0 {
			if unshared == nil {
				unshared = map[core.RatingKey]bool{}
			}
			unshared[r.key] = true
		}
	}
	return out, outRefs, unshared, nil
}

func (s *Service) loadMembersManyWithRefs(ctx context.Context, ids []int64) (map[int64][]core.RatingKey, map[int64][]string, map[int64]map[core.RatingKey]bool, error) {
	keysByID := make(map[int64][]core.RatingKey, len(ids))
	refsByID := make(map[int64][]string)
	unsharedByID := make(map[int64]map[core.RatingKey]bool)
	if len(ids) == 0 {
		return keysByID, refsByID, unsharedByID, nil
	}
	uniq := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	var allRows []storedMemberRow
	for chunk := range store.Chunks(uniq, 500) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		query := fmt.Sprintf(`SELECT m.spec_id,m.key,m.shared,COALESCE(p.token,'') FROM collections_members m LEFT JOIN collections_plugin_members p ON p.spec_id=m.spec_id AND p.pos=m.pos WHERE m.spec_id IN (%s) ORDER BY m.spec_id,m.pos`, store.Placeholders(len(chunk)))
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var specID, k int64
			var shared int
			var itemRef string
			if err := rows.Scan(&specID, &k, &shared, &itemRef); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			allRows = append(allRows, storedMemberRow{specID: specID, key: core.RatingKey(k), shared: shared, itemRef: itemRef})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		rows.Close()
	}
	resolved, err := s.resolveStoredMemberRows(ctx, allRows)
	if err != nil {
		return nil, nil, nil, err
	}
	hasPluginRef := make(map[int64]bool)
	for _, r := range resolved {
		if r.itemRef != "" {
			hasPluginRef[r.specID] = true
		}
	}
	for _, r := range resolved {
		keysByID[r.specID] = append(keysByID[r.specID], r.key)
		if hasPluginRef[r.specID] {
			refsByID[r.specID] = append(refsByID[r.specID], r.itemRef)
		}
		if r.shared == 0 {
			if unsharedByID[r.specID] == nil {
				unsharedByID[r.specID] = make(map[core.RatingKey]bool)
			}
			unsharedByID[r.specID][r.key] = true
		}
	}
	return keysByID, refsByID, unsharedByID, nil
}

func (s *Service) meta(ctx context.Context, k string) string {
	var v string
	_ = s.db.QueryRowContext(ctx, `SELECT v FROM collections_meta WHERE k=?`, k).Scan(&v)
	return v
}

// specFromFilter converts a filter-based smart collection (core.Filter) to a spec.
func specFromFilter(c core.Collection) core.CollectionSpec {
	f := core.Filter{}
	if c.Filter != nil {
		f = *c.Filter
	}
	typ := c.Type
	if typ == "" {
		typ = f.Type
	}
	sp := core.CollectionSpec{
		Name: c.Title, Description: c.Summary, MediaType: MediaMixed,
		Sources: []core.CollectionSource{{Kind: "catalog"}}, Match: MatchAll,
		Refresh: RefreshLive, Sort: string(c.Sort), SortDesc: c.Sort != core.SortTitle,
		Artwork:      core.CollectionArtwork{Mode: "auto"},
		BrowseInApps: true,
	}
	if f.Topic != "" {
		sp.Sources[0].Params = map[string]string{"topic": f.Topic}
	}
	switch typ {
	case core.TypeMovie:
		sp.MediaType = MediaMovie
	case core.TypeShow:
		sp.MediaType = MediaShow
	default:
		if canonical, ok := canonicalPluginMediaType(string(typ)); ok {
			sp.MediaType = canonical
		}
	}
	if sp.Sort == "" {
		sp.Sort = "popularity"
		sp.SortDesc = true
	}
	add := func(field, op string, v any) {
		b, _ := json.Marshal(v)
		sp.Rules = append(sp.Rules, core.CollectionRule{Field: field, Op: op, Value: b})
	}
	if len(f.Genres) > 0 {
		add("genre", "in", f.Genres)
	}
	if f.YearFrom > 0 {
		add("year", "gte", f.YearFrom)
	}
	if f.YearTo > 0 {
		add("year", "lte", f.YearTo)
	}
	if f.MinRating > 0 {
		add("rating", "gte", f.MinRating)
	}
	if f.MaxRuntime > 0 {
		add("runtime", "lte", int(f.MaxRuntime/time.Minute))
	}
	if f.MinRuntime > 0 {
		add("runtime", "gte", int(f.MinRuntime/time.Minute))
	}
	if len(f.Languages) > 0 {
		add("language", "in", f.Languages)
	}
	if len(f.Countries) > 0 {
		add("country", "in", f.Countries)
	}
	if len(f.ContentRatings) > 0 {
		add("contentRating", "in", f.ContentRatings)
	}
	if f.MaxContentRating != "" {
		add("contentRating", "lte", f.MaxContentRating)
	}
	if f.Collection > 0 {
		add("collection", "is", f.Collection)
	}
	if f.Person > 0 {
		add("person", "is", f.Person)
	}
	if f.Studio != "" {
		add("studio", "is", f.Studio)
	}
	Normalize(&sp)
	return sp
}

func clearMembersTx(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM collections_plugin_members WHERE spec_id=?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=?`, id)
	return err
}

// clearStoredMembersTx removes both saved picks and the provider's read index.
func (s *Service) clearStoredMembersTx(ctx context.Context, tx *sql.Tx, id int64) error {
	if err := clearMembersTx(ctx, tx, id); err != nil {
		return err
	}
	if writer, ok := s.pluginCatalog().(pluginCollectionIndexWriter); ok {
		return writer.ReplaceCollectionPicksTx(ctx, tx, id, nil)
	}
	return nil
}
