package catalog

import (
	"context"
	"github.com/braedonsaunders/ether/internal/store"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// listMirrorEvery is how often a related list's already stored summaries are
// saved again. The catalogue refresh keeps stored rows current; this only
// carries TMDB's list-time popularity and threshold changes into them.
const listMirrorEvery = 24 * time.Hour

// listMirrorMax bounds the remembered list stamps.
const listMirrorMax = 4096

// mirrorListSummaries publishes summaries in memory and batches the source
// refresh behind the read. Neither missing nor known items write on this path.
// Full details and mirror facts still take precedence when already present.
//
// browsable is how the titles are saved: search results join the browsable
// set, so for them a stored row that is not browsable yet counts as missing.
func (c *Catalog) mirrorListSummaries(ctx context.Context, list string, titles []core.Title, browsable bool) error {
	if len(titles) == 0 {
		return nil
	}
	c.rememberListSummaries(titles)
	stored, err := c.storedKeys(ctx, titles, browsable)
	if err != nil {
		return err
	}
	var missing []core.Title
	for _, t := range titles {
		if !stored[t.Key] {
			missing = append(missing, t)
		}
	}
	save := func(ctx context.Context, titles []core.Title) error {
		return c.upsertSummaryBatch(ctx, titles, browsable, true)
	}
	if len(missing) == 0 && !c.listMirrorDue(list) {
		return nil
	}
	all := append([]core.Title(nil), titles...)
	_ = c.hydrate(ctx, "list:"+list, 0, func(ctx context.Context) error {
		if err := save(ctx, all); err != nil {
			return err
		}
		c.stampListMirrored(list)
		return nil
	})
	return nil
}

// storedKeys reports which of titles have a catalogue row (a browsable one
// when browsable is set).
func (c *Catalog) storedKeys(ctx context.Context, titles []core.Title, browsable bool) (map[core.RatingKey]bool, error) {
	cond := ""
	if browsable {
		cond = " AND browsable=1"
	}
	out := make(map[core.RatingKey]bool, len(titles))
	const batch = 200
	for chunk := range store.Chunks(titles, batch) {
		part := chunk
		args := make([]any, len(part))
		for i := range part {
			args[i] = int64(part[i].Key)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE key IN (`+placeholders(len(args))+`)`+cond, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			out[core.RatingKey(key)] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// listMirrorDue reports whether a list's stored summaries are due to be saved
// again. A list first seen by this process starts its period now: the stamps
// live in memory, and treating every list as due after a restart rewrote each
// detail page's lists on its first view.
func (c *Catalog) listMirrorDue(list string) bool {
	c.personMu.Lock()
	defer c.personMu.Unlock()
	at, ok := c.listMirrored[list]
	if !ok {
		if len(c.listMirrored) >= listMirrorMax {
			c.listMirrored = map[string]time.Time{}
		}
		c.listMirrored[list] = c.now()
		return false
	}
	return c.now().Sub(at) >= listMirrorEvery
}

func (c *Catalog) stampListMirrored(list string) {
	c.personMu.Lock()
	defer c.personMu.Unlock()
	if len(c.listMirrored) >= listMirrorMax {
		c.listMirrored = map[string]time.Time{}
	}
	c.listMirrored[list] = c.now()
}

// saveCollection records the last successful provider fetch, including names
// and artwork that have stayed the same since the previous refresh.
func (c *Catalog) saveCollection(ctx context.Context, id int64, name, summary, poster, backdrop string) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO catalog_collections(tmdb_id,name,summary,poster,backdrop,fetched_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(tmdb_id) DO UPDATE SET name=excluded.name,summary=excluded.summary,poster=excluded.poster,backdrop=excluded.backdrop,fetched_at=excluded.fetched_at`,
		id, name, summary, poster, backdrop, c.now().Unix())
	return err
}
