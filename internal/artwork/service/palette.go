package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // TMDB backdrops are JPEG
	_ "image/png"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/lru"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Historical migration namespace and table names preserve existing cached palettes.
	store.Register("plex", 1, `CREATE TABLE plex_ultrablur (
		key          INTEGER PRIMARY KEY,
		backdrop     TEXT    NOT NULL,
		top_left     TEXT    NOT NULL,
		top_right    TEXT    NOT NULL,
		bottom_right TEXT    NOT NULL,
		bottom_left  TEXT    NOT NULL,
		computed_at  INTEGER NOT NULL
	)`)
	store.Register("plex", 3, `CREATE TABLE plex_ultrablur_sources (
		key          INTEGER NOT NULL,
		backdrop     TEXT    NOT NULL,
		top_left     TEXT    NOT NULL,
		top_right    TEXT    NOT NULL,
		bottom_right TEXT    NOT NULL,
		bottom_left  TEXT    NOT NULL,
		computed_at  INTEGER NOT NULL,
		PRIMARY KEY (key, backdrop)
	);
	INSERT INTO plex_ultrablur_sources
		SELECT key, backdrop, top_left, top_right, bottom_right, bottom_left, computed_at FROM plex_ultrablur;
	DROP TABLE plex_ultrablur;
	ALTER TABLE plex_ultrablur_sources RENAME TO plex_ultrablur;`)
}

const (
	ultraBlurImageSize   = "w300"
	ultraBlurEntries     = 50000 // titles in memory
	ultraBlurSources     = 4     // paths per title in memory and on disk
	ultraBlurRetry       = time.Hour
	ultraBlurTimeout     = 30 * time.Second
	ultraBlurWorkers     = 2
	ultraBlurQueueLen    = 512
	ultraBlurPreloadMax  = 500 // keys per batched DB lookup
	ultraBlurDBQueryTime = 2 * time.Second
)

type ultraBlurEntry struct {
	path     string
	colors   *Palette // nil after a failure
	failedAt time.Time
}

type PaletteCache struct {
	db      *sql.DB // optional
	submit  func(string, func(context.Context)) bool
	now     func() time.Time
	log     *slog.Logger
	compute func(ctx context.Context, key core.RatingKey, path string) (Palette, error)

	mu    sync.Mutex
	items *lru.Cache[core.RatingKey, []ultraBlurEntry]
	// persist reports whether key's colours may be written; nil writes
	// all. Titles with no stored row keep theirs in the memory cache only.
	persist func(context.Context, core.RatingKey) bool
}

// PersistFor limits database writes to keys persist accepts. Call before
// serving.
func (c *PaletteCache) PersistFor(persist func(context.Context, core.RatingKey) bool) {
	if c != nil {
		c.mu.Lock()
		c.persist = persist
		c.mu.Unlock()
	}
}

func NewPaletteCache(db *sql.DB, submit func(string, func(context.Context)) bool, now func() time.Time, log *slog.Logger, compute func(context.Context, core.RatingKey, string) (Palette, error)) *PaletteCache {
	return &PaletteCache{db: db, submit: submit, now: now, log: log, compute: compute, items: lru.New(lru.Options[core.RatingKey, []ultraBlurEntry]{MaxEntries: ultraBlurEntries})}
}

// lookup returns the colours of key's backdrop path, or nil when they are
// not known yet (scheduling their computation).
func (c *PaletteCache) Lookup(key core.RatingKey, path string) *Palette {
	if path == "" || key == 0 {
		return nil
	}
	c.mu.Lock()
	entries, _ := c.items.Peek(key)
	if i := palettePathIndex(entries, path); i >= 0 {
		entry := entries[i]
		// Keep the most recently requested sources at the front.
		copy(entries[1:i+1], entries[:i])
		entries[0] = entry
		c.items.Get(key)
		if entry.colors != nil {
			colors := *entry.colors
			c.mu.Unlock()
			return &colors
		}
		if c.now().Sub(entry.failedAt) < ultraBlurRetry {
			c.mu.Unlock()
			return nil
		}
	}
	c.mu.Unlock()
	c.schedule(key, path)
	return nil
}

