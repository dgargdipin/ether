// Owner-authored titles use allocated catalogue keys and the ordinary title indexes.
package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const manualTitlesSchema = `
ALTER TABLE catalog_titles ADD COLUMN manual_type TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_titles ADD COLUMN manual_search TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_titles ADD COLUMN attached_source BIGINT NOT NULL DEFAULT 0;
ALTER TABLE catalog_titles ADD COLUMN manual_library BIGINT NOT NULL DEFAULT 0;
ALTER TABLE catalog_titles ADD COLUMN manual_artwork BIGINT NOT NULL DEFAULT 0;
CREATE INDEX catalog_manual_library ON catalog_titles(manual_library,key) WHERE manual_library>0;
CREATE INDEX catalog_manual_titles ON catalog_titles(key) WHERE manual_type<>'';
CREATE TABLE catalog_manual_artwork (
 key BIGINT NOT NULL,
 kind TEXT NOT NULL,
 data BYTEA NOT NULL,
 content_type TEXT NOT NULL,
 stamp TEXT NOT NULL,
 PRIMARY KEY(key,kind)
);
CREATE TABLE catalog_manual_sources (
 key BIGINT PRIMARY KEY,
 plugin TEXT NOT NULL,
 kind TEXT NOT NULL,
 ref TEXT NOT NULL
);
CREATE UNIQUE INDEX catalog_manual_sources_ref ON catalog_manual_sources(plugin,kind,ref);
CREATE TABLE catalog_title_overrides (
 key BIGINT NOT NULL,
 field TEXT NOT NULL,
 source_value TEXT NOT NULL,
 value TEXT NOT NULL,
 PRIMARY KEY(key,field)
);
`

func init() {
	store.Register("catalog", 86, manualTitlesSchema)
	store.RegisterDialect("catalog", 86, store.Postgres, manualTitlesSchema)
	store.Register("catalog", 87, `CREATE INDEX catalog_manual_titles_by_type ON catalog_titles(type, key) WHERE manual_type<>'';`)
}

type ManualTitleInput struct {
	Seasons        []ManualSeasonInput `json:"seasons,omitempty"`
	Studios        []string            `json:"studios,omitempty"`
	Type           string              `json:"type"`
	Title          string              `json:"title"`
	OriginalTitle  string              `json:"originalTitle"`
	Year           int                 `json:"year"`
	ReleaseDate    string              `json:"releaseDate"`
	Summary        string              `json:"summary"`
	Rating         float64             `json:"rating,omitempty"`
	RuntimeMinutes int                 `json:"runtimeMinutes"`
	Language       string              `json:"language"`
	Genres         []string            `json:"genres"`
	ContentRating  string              `json:"contentRating"`
	Tags           []string            `json:"tags"`
	Cast           []string            `json:"cast"`
	IDs            core.IDs            `json:"ids"`
	SearchTerms    string              `json:"searchTerms"`
	Collections    []string            `json:"collections"`
	LibraryID      core.LibraryID      `json:"libraryId"`
}

