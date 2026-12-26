package extras

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("extras", 1, `
CREATE TABLE extras_lists (
	cache_key   TEXT PRIMARY KEY,
	parent_key  INTEGER NOT NULL,
	payload     TEXT NOT NULL,
	updated_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL
);
CREATE INDEX extras_lists_expires ON extras_lists(expires_at);
CREATE INDEX extras_lists_parent ON extras_lists(parent_key);
CREATE TABLE extras_items (
	extra_key   INTEGER PRIMARY KEY,
	parent_key  INTEGER NOT NULL,
	payload     TEXT NOT NULL,
	expires_at  INTEGER NOT NULL
);
CREATE INDEX extras_items_expires ON extras_items(expires_at);
`)
}

// storedExtra is the durable JSON representation of an Extra list entry.
// It carries clip metadata only — never video bytes or resolved signed URLs.
type storedExtra struct {
	Key               core.RatingKey `json:"k,omitempty"`
	ParentKey         core.RatingKey `json:"pk"`
	ParentTitle       string         `json:"pt,omitempty"`
	Title             string         `json:"t"`
	Subtype           string         `json:"st"`
	ExtraType         int            `json:"et"`
	Site              string         `json:"s,omitempty"`
	SiteKey           string         `json:"sk,omitempty"`
	DiscoverKey       string         `json:"dk,omitempty"`
	Language          string         `json:"l,omitempty"`
	Official          bool           `json:"o,omitempty"`
	LegacyPublishedAt int64          `json:"pa,omitempty"`
	PublishedAt       *time.Time     `json:"publishedAt,omitempty"`
	Size              int            `json:"sz,omitempty"`
	DurationMs        int64          `json:"dm,omitempty"`
	Source            string         `json:"src"`
	Container         string         `json:"ct,omitempty"`
	VideoCodec        string         `json:"vc,omitempty"`
	AudioCodec        string         `json:"ac,omitempty"`
	BitrateKbps       int            `json:"br,omitempty"`
	Partial           bool           `json:"partial,omitempty"`
	Identity          string         `json:"id"`
}

func toStoredExtra(e Extra) storedExtra {
	var pub *time.Time
	if !e.PublishedAt.IsZero() {
		utc := e.PublishedAt.UTC()
		pub = &utc
	}
	return storedExtra{
		Key:         e.Key,
		ParentKey:   e.ParentKey,
		ParentTitle: e.ParentTitle,
		Title:       e.Title,
		Subtype:     e.Subtype,
		ExtraType:   e.ExtraType,
		Site:        e.Site,
		SiteKey:     e.SiteKey,
		DiscoverKey: e.DiscoverKey,
		Language:    e.Language,
		Official:    e.Official,
		PublishedAt: pub,
		Size:        e.Size,
		DurationMs:  e.Duration.Milliseconds(),
		Source:      e.Source,
		Container:   e.Container,
		VideoCodec:  e.VideoCodec,
		AudioCodec:  e.AudioCodec,
		BitrateKbps: e.BitrateKbps,
		Identity:    e.identity,
		Partial:     e.partial,
	}
}

func (se storedExtra) toExtra() Extra {
	var pub time.Time
	if se.PublishedAt != nil {
		pub = se.PublishedAt.UTC()
	} else if se.LegacyPublishedAt != 0 {
		pub = time.Unix(se.LegacyPublishedAt, 0).UTC()
	}
	id := se.Identity
	if id == "" {
		if se.Source == SourcePlexDiscover && se.DiscoverKey != "" {
			id = fmt.Sprintf("%d|d|%s", int64(se.ParentKey), se.DiscoverKey)
		} else {
			id = fmt.Sprintf("%d|c|%s|%s", int64(se.ParentKey), strings.ToLower(se.Site), se.SiteKey)
		}
	}
	return Extra{
		Key:         se.Key,
		ParentKey:   se.ParentKey,
		ParentTitle: se.ParentTitle,
		Title:       se.Title,
		Subtype:     se.Subtype,
		ExtraType:   se.ExtraType,
		Site:        se.Site,
		SiteKey:     se.SiteKey,
		DiscoverKey: se.DiscoverKey,
		Language:    se.Language,
		Official:    se.Official,
		PublishedAt: pub,
		Size:        se.Size,
		Duration:    time.Duration(se.DurationMs) * time.Millisecond,
		Source:      se.Source,
		Container:   se.Container,
		VideoCodec:  se.VideoCodec,
		AudioCodec:  se.AudioCodec,
		BitrateKbps: se.BitrateKbps,
		identity:    id,
		partial:     se.Partial,
	}
}

