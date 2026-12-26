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
	// legacy marks a row stored before entries carried their source
	// identity: a plain badge array. Its badges are in entry.Badges with a
	// nil entry.Source. See servable.
	legacy bool
}

func decodeCache(raw string, updated int64) cacheRow {
	row := cacheRow{raw: raw, updated: updated, exists: true}
	var entry cacheEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		return decodeLegacy(row)
	}
	if entry.Source == nil || entry.Badges == nil || (entry.Pending && entry.Certification == nil) {
		return row
	}
	if !validBadges(entry.Badges) {
		return row
	}
	row.entry = entry
	return row
}

// decodeLegacy reads a row stored as a plain badge array, the format used
// before entries recorded their source identity. Such rows are converted
// lazily by their next write; nothing rewrites the table.
func decodeLegacy(row cacheRow) cacheRow {
	var badges []Badge
	if json.Unmarshal([]byte(row.raw), &badges) != nil || badges == nil || !validBadges(badges) {
		return row
	}
	row.entry.Badges = badges
	row.legacy = true
	return row
}

func validBadges(badges []Badge) bool {
	for _, badge := range badges {
		if badge.Source == "" || badge.Scale <= 0 || !valid(badge.Value, badge.Scale) {
			return false
		}
	}
	return true
}

func (r cacheRow) within(cfg Settings, now time.Time) bool {
	return now.Sub(time.Unix(r.updated, 0)) <= time.Duration(cfg.CacheHours)*time.Hour
}

// fresh reports whether the row answers a lookup for source: it carries the
// same identity and is inside the cache interval. A lookup replaces
// anything that is not fresh, which is also how legacy rows are converted.
func (r cacheRow) fresh(cfg Settings, source sourceFingerprint, now time.Time) bool {
	return r.entry.Source != nil && *r.entry.Source == source && r.within(cfg, now)
}

// servable reports whether the row's badges may be shown. A legacy row has
// no stored identity; its item key is the identity it was looked up under,
// so it is shown for the cache interval measured from its stored
// timestamp, exactly as before identities were recorded. Once that
// interval passes it is expired like any other row, and opening the title
// queues the lookup that rewrites it with its identity. It is never fresh,
// so any earlier lookup (an owner recheck, the scheduled pass) rewrites it
// too.
func (r cacheRow) servable(cfg Settings, source sourceFingerprint, now time.Time) bool {
	return r.fresh(cfg, source, now) || (r.legacy && r.within(cfg, now))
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
