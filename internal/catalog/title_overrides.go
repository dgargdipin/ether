package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Edits are stored alongside the latest source values. The effective values
// are also written into the normal catalogue columns so SQL filters, search
// indexes, and client projections all consult the same metadata.
type TitleEdit struct {
	Fields   map[string]json.RawMessage `json:"fields"`
	Reset    []string                   `json:"reset"`
	ResetAll bool                       `json:"resetAll"`
	Lock     []string                   `json:"-"`
	Unlock   []string                   `json:"-"`
}

var lockedColumns = map[string][]string{
	"title":          {"title", "sort_title"},
	"originalTitle":  {"original_title"},
	"summary":        {"summary"},
	"tagline":        {"tagline"},
	"poster":         {"poster"},
	"backdrop":       {"backdrop"},
	"year":           {"year"},
	"releaseDate":    {"released_ts", "release_epoch"},
	"runtimeMinutes": {"runtime_sec"},
	"language":       {"language"},
	"contentRating":  {"content_rating", "content_rating_rank", "content_rating_source", "enforcement_rating", "certifications"},
	"searchTerms":    {"manual_search"},
	"season":         {"season"},
	"episode":        {"episode"},
}

type titleLock struct {
	field, source, value string
}

func readTitleLocks(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, key core.RatingKey) ([]titleLock, error) {
	rows, err := db.QueryContext(ctx, `SELECT field,source_value,value FROM catalog_title_overrides WHERE key=? ORDER BY field`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []titleLock
	for rows.Next() {
		var lock titleLock
		if err := rows.Scan(&lock.field, &lock.source, &lock.value); err != nil {
			return nil, err
		}
		out = append(out, lock)
	}
	return out, rows.Err()
}

func (c *Catalog) TitleLocks(ctx context.Context, key core.RatingKey) ([]string, error) {
	locks, err := readTitleLocks(ctx, c.db, key)
	fields := make([]string, 0, len(locks))
	for _, lock := range locks {
		fields = append(fields, lock.field)
	}
	return fields, err
}

func readLockedValue(ctx context.Context, tx *sql.Tx, key core.RatingKey, field string) (string, error) {
	if field == "genres" {
		rows, err := tx.QueryContext(ctx, `SELECT genre FROM catalog_genres WHERE key=? ORDER BY genre`, key)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var genre string
			if err := rows.Scan(&genre); err != nil {
				return "", err
			}
			out = append(out, genre)
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		raw, err := json.Marshal(out)
		return string(raw), err
	}
	cols := lockedColumns[field]
	values, dest := make([]any, len(cols)), make([]any, len(cols))
	for i := range dest {
		dest[i] = &values[i]
	}
	if err := tx.QueryRowContext(ctx, `SELECT `+strings.Join(cols, ",")+` FROM catalog_titles WHERE key=?`, key).Scan(dest...); err != nil {
		return "", err
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

func applyLockedValue(ctx context.Context, tx *sql.Tx, key core.RatingKey, field, raw string, postgres bool) error {
	if field == "genres" {
		var genres []string
		if err := json.Unmarshal([]byte(raw), &genres); err != nil {
			return err
		}
		return writeFacets(ctx, tx, []core.Title{{Key: key, Genres: genres}}, map[int64]bool{}, postgres)
	}
	cols := lockedColumns[field]
	var values []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return err
	}
	// A legacy release override only stored the timestamp.
	if field == "releaseDate" && len(values) == 1 {
		values = append(values, json.RawMessage("0"))
	}
	if len(cols) == 0 || len(cols) != len(values) {
		return fmt.Errorf("catalog: invalid stored override %q", field)
	}
	assign := make([]string, 0, len(cols)+2)
	args := make([]any, 0, len(cols)+3)
	for i, col := range cols {
		assign = append(assign, col+"=?")
		var value any
		if err := json.Unmarshal(values[i], &value); err != nil {
			return err
		}
		if _, ok := value.(float64); ok {
			var n int64
			if err := json.Unmarshal(values[i], &n); err != nil {
				return err
			}
			value = n
		}
		args = append(args, value)
		if !postgres && (col == "title" || col == "original_title") {
			if s, ok := value.(string); ok {
				assign = append(assign, col+"_fold=?")
				args = append(args, store.FoldColumnValue(s))
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET `+strings.Join(assign, ",")+` WHERE key=?`, append(args, key)...); err != nil {
		return err
	}
	if !postgres && (field == "title" || field == "originalTitle") {
		return shortLiteralTitle.indexKeys(ctx, tx, int64(key))
	}
	return nil
}

func encodeTitleEdit(field string, raw json.RawMessage, manual bool) (string, error) {
	var s string
	var n int
	var list []string
	var values any
	switch field {
	case "genres":
		if json.Unmarshal(raw, &list) != nil || !validManualList(list) {
			return "", core.ErrUnsupported
		}
		genres := []string{}
		for _, v := range list {
			genres = appendUnique(genres, strings.TrimSpace(v))
		}
		values = genres
	case "season", "episode":
		if !manual || json.Unmarshal(raw, &n) != nil ||
			field == "season" && (n < 0 || n > 999) || field == "episode" && (n < 1 || n > 99999) {
			return "", core.ErrUnsupported
		}
		values = []any{n}
	case "year", "runtimeMinutes":
		if json.Unmarshal(raw, &n) != nil || n < 0 ||
			(field == "year" && n != 0 && (n < 1800 || n > 2200)) ||
			(field == "runtimeMinutes" && n > 14400) {
			return "", core.ErrUnsupported
		}
		if field == "runtimeMinutes" {
			n *= 60
		}
		values = []any{n}
	case "releaseDate":
		if json.Unmarshal(raw, &s) != nil {
			return "", core.ErrUnsupported
		}
		var ts int64
		if manual {
			ts = (time.Time{}).Unix()
		}
		if s != "" {
			d, err := time.Parse(time.DateOnly, s)
			if err != nil || d.Year() < 1800 || d.Year() > 2200 {
				return "", core.ErrUnsupported
			}
			ts = d.Unix()
		}
		epoch := 0
		if ts == 0 && s != "" {
			epoch = 1
		}
		values = []any{ts, epoch}
	case "title", "originalTitle", "summary", "tagline", "language", "contentRating", "searchTerms":
		max := map[string]int{"title": 300, "originalTitle": 300, "summary": 16000, "tagline": 1000, "language": 35, "contentRating": 64, "searchTerms": 300}
		if json.Unmarshal(raw, &s) != nil || len(s) > max[field] || field == "searchTerms" && !manual {
			return "", core.ErrUnsupported
		}
		s = strings.TrimSpace(s)
		values = []any{s}
		switch field {
		case "title":
			if s == "" {
				return "", core.ErrUnsupported
			}
			values = []any{s, sortTitle(s)}
		case "contentRating":
			if s == "" && manual {
				s = "Unrated"
			}
			// Preserve the source's adult flag independently of the display rating.
			enforcement := contentrating.EffectiveEnforcement("", s, false, nil)
			values = []any{s, titleRatingRank(s, enforcement), "manual", enforcement, ""}
		}
	default:
		return "", core.ErrUnsupported
	}
	encoded, err := json.Marshal(values)
	return string(encoded), err
}

func (c *Catalog) EditTitle(ctx context.Context, key core.RatingKey, edit TitleEdit) error {
	var editType core.MediaType
	switch key.Kind() {
	case core.KindMovie:
		editType = core.TypeMovie
	case core.KindShow:
		editType = core.TypeShow
	case core.KindEpisode:
		editType = core.TypeEpisode
	default:
		return core.ErrUnsupported
	}
	if len(edit.Fields) > len(lockedColumns)+1 || len(edit.Reset) > len(lockedColumns)+1 {
		return core.ErrUnsupported
	}
	for _, fields := range [][]string{edit.Lock, edit.Unlock} {
		if len(fields) > len(lockedColumns)+1 {
			return core.ErrUnsupported
		}
		for _, field := range fields {
			if len(lockedColumns[field]) == 0 && field != "genres" {
				return core.ErrUnsupported
			}
		}
	}
	postgres := store.DialectOf(c.db) == store.Postgres
	err := c.retryCatalogWrite(ctx, func(ctx context.Context) error {
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var typ core.MediaType
		var manual string
		if postgres {
			var showKey core.RatingKey
			if editType == core.TypeEpisode {
				err := tx.QueryRowContext(ctx, `SELECT show_key FROM catalog_titles WHERE key=?`, key).Scan(&showKey)
				if err != nil && err != sql.ErrNoRows {
					return err
				}
				if showKey == 0 && !key.Allocated() && key.TMDB() > 0 {
					showKey = core.ShowKey(key.TMDB())
				}
			}
			if err := lockUpsertShows(ctx, tx, []upsertItem{{t: core.Title{Key: key, Type: editType, ShowKey: showKey}}}, nil); err != nil {
				return err
			}
			var currentShow core.RatingKey
			err := tx.QueryRowContext(ctx, `SELECT type,manual_type,show_key FROM catalog_titles WHERE key=? FOR UPDATE`, key).Scan(&typ, &manual, &currentShow)
			if err == sql.ErrNoRows {
				return core.ErrNotFound
			}
			if err != nil {
				return err
			}
			if editType == core.TypeEpisode && currentShow != showKey {
				return errAliasLockScopeChanged
			}
		} else {
			typ, manual, err = lockTitleRow(ctx, tx, key, false)
			if err != nil {
				return err
			}
			if typ == "" {
				return core.ErrNotFound
			}
		}
		locks, err := readTitleLocks(ctx, tx, key)
		if err != nil {
			return err
		}
		coordinatesChanged := false
		for _, field := range edit.Unlock {
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_title_overrides WHERE key=? AND field=?`, key, field); err != nil {
				return err
			}
		}
		for _, lock := range locks {
			if !edit.ResetAll && !slices.Contains(edit.Reset, lock.field) {
				continue
			}
			coordinatesChanged = coordinatesChanged || lock.field == "season" || lock.field == "episode"
			if lock.field == "stillImage" {
				if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_manual_artwork WHERE key=? AND kind='still'`, key); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp)
 SELECT key,'still',data,content_type,stamp FROM catalog_manual_artwork WHERE key=? AND kind='still-source'`, key); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET manual_artwork=manual_artwork & ~CAST(? AS BIGINT)
 WHERE key=? AND NOT EXISTS (SELECT 1 FROM catalog_manual_artwork WHERE key=? AND kind='still')`, core.ManualStill, key, key); err != nil {
					return err
				}
			} else if err := applyLockedValue(ctx, tx, key, lock.field, lock.source, postgres); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_title_overrides WHERE key=? AND field=?`, key, lock.field); err != nil {
				return err
			}
		}
		for field, raw := range edit.Fields {
			coordinate := field == "season" || field == "episode"
			if coordinate && manual != "episode" || !coordinate && typ == core.TypeEpisode &&
				field != "title" && field != "summary" && field != "releaseDate" && field != "runtimeMinutes" {
				return core.ErrUnsupported
			}
			coordinatesChanged = coordinatesChanged || coordinate
			if field == "runtimeMinutes" {
				// An owner edit takes over the runtime and its provenance.
				if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET runtime_before_consensus_sec=0 WHERE key=? AND runtime_before_consensus_sec<>0`, key); err != nil {
					return err
				}
			}
			value, err := encodeTitleEdit(field, raw, manual != "")
			if err != nil {
				return err
			}
			source, err := readLockedValue(ctx, tx, key, field)
			if err != nil {
				return err
			}
			if !slices.Contains(edit.Unlock, field) {
				if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,?,?,?)
		 ON CONFLICT(key,field) DO UPDATE SET value=excluded.value`, key, field, source, value); err != nil {
					return err
				}
			}
			if err := applyLockedValue(ctx, tx, key, field, value, postgres); err != nil {
				return err
			}
		}
		for _, field := range edit.Lock {
			value, err := readLockedValue(ctx, tx, key, field)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, key, field, value, value); err != nil {
				return err
			}
		}
		if coordinatesChanged {
			if err := updateManualCoordinate(ctx, tx, key, postgres); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=? WHERE key=?`, c.now().Unix(), key); err != nil {
			return err
		}
		if err := updateReleaseNames(ctx, tx, int64(key), typ); err != nil {
			return err
		}
		return c.commitOrderWrite(tx)
	})
	if err != nil {
		return err
	}
	if t, err := c.storedTitle(ctx, key); err == nil {
		c.noteSearchWrites(ctx, []core.Title{*t})
	}
	return nil
}

func lockTitleRow(ctx context.Context, tx *sql.Tx, key core.RatingKey, postgres bool) (core.MediaType, string, error) {
	var typ core.MediaType
	var manual string
	q := `SELECT type,manual_type FROM catalog_titles WHERE key=?`
	if postgres {
		q += " FOR UPDATE"
	}
	err := tx.QueryRowContext(ctx, q, key).Scan(&typ, &manual)
	if err == sql.ErrNoRows {
		err = nil
	}
	return typ, manual, err
}

func upsertProviderTitle(ctx context.Context, tx *sql.Tx, t core.Title, o upsertOpts, now int64) error {
	if o.checkIdentity && o.postgres {
		if err := store.LockKey(ctx, store.Postgres, tx, "title-match:"+t.Key.String()); err != nil {
			return err
		}
	}
	_, manual, err := lockTitleRow(ctx, tx, t.Key, o.postgres)
	if err != nil || manual != "" {
		return err
	}
	if o.checkIdentity {
		_, match, err := titleIdentityAt(ctx, tx, t.Key, t.Type, t.IDs)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if !match.compatible() {
			return core.ErrMetadataIdentity
		}
	}
	locks, err := readTitleLocks(ctx, tx, t.Key)
	if err != nil {
		return err
	}
	if len(locks) == 0 {
		return upsertTitleRow(ctx, tx, t, o, now)
	}
	if o.joins != nil {
		if err := o.joins.flush(ctx, tx, now); err != nil {
			return err
		}
		o.joins = &joinBatch{bulk: o.joins.bulk, postgres: o.postgres}
	}
	for _, lock := range locks {
		if lock.field == "stillImage" {
			continue
		}
		if err := applyLockedValue(ctx, tx, t.Key, lock.field, lock.source, o.postgres); err != nil {
			return err
		}
	}
	if err := upsertTitleRow(ctx, tx, t, o, now); err != nil {
		return err
	}
	if o.joins != nil {
		if err := o.joins.flush(ctx, tx, now); err != nil {
			return err
		}
	}
	for _, lock := range locks {
		if lock.field == "stillImage" {
			continue
		}
		source, err := readLockedValue(ctx, tx, t.Key, lock.field)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_title_overrides SET source_value=? WHERE key=? AND field=? AND source_value<>?`, source, t.Key, lock.field, source); err != nil {
			return err
		}
		if err := applyLockedValue(ctx, tx, t.Key, lock.field, lock.value, o.postgres); err != nil {
			return err
		}
	}
	return updateReleaseNames(ctx, tx, int64(t.Key), t.Type)
}

// reconcileTitleLocks carries owner edits over when providers establish that
// two catalogue keys identify the same title. Reset targets the new source.
func reconcileTitleLocks(ctx context.Context, tx *sql.Tx, from, to core.RatingKey, typ core.MediaType, postgres bool) error {
	locks, err := readTitleLocks(ctx, tx, from)
	if err != nil || len(locks) == 0 {
		return err
	}
	for _, lock := range locks {
		source, err := readLockedValue(ctx, tx, to, lock.field)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, to, lock.field, source, lock.value)
		if err != nil {
			return err
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if inserted > 0 {
			if err := applyLockedValue(ctx, tx, to, lock.field, lock.value, postgres); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_title_overrides WHERE key=?`, from); err != nil {
		return err
	}
	return updateReleaseNames(ctx, tx, int64(to), typ)
}