func (s *Service) loadListDB(ctx context.Context, cacheKey string) ([]Extra, time.Time, bool) {
	if s.db == nil {
		return nil, time.Time{}, false
	}
	var payload string
	var expiresAt int64
	err := s.db.QueryRowContext(ctx, `SELECT payload, expires_at FROM extras_lists WHERE cache_key=?`, cacheKey).Scan(&payload, &expiresAt)
	if err != nil {
		return nil, time.Time{}, false
	}
	return s.decodeList(payload, expiresAt)
}

// PrepareCinemaLists batches stored list reads for an already bounded candidate
// set. Opening a list keeps the usual memory cache and cold refresh behavior.
func (s *Service) PrepareCinemaLists(ctx context.Context, parents []core.Title, lang string) func(core.Title) ([]Extra, error) {
	requests := make(map[core.RatingKey]listRequest, len(parents))
	var guids map[core.RatingKey]string
	if discover, ok := s.discover.(*PlexDiscover); ok && s.DiscoverAvailable() && discover.cachedGUID != nil && discover.cachedGUIDs != nil {
		keys := make([]core.RatingKey, len(parents))
		for i, parent := range parents {
			keys[i] = parent.Key
		}
		guids = discover.cachedGUIDs(ctx, keys)
		if guids == nil {
			guids = map[core.RatingKey]string{}
		}
	}
	args := make([]any, 0, len(parents))
	for i := range parents {
		parent := &parents[i]
		req := s.listRequest(ctx, parent, lang, false, guids)
		if req.cacheKey != "" {
			requests[parent.Key] = req
		}
	}
	now := s.now()
	stored := make(map[string]listEntry, len(requests))
	s.mu.Lock()
	for _, req := range requests {
		if entry, ok := s.lists[req.cacheKey]; ok && now.Before(entry.expires) {
			stored[req.cacheKey] = entry
		} else {
			args = append(args, req.cacheKey)
		}
	}
	s.mu.Unlock()
	if disk := s.loadListsDB(ctx, args); disk == nil {
		stored = nil
	} else {
		for key, entry := range disk {
			stored[key] = entry
		}
	}
	return func(parent core.Title) ([]Extra, error) {
		listCtx, cancel := core.WithDetailEnrichment(ctx)
		defer cancel()
		return s.list(listCtx, &parent, lang, requests[parent.Key], stored)
	}
}