func (in ManualTitleInput) title() (core.Title, error) {
	name := strings.TrimSpace(in.Title)
	if (in.Type != "movie" && in.Type != "other" && in.Type != "show") || name == "" || len(name) > 300 ||
		len(in.OriginalTitle) > 300 || len(in.Summary) > 16000 || len(in.Language) > 35 ||
		in.Rating < 0 || in.Rating > 10 || len(in.ContentRating) > 64 || len(in.SearchTerms) > 300 || in.RuntimeMinutes < 0 || in.RuntimeMinutes > 14400 ||
		(in.Year != 0 && (in.Year < 1800 || in.Year > 2200)) ||
		in.IDs.TMDB < 0 || in.IDs.TVDB < 0 || (in.IDs.IMDB != "" && !validProviderIMDbID(in.IDs.IMDB)) ||
		!validManualList(in.Tags) || !validManualList(in.Genres) || !validManualList(in.Cast) || !validManualList(in.Studios) {
		return core.Title{}, core.ErrUnsupported
	}
	t := core.Title{Type: core.TypeMovie, ManualType: in.Type, Title: name, OriginalTitle: strings.TrimSpace(in.OriginalTitle),
		Summary: in.Summary, Year: in.Year, YearSource: "manual", Runtime: time.Duration(in.RuntimeMinutes) * time.Minute,
		Language: strings.TrimSpace(in.Language), Genres: in.Genres, IDs: in.IDs, ManualSearch: strings.TrimSpace(in.SearchTerms),
		ContentRating: strings.TrimSpace(in.ContentRating), Studios: in.Studios, Rating: in.Rating}
	if in.Type == "show" {
		t.Type = core.TypeShow
	}
	if t.ContentRating == "" {
		t.ContentRating = "Unrated"
	}
	if in.ReleaseDate != "" {
		var err error
		t.Released, err = time.Parse(time.DateOnly, in.ReleaseDate)
		if err != nil || t.Released.Year() < 1800 || t.Released.Year() > 2200 {
			return core.Title{}, core.ErrUnsupported
		}
		t.Year = t.Released.Year()
	}
	for _, name := range in.Cast {
		if name = strings.TrimSpace(name); name != "" {
			// Local credits are assigned identities when the title key is allocated.
			t.Cast = append(t.Cast, core.Person{Name: name})
		}
	}
	return t, nil
}

func validManualList(items []string) bool {
	if len(items) > 64 {
		return false
	}
	for _, item := range items {
		if len(item) > 128 {
			return false
		}
	}
	return true
}

// CreateManualTitle commits the allocation, indexed metadata and initial library
// membership together. prepare persists any app-owned bindings in that transaction.
func (c *Catalog) CreateManualTitle(ctx context.Context, in ManualTitleInput, prepare func(*sql.Tx, core.RatingKey) error, source *core.ManualTitleSource) (*core.Title, error) {
	t, err := in.title()
	if err != nil {
		return nil, err
	}
	if err := in.validateSeasons(&t); err != nil {
		return nil, err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var uid [16]byte
	if _, err := rand.Read(uid[:]); err != nil {
		return nil, err
	}
	now := c.now().Unix()
	kind := core.KindMovie
	if t.Type == core.TypeShow {
		kind = core.KindShow
	}
	t.Key, err = putSourceIdentity(ctx, tx, kind, core.MetadataManual, hex.EncodeToString(uid[:]), 0, now)
	if err != nil {
		return nil, err
	}
	for i := range t.Cast {
		t.Cast[i].TMDB = -int64(t.Key)*128 - int64(i+1)
	}
	postgres := store.DialectOf(c.db) == store.Postgres
	if err := upsertOne(ctx, tx, t, upsertOpts{detail: true, browsable: true, ownerWrite: true, region: c.config().Region, postgres: postgres}, now); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET manual_type=?,manual_search=?,manual_library=? WHERE key=?`, t.ManualType, t.ManualSearch, in.LibraryID, t.Key); err != nil {
		return nil, err
	}
	for _, tag := range in.Tags {
		if tag = strings.ToLower(strings.TrimSpace(tag)); tag != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?) ON CONFLICT DO NOTHING`, t.Key, tag); err != nil {
				return nil, err
			}
		}
	}
	if t.Type == core.TypeShow {
		if err := writeManualShow(ctx, tx, &t, in.Seasons, now, postgres); err != nil {
			return nil, err
		}
	}
	if prepare != nil {
		if err := prepare(tx, t.Key); err != nil {
			return nil, err
		}
	}
	if source != nil {
		if err := attachManualSource(ctx, tx, t.Key, *source); err != nil {
			return nil, err
		}
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return nil, err
	}
	if t.Type == core.TypeShow {
		c.hasEpisodeLayouts.Store(true)
	}
	c.noteSearchWrites(ctx, []core.Title{t})
	return &t, nil
}

