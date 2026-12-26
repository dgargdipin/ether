package newznab

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const searchCachePartsMarker = "parts:"

// The aggregate reads the parts in the same statement snapshot as the parent,
// including when another node refreshes the answer. Both engines support this
// spelling. Only the exceptional oversized answer needs the subquery.
const searchCacheResultsSQL = `CASE WHEN results='parts:' THEN
	(SELECT string_agg(data,'' ORDER BY part) FROM newznab_cache_parts WHERE cache_key=newznab_cache.cache_key)
	ELSE results END`

// Search responses are already bounded by their source parser. Preserve their
// decoded size during compaction, including valid rows from older versions.
const maxSearchCacheDecoded = math.MaxInt - 1

func init() {
	// Version 14 formerly deleted oversized rows. Upgrades from before that
	// version must leave them available for the compaction below.
	store.Register("newznab", 14, "SELECT 1;")
	// The old v15 callback could finish without creating the parts table.
	// Run the repair at v16 so databases that recorded v15 also get it.
	store.Register("newznab", 15, "SELECT 1;")
	store.Register("newznab", 16, "SELECT 1;")
	store.RegisterApply("newznab", 16, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE newznab_cache_parts (
	cache_key TEXT NOT NULL REFERENCES newznab_cache(cache_key) ON DELETE CASCADE,
	part INTEGER NOT NULL,
	data TEXT NOT NULL,
	PRIMARY KEY (cache_key, part)
);`); err != nil {
			return err
		}
		return compactStoredSearchCache(ctx, tx)
	})
}

// Omit empty fields that core.Release includes in its public JSON. Keep rank,
// identity, file selection, feed, and fetch evidence in their original form.
type cachedRelease struct {
	*core.Release
	PubDate    time.Time `json:"pubDate,omitzero"`
	UsenetDate time.Time `json:"usenetDate,omitzero"`
	TitleIDs   core.IDs  `json:"titleIds,omitzero"`
	Score      float64   `json:"score,omitempty"`
}

func marshalSearchCache(doc cachedResults) ([]byte, error) {
	releases := make([]json.RawMessage, 0, len(doc.Releases))
	var origins map[string]*core.ReleaseOrigin
	seen := make(map[string]bool, len(doc.Releases))
	for i := range doc.Releases {
		r := &doc.Releases[i]
		raw, err := json.Marshal(cachedRelease{r, r.PubDate, r.UsenetDate, r.TitleIDs, r.Score})
		if err != nil {
			return nil, err
		}
		key := string(raw)
		// A shared GUID can still carry different selection evidence or
		// a different stream. Collapse only identical stored releases.
		if !seen[key] {
			seen[key] = true
			origin := r.Origin
			if origin == nil && len(doc.Origins) != 0 {
				origin = doc.releaseOrigin(i)
			}
			if origin != nil {
				// Several rows can share a release ID. Keep the label with
				// the emitted row, including after compaction removes copies.
				if origins == nil {
					origins = make(map[string]*core.ReleaseOrigin)
				}
				origins[cacheOriginKey(len(releases))] = origin
			}
			releases = append(releases, raw)
		}
	}
	return json.Marshal(struct {
		Format        int                            `json:"format"`
		Identity      string                         `json:"identity,omitempty"`
		Releases      []json.RawMessage              `json:"releases"`
		PrivateHashes []string                       `json:"privateHashes,omitempty"`
		Count         int                            `json:"count,omitempty"`
		Origins       map[string]*core.ReleaseOrigin `json:"origins,omitempty"`
	}{doc.Format, doc.Identity, releases, doc.PrivateHashes, len(doc.Releases), origins})
}

func packSearchCache(raw []byte) string {
	return store.PackJSONText(raw, math.MaxInt, maxSearchCacheDecoded)
}

// Profiles, client capabilities, episode coordinates, and listing categories
// can all change the order. Keep the full answer and bound each physical row,
// so a restart never loses the choices a later rank or listing needs.
func insertSearchCacheParts(ctx context.Context, tx *sql.Tx, key, packed string) error {
	for part := 0; packed != ""; part++ {
		end := min(len(packed), searchCacheRowLimit)
		// TEXT segments must each remain valid UTF-8 for PostgreSQL. Packed
		// gzip is ASCII, but incompressible documents can stay plain JSON.
		for end < len(packed) && packed[end]&0xc0 == 0x80 {
			end--
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_cache_parts(cache_key,part,data) VALUES(?,?,?)`,
			key, part, packed[:end]); err != nil {
			return err
		}
		packed = packed[end:]
	}
	return nil
}

func compactStoredSearchCache(ctx context.Context, tx *sql.Tx) error {
	update, err := tx.PrepareContext(ctx, `UPDATE newznab_cache SET results=? WHERE cache_key=?`)
	if err != nil {
		return err
	}
	defer update.Close()

	var after string
	for {
		type row struct{ key, raw string }
		var batch []row
		rows, err := tx.QueryContext(ctx, `SELECT cache_key,results FROM newznab_cache
			WHERE cache_key>? AND octet_length(results)>? ORDER BY cache_key LIMIT 8`, after, searchCacheRowLimit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var item row
			if err = rows.Scan(&item.key, &item.raw); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, item)
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		after = batch[len(batch)-1].key
		for _, item := range batch {
			// Untokenized arrays may contain credentials. The existing
			// legacy purge handles them. Never copy them to the parts table.
			raw, err := store.UnpackJSONText(item.raw, maxSearchCacheDecoded)
			if err != nil || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
				continue
			}
			var doc cachedResults
			if json.Unmarshal(raw, &doc) != nil || doc.Format != cacheFormat {
				continue
			}
			data, err := marshalSearchCache(doc)
			if err != nil {
				return err
			}
			packed := packSearchCache(data)
			if len(packed) > searchCacheRowLimit {
				if err := insertSearchCacheParts(ctx, tx, item.key, packed); err != nil {
					return err
				}
				packed = searchCachePartsMarker
			}
			if _, err = update.ExecContext(ctx, packed, item.key); err != nil {
				return err
			}
		}
	}
}