func (c *PaletteCache) schedule(key core.RatingKey, path string) {
	c.submit(paletteTitleKey(key)+":"+path, func(ctx context.Context) {
		if colors, ok := c.loadOne(ctx, key, path); ok {
			c.set(key, path, &colors)
			return
		}
		cctx, cancel := context.WithTimeout(ctx, ultraBlurTimeout)
		defer cancel()
		colors, err := c.compute(cctx, key, path)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.log.Debug("ultrablur compute failed", "key", key, "path", path, "err", err)
			c.set(key, path, nil)
			return
		}
		c.set(key, path, &colors)
		c.mu.Lock()
		persist := c.persist
		c.mu.Unlock()
		if persist == nil || persist(ctx, key) {
			c.save(ctx, key, path, colors)
		}
	})
}

func paletteTitleKey(key core.RatingKey) string {
	return "ultrablur:" + strconv.FormatInt(int64(key), 10)
}

func palettePathIndex(entries []ultraBlurEntry, path string) int {
	return slices.IndexFunc(entries, func(entry ultraBlurEntry) bool { return entry.path == path })
}

func (c *PaletteCache) set(key core.RatingKey, path string, colors *Palette) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(key, path, colors)
}

func (c *PaletteCache) setLocked(key core.RatingKey, path string, colors *Palette) {
	entry := ultraBlurEntry{path: path, colors: colors}
	if colors == nil {
		entry.failedAt = c.now()
	}
	entries, _ := c.items.Peek(key)
	i := palettePathIndex(entries, path)
	if i < 0 {
		if len(entries) < ultraBlurSources {
			entries = append(entries, ultraBlurEntry{})
		}
		i = len(entries) - 1
	}
	copy(entries[1:i+1], entries[:i])
	entries[0] = entry
	c.items.Add(key, entries)
}

// PaletteWant is one item a listing is about to render.
type PaletteWant = frontend.ArtworkPaletteWant

// Preload fills the memory cache from saved palettes using bounded queries
// under one deadline, so a listing can render them after a restart.
func (c *PaletteCache) Preload(ctx context.Context, wants []PaletteWant) {
	if c.db == nil || len(wants) == 0 {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, ultraBlurDBQueryTime)
	defer cancel()
	for batch := range slices.Chunk(wants, ultraBlurPreloadMax) {
		if qctx.Err() != nil {
			return
		}
		if err := c.preloadBatch(qctx, batch); err != nil {
			if ctx.Err() == nil {
				c.log.Debug("ultrablur preload", "err", err)
			}
			return
		}
	}
}