func (c *Catalog) OwnerTitlePage(ctx context.Context, edited bool, after core.RatingKey, limit int) ([]core.Title, error) {
	q := `SELECT key FROM catalog_titles WHERE manual_type<>'' AND type IN ('movie','show') AND key>? ORDER BY key LIMIT ?`
	if edited {
		q = `SELECT DISTINCT key FROM catalog_title_overrides WHERE key>? ORDER BY key LIMIT ?`
	}
	rows, err := c.db.QueryContext(ctx, q, after, min(50, max(1, limit)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]core.RatingKey, 0, min(50, max(1, limit)))
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	out := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		t, err := c.storedTitle(ctx, key)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// RetireManualTitle is part of the existing Fix match transaction. Keeping an
// identity alias lets previously published clients open the new match.
func RetireManualTitle(ctx context.Context, tx *sql.Tx, from, to core.RatingKey) error {
	statements := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)`, []any{from, to}},
		{`UPDATE catalog_manual_sources SET key=? WHERE key=?`, []any{to, from}},
		{`UPDATE catalog_titles SET attached_source=1 WHERE key=? AND EXISTS (SELECT 1 FROM catalog_manual_sources WHERE key=?)`, []any{to, to}},
		{`DELETE FROM catalog_title_overrides WHERE key=?`, []any{from}},
		{`UPDATE catalog_titles SET manual_library=(SELECT manual_library FROM catalog_titles WHERE key=?) WHERE key=? AND manual_library=0`, []any{from, to}},
		{`UPDATE catalog_identity SET key=? WHERE key=? AND provider='manual'`, []any{to, from}},
		{`INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp) SELECT CAST(? AS BIGINT),kind,data,content_type,stamp FROM catalog_manual_artwork WHERE key=? AND kind<>'still-source' ON CONFLICT DO NOTHING`, []any{to, from}},
		{`UPDATE catalog_titles SET manual_artwork=manual_artwork | (SELECT manual_artwork FROM catalog_titles WHERE key=?) WHERE key=?`, []any{from, to}},
		{`INSERT INTO catalog_title_overrides(key,field,source_value,value) SELECT CAST(? AS BIGINT),'stillImage','','' FROM catalog_manual_artwork WHERE key=? AND kind='still' ON CONFLICT DO NOTHING`, []any{to, to}},
		{`DELETE FROM catalog_manual_artwork WHERE key=?`, []any{from}},
		{`DELETE FROM catalog_titles WHERE key=?`, []any{from}},
	}
	for _, s := range statements {
		if _, err := tx.ExecContext(ctx, s.sql, s.args...); err != nil {
			return err
		}
	}
	return publishAttachedPartForKey(ctx, tx, to)
}

// RetireManualShow transfers the complete child tree using the same key
// mapping that already moved watch state. Refuse a partial match so no
// episode sources or watch history are stranded.
func RetireManualShow(ctx context.Context, tx *sql.Tx, show core.RatingKey, ranges []core.TitleKeyRange) error {
	rows, err := tx.QueryContext(ctx, `SELECT key FROM catalog_allocated_child WHERE show_key=? ORDER BY key`, show)
	if err != nil {
		return err
	}
	var children []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		children = append(children, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	targets := map[core.RatingKey]core.RatingKey{}
	for _, r := range ranges {
		if r.First == r.Last {
			targets[core.RatingKey(r.First)] = core.RatingKey(r.First + r.Delta)
		}
	}
	for _, key := range children {
		destination := targets[key]
		if destination == 0 {
			return core.ErrUnsupported
		}
		if err := RetireManualTitle(ctx, tx, key, destination); err != nil {
			return err
		}
	}
	for _, table := range []string{"catalog_order_episodes", "catalog_order_seasons", "catalog_order_manifest", "catalog_allocated_child"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE show_key=?`, show); err != nil {
			return err
		}
	}
	return nil
}

// HasManualArtwork reports whether any title has owner-uploaded manual artwork of kind.
func (c *Catalog) HasManualArtwork(ctx context.Context, kind string) (bool, error) {
	if c == nil || c.db == nil {
		return false, nil
	}
	var found int
	err := c.db.QueryRowContext(ctx, `SELECT 1 FROM catalog_manual_artwork WHERE kind=? LIMIT 1`, kind).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
