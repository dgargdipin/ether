package ratings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type sourceFingerprint struct {
	IMDb string         `json:"imdb"`
	TMDB int64          `json:"tmdb"`
	Type core.MediaType `json:"type"`
}

func sourceOf(t *core.Title) sourceFingerprint {
	return sourceFingerprint{IMDb: t.IDs.IMDB, TMDB: t.IDs.TMDB, Type: t.Type}
}

func eligible(t *core.Title, provider string) bool {
	switch provider {
	case "omdb":
		return t.IDs.IMDB != ""
	case "mdblist":
		return t.IDs.TMDB > 0 && (t.Type == core.TypeMovie || t.Type == core.TypeShow)
	default:
		return false
	}
}

type cacheEntry struct {
	Source *sourceFingerprint `json:"source"`
	Badges []Badge            `json:"badges"`

	BackupRetryAt int64          `json:"backupRetryAt,omitempty"`
	Certification *certification `json:"certification,omitempty"`
	Pending       bool           `json:"pending,omitempty"`
}

type certification struct {
	Label    string `json:"label"`
	Provider string `json:"provider"`
}

type cacheRow struct {
	raw     string
	updated int64
	exists  bool
	entry   cacheEntry
}

func decodeCache(raw string, updated int64) cacheRow {
	row := cacheRow{raw: raw, updated: updated, exists: true}
	var entry cacheEntry
	// Older arrays carry no identity. They age out or are replaced on demand.
	if json.Unmarshal([]byte(raw), &entry) != nil || entry.Source == nil || entry.Badges == nil ||
		(entry.Pending && entry.Certification == nil) {
		return row
	}
	for _, badge := range entry.Badges {
		if badge.Source == "" || badge.Scale <= 0 || !valid(badge.Value, badge.Scale) {
			return row
		}
	}
	row.entry = entry
	return row
}

func (r cacheRow) fresh(cfg Settings, source sourceFingerprint, now time.Time) bool {
	return r.entry.Source != nil && *r.entry.Source == source &&
		now.Sub(time.Unix(r.updated, 0)) <= time.Duration(cfg.CacheHours)*time.Hour
}

func (s *Service) readCache(ctx context.Context, key core.RatingKey, provider string) (cacheRow, error) {
	var raw string
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT value,updated FROM ratings_cache WHERE item_key=? AND provider=?`, key, provider).Scan(&raw, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return cacheRow{}, nil
	}
	if err != nil {
		return cacheRow{}, err
	}
	return decodeCache(raw, updated), nil
}

func (s *Service) writeCache(ctx context.Context, key core.RatingKey, provider string, previous cacheRow, entry cacheEntry, updated int64) (cacheRow, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return cacheRow{}, err
	}
	var res sql.Result
	if previous.exists {
		res, err = s.db.ExecContext(ctx, `UPDATE ratings_cache SET value=?,updated=? WHERE item_key=? AND provider=? AND value=? AND updated=?`,
			string(raw), updated, key, provider, previous.raw, previous.updated)
	} else {
		res, err = s.db.ExecContext(ctx, `INSERT INTO ratings_cache(item_key,provider,value,updated) VALUES(?,?,?,?) ON CONFLICT(item_key,provider) DO NOTHING`,
			key, provider, string(raw), updated)
	}
	if err != nil {
		return cacheRow{}, err
	}
	n, err := res.RowsAffected()
	if n == 0 || err != nil {
		return cacheRow{}, err
	}
	return decodeCache(string(raw), updated), nil
}