func (c *PaletteCache) preloadBatch(ctx context.Context, wants []PaletteWant) error {
	missing := make(map[PaletteWant]struct{}, len(wants))
	args := make([]any, 0, len(wants))
	keys := make(map[core.RatingKey]struct{}, len(wants))
	c.mu.Lock()
	for _, w := range wants {
		if w.Path == "" || w.Key == 0 {
			continue
		}
		entries, _ := c.items.Peek(w.Key)
		if palettePathIndex(entries, w.Path) >= 0 {
			continue
		}
		missing[w] = struct{}{}
		if _, ok := keys[w.Key]; !ok {
			keys[w.Key] = struct{}{}
			args = append(args, int64(w.Key))
		}
	}
	c.mu.Unlock()
	if len(args) == 0 {
		return nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT key, backdrop, top_left, top_right, bottom_right, bottom_left FROM plex_ultrablur WHERE key IN (`+placeholders(len(args))+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k int64
		var path string
		var colors Palette
		if err := rows.Scan(&k, &path, &colors.TopLeft, &colors.TopRight, &colors.BottomRight, &colors.BottomLeft); err != nil {
			return err
		}
		key := core.RatingKey(k)
		if _, ok := missing[PaletteWant{Key: key, Path: path}]; ok {
			c.mu.Lock()
			entries, _ := c.items.Peek(key)
			if palettePathIndex(entries, path) < 0 {
				c.setLocked(key, path, &colors)
			}
			c.mu.Unlock()
		}
	}
	return rows.Err()
}

func placeholders(n int) string {
	return store.Placeholders(n)
}

func (c *PaletteCache) loadOne(ctx context.Context, key core.RatingKey, path string) (Palette, bool) {
	var u Palette
	if c.db == nil {
		return u, false
	}
	qctx, cancel := context.WithTimeout(ctx, ultraBlurDBQueryTime)
	defer cancel()
	err := c.db.QueryRowContext(qctx, `SELECT top_left, top_right, bottom_right, bottom_left FROM plex_ultrablur WHERE key = ? AND backdrop = ?`, int64(key), path).
		Scan(&u.TopLeft, &u.TopRight, &u.BottomRight, &u.BottomLeft)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			c.log.Debug("ultrablur load", "key", key, "err", err)
		}
		return u, false
	}
	return u, true
}

func (c *PaletteCache) save(ctx context.Context, key core.RatingKey, path string, u Palette) {
	if c.db == nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, ultraBlurDBQueryTime)
	defer cancel()
	if err := c.saveSource(qctx, key, path, u); err != nil && ctx.Err() == nil {
		c.log.Warn("ultrablur save", "key", key, "err", err)
	}
}

func (c *PaletteCache) saveSource(ctx context.Context, key core.RatingKey, path string, u Palette) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(c.db), tx, paletteTitleKey(key)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plex_ultrablur (key, backdrop, top_left, top_right, bottom_right, bottom_left, computed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(key, backdrop) DO UPDATE SET top_left = excluded.top_left, top_right = excluded.top_right,
			bottom_right = excluded.bottom_right, bottom_left = excluded.bottom_left, computed_at = excluded.computed_at`,
		int64(key), path, u.TopLeft, u.TopRight, u.BottomRight, u.BottomLeft, c.now().UnixNano()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plex_ultrablur WHERE key = ? AND backdrop NOT IN (
		SELECT backdrop FROM plex_ultrablur WHERE key = ?
		ORDER BY (backdrop = ?) DESC, computed_at DESC, backdrop LIMIT ?
	)`, int64(key), int64(key), path, ultraBlurSources); err != nil {
		return err
	}
	return tx.Commit()
}

// CollectionArt is generated collection artwork. Smart-collection UltraBlur
// colours come from that image when it exists.
type CollectionArt = frontend.ArtworkCollectionArt

// ComputeItemPalette derives UltraBlur colours for one catalogue item.
// A smart collection uses its generated art (custom collection art) when the
// lookup returns bytes; every other item uses the backdrop path.
func ComputeItemPalette(ctx context.Context, cache frontend.ArtworkImageCache, imageURL core.ImageURLFunc, key core.RatingKey, path string, now time.Time, art CollectionArt) (Palette, error) {
	if key.Kind() == core.KindSmart && art != nil {
		if data, _, ok, err := art.CollectionArtwork(ctx, &core.User{ID: 1, IsOwner: true}, key, "art", 300); err == nil && ok && len(data) > 0 {
			decoded, decErr := kitimages.DecodeRaster(data)
			if decErr != nil {
				return Palette{}, fmt.Errorf("decode collection art %d: %w", key, decErr)
			}
			return PaletteFromImage(decoded)
		}
	}
	return ComputePalette(ctx, cache, imageURL, path, now)
}

// ComputePalette fetches a backdrop's small variant through the artwork
// cache and derives its corner colours.
func ComputePalette(ctx context.Context, cache frontend.ArtworkImageCache, imageURL core.ImageURLFunc, path string, now time.Time) (Palette, error) {
	remote, backed := cache.(*RemoteCache)
	if cache == nil || backed && remote == nil {
		return Palette{}, core.ErrNotAvailable
	}
	// The artwork cache finishes a fetch even if its first caller goes
	// away (others may be waiting on it), so wait here with ctx: shutdown
	// must not block on a slow CDN.
	type result struct {
		img *RemoteImage
		err error
	}
	ch := make(chan result, 1)
	go func() {
		if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
			if remote == nil || remote.store == nil {
				ch <- result{err: core.ErrNotAvailable}
				return
			}
			data, _, err := remote.store.GetUntrustedURL(ctx, path)
			ch <- result{img: &RemoteImage{Data: data}, err: err}
			return
		}
		img, err := cache.Get(artwork.WithArtworkRole(ctx, "backdrop"), imageURL(path, ultraBlurImageSize), now)
		ch <- result{img, err}
	}()
	var img *RemoteImage
	select {
	case r := <-ch:
		if r.err != nil {
			return Palette{}, r.err
		}
		img = r.img
	case <-ctx.Done():
		return Palette{}, ctx.Err()
	}
	decoded, err := kitimages.DecodeRaster(img.Data)
	if err != nil {
		return Palette{}, fmt.Errorf("decode %s: %w", path, err)
	}
	palette, err := PaletteFromImage(decoded)
	if err == nil && remote != nil && remote.store != nil {
		remote.store.RememberPalette(ctx, img.Data, palette)
	}
	return palette, err
}

// PaletteFromImage averages each quadrant of img and tones the averages
// like PMS's UltraBlur palette.
func PaletteFromImage(img image.Image) (Palette, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 2 || h < 2 {
		return Palette{}, errors.New("image too small")
	}
	type rect struct{ x0, y0, x1, y1 int }
	quads := [4]rect{
		{0, 0, w / 2, h / 2}, // top left
		{w / 2, 0, w, h / 2}, // top right
		{w / 2, h / 2, w, h}, // bottom right
		{0, h / 2, w / 2, h}, // bottom left
	}
	var hex [4]string
	for i, q := range quads {
		var r, g, bl, n float64
		for y := q.y0; y < q.y1; y++ {
			for x := q.x0; x < q.x1; x++ {
				cr, cg, cb, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
				r += float64(cr)
				g += float64(cg)
				bl += float64(cb)
				n++
			}
		}
		// RGBA() is 16-bit per channel.
		hex[i] = ultraBlurTone(r/n/257, g/n/257, bl/n/257)
	}
	return Palette{TopLeft: hex[0], TopRight: hex[1], BottomRight: hex[2], BottomLeft: hex[3]}, nil
}

// ultraBlurTone maps an average colour (0-255 channels) into the range PMS's
// UltraBlur colours occupy: lightness compressed to roughly 0.10-0.45 and
// saturation lifted, keeping the hue. Near-grey averages stay near grey.
func ultraBlurTone(r, g, b float64) string {
	h, s, l := rgbToHSL(r/255, g/255, b/255)
	l = 0.10 + 0.35*l
	if s > 0.03 {
		s = math.Min(1, s*1.4+0.15)
	}
	rr, gg, bb := hslToRGB(h, s, l)
	return fmt.Sprintf("%02x%02x%02x", clampByte(rr*255), clampByte(gg*255), clampByte(bb*255))
}

func clampByte(v float64) int {
	return int(math.Max(0, math.Min(255, math.Round(v))))
}

// rgbToHSL converts 0-1 channels to hue (0-360), saturation and lightness.
func rgbToHSL(r, g, b float64) (h, s, l float64) {
	mx := math.Max(r, math.Max(g, b))
	mn := math.Min(r, math.Min(g, b))
	l = (mx + mn) / 2
	if mx == mn {
		return 0, 0, l
	}
	d := mx - mn
	s = d / (1 - math.Abs(2*l-1))
	switch mx {
	case r:
		h = math.Mod((g-b)/d, 6)
	case g:
		h = (b-r)/d + 2
	default:
		h = (r-g)/d + 4
	}
	h *= 60
	if h < 0 {
		h += 360
	}
	return h, s, l
}

func hslToRGB(h, s, l float64) (r, g, b float64) {
	c := (1 - math.Abs(2*l-1)) * s
	x := c * (1 - math.Abs(math.Mod(h/60, 2)-1))
	m := l - c/2
	switch {
	case h < 60:
		r, g, b = c, x, 0
	case h < 120:
		r, g, b = x, c, 0
	case h < 180:
		r, g, b = 0, c, x
	case h < 240:
		r, g, b = 0, x, c
	case h < 300:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	return r + m, g + m, b + m
}