func (s *Service) loadListsDB(ctx context.Context, args []any) map[string]listEntry {
	out := make(map[string]listEntry, len(args))
	if s.db == nil || len(args) == 0 {
		return out
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := s.db.QueryContext(ctx, `SELECT cache_key, payload, expires_at FROM extras_lists WHERE cache_key IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil // Let the existing individual lookup retry if needed.
	}
	defer rows.Close()
	for rows.Next() {
		var key, payload string
		var expiresAt int64
		if err := rows.Scan(&key, &payload, &expiresAt); err != nil {
			return nil
		}
		if items, expires, ok := s.decodeList(payload, expiresAt); ok {
			out[key] = listEntry{extras: items, expires: expires}
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

func (s *Service) decodeList(payload string, expiresAt int64) ([]Extra, time.Time, bool) {
	expires := time.Unix(expiresAt, 0).UTC()
	if !s.now().Before(expires) {
		return nil, time.Time{}, false
	}
	var raw []storedExtra
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil, time.Time{}, false
	}
	out := make([]Extra, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.toExtra())
	}
	return out, expires, true
}

func (s *Service) saveListDB(ctx context.Context, cacheKey string, parentKey core.RatingKey, items []Extra, now, expires time.Time) {
	if s.db == nil {
		return
	}
	stored := make([]storedExtra, 0, len(items))
	for _, item := range items {
		stored = append(stored, toStoredExtra(item))
	}
	payload, err := json.Marshal(stored)
	if err != nil {
		s.log.WarnContext(ctx, "Could not encode extras list for storage", "parentKey", parentKey, "err", err)
		return
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.log.WarnContext(ctx, "Could not begin extras cache write", "parentKey", parentKey, "err", err)
		return
	}
	defer tx.Rollback()
	if cacheKey != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO extras_lists(cache_key, parent_key, payload, updated_at, expires_at) VALUES(?,?,?,?,?)
			 ON CONFLICT(cache_key) DO UPDATE SET parent_key=excluded.parent_key, payload=excluded.payload, updated_at=excluded.updated_at, expires_at=excluded.expires_at`,
			cacheKey, int64(parentKey), string(payload), now.Unix(), expires.Unix(),
		); err != nil {
			s.log.WarnContext(ctx, "Could not save extras list", "parentKey", parentKey, "err", err)
			return
		}
	}

	dialect := store.DialectOf(s.db)
	partialTrue, distinct, greatest := "1", "IS NOT", "max"
	if dialect == store.Postgres {
		partialTrue, distinct, greatest = "'true'", "IS DISTINCT FROM", "GREATEST"
	}
	// Complete items omit partial, so the comparison must also match NULL.
	incomingPartial := store.JSONText(dialect, "excluded.payload", "partial") + " = " + partialTrue
	storedComplete := store.JSONText(dialect, "extras_items.payload", "partial") + " " + distinct + " " + partialTrue
	upsertItem := fmt.Sprintf(`INSERT INTO extras_items(extra_key, parent_key, payload, expires_at) VALUES(?,?,?,?)
		 ON CONFLICT(extra_key) DO UPDATE SET
		   payload=CASE WHEN %s AND %s AND extras_items.expires_at > ?
		                THEN extras_items.payload ELSE excluded.payload END,
		   expires_at=%s(extras_items.expires_at, excluded.expires_at)`, incomingPartial, storedComplete, greatest)
	for _, item := range stored {
		if item.Key == 0 || item.Source == SourceClientYouTube {
			continue
		}
		itemJSON, err := json.Marshal(item)
		if err != nil {
			s.log.WarnContext(ctx, "Could not encode extra for storage", "parentKey", parentKey, "extraKey", item.Key, "err", err)
			continue
		}
		if _, err := tx.ExecContext(ctx, upsertItem,
			int64(item.Key), int64(item.ParentKey), string(itemJSON), expires.Unix(), now.Unix(),
		); err != nil {
			s.log.WarnContext(ctx, "Could not save extra", "parentKey", parentKey, "extraKey", item.Key, "err", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		s.log.WarnContext(ctx, "Could not commit extras cache write", "parentKey", parentKey, "err", err)
	}
}

func (s *Service) lookupItemDB(key core.RatingKey) (Extra, bool) {
	if s.db == nil || key == 0 {
		return Extra{}, false
	}
	ctx, cancel := context.WithTimeout(s.themeCtx, 2*time.Second)
	defer cancel()
	var payload string
	var expiresAt int64
	if err := s.db.QueryRowContext(ctx, `SELECT payload, expires_at FROM extras_items WHERE extra_key=? AND expires_at>?`,
		int64(key), s.now().Unix()).Scan(&payload, &expiresAt); err != nil {
		return Extra{}, false
	}
	var item storedExtra
	if err := json.Unmarshal([]byte(payload), &item); err != nil {
		return Extra{}, false
	}
	e := item.toExtra()
	e.Key = key
	e.lookupExpires = time.Unix(expiresAt, 0)
	return e, true
}

// Prune removes expired persisted extras list and item metadata rows.
func (s *Service) Prune(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	cutoff := s.now().Unix()
	var total int64
	for _, q := range []string{
		`DELETE FROM extras_lists WHERE expires_at <= ?`,
		`DELETE FROM extras_items WHERE expires_at <= ?`,
	} {
		res, err := s.db.ExecContext(ctx, q, cutoff)
		if err != nil {
			return total, err
		}
		if n, err := res.RowsAffected(); err == nil {
			total += n
		}
	}
	return total, nil
}
