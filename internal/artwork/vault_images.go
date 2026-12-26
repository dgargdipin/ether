package artwork

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"strconv"
	"strings"
	"time"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/store"
)

const tmdbMasterPrefix = "tmdb-master/"

type artworkRoleKey struct{}
type keptArtworkKey struct{}
type cachedArtworkKey struct{}

// CachedArtworkOnly allows metadata work to use artwork a client has loaded.
func CachedArtworkOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, cachedArtworkKey{}, true)
}

// IsCachedArtworkOnly reports whether ctx restricts reads to already-cached
// artwork (for example background blurhash/palette computation during listing).
func IsCachedArtworkOnly(ctx context.Context) bool {
	return ctx != nil && ctx.Value(cachedArtworkKey{}) == true
}

func (im *Images) cachedArtworkOnly(ctx context.Context) bool {
	return im.vault != nil && ctx.Value(cachedArtworkKey{}) == true
}

// WithArtworkRole selects a working master for a TMDB image independently of
// the rendition requested by the client.
func WithArtworkRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, artworkRoleKey{}, role)
}

func WithKeptArtwork(ctx context.Context) context.Context {
	return context.WithValue(ctx, keptArtworkKey{}, true)
}

func artworkKey(key string) string {
	sum := sha1.Sum([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (im *Images) master(ctx context.Context, path, size string) ([]byte, string, error) {
	if im.vault == nil {
		return im.getImmutableURL(ctx, size+path, im.o.HTTPClient, im.o.ImageURL(path, size))
	}
	role, _ := ctx.Value(artworkRoleKey{}).(string)
	var masterSize string
	switch role {
	case "backdrop", "art", "banner":
		masterSize = "w1280"
	case "still", "logo", "person", "profile":
		masterSize = "w500"
	case "poster", "thumb":
		masterSize = "w780"
	default:
		// Legacy callers supply only a CDN size. Requests for a landscape
		// master can still use the larger working size on first access.
		masterSize = "w780"
		if size == "w1280" || size == "original" {
			masterSize = "w1280"
		}
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(size, "w"), "h"))
	// A working master cached before this change may contain any CDN
	// rendition. Only the size-specific cache keys guarantee provenance.
	masterWidth, _ := strconv.Atoi(masterSize[1:])
	sourceSize := masterSize
	stockPoster := kitimages.HasPosterRenderSource(ctx) && strings.HasPrefix(size, "w")
	switch {
	case stockPoster:
		sourceSize = size
	case strings.HasPrefix(size, "h"):
		sourceSize = "original"
	case size == "original" || n > masterWidth:
		sourceSize = size
	}
	legacyKey := tmdbMasterPrefix + path
	readSource := func(ctx context.Context, size string) ([]byte, string, error) {
		return im.getImmutableURL(ctx, size+path, im.o.HTTPClient, im.o.ImageURL(path, size))
	}
	cacheOnly := CachedArtworkOnly(ctx)

	resolve := func(data []byte, ct string) ([]byte, string, error) {
		pixels := rasterWidth(data)
		if !stockPoster && (role == "poster" || role == "thumb") && sourceSize != "original" && n > 0 &&
			pixels > 0 && pixels < n && !im.cachedArtworkOnly(ctx) {
			if original, originalType, err := readSource(ctx, "original"); err == nil && rasterWidth(original) > pixels {
				data, ct = original, originalType
			} else if err != nil {
				kitimages.MarkNoStore(ctx)
			}
		}
		return fitTMDBSource(ctx, im, data, ct, size, n)
	}
	if data, ct, err := readSource(cacheOnly, sourceSize); err == nil {
		return resolve(data, ct)
	}
	var legacy []byte
	var legacyType string
	if sourceSize == masterSize || im.cachedArtworkOnly(ctx) {
		legacy, legacyType, _ = im.getImmutableURL(cacheOnly, legacyKey, im.o.HTTPClient, im.o.ImageURL(path, masterSize))
	}
	if len(legacy) > 0 && sourceSize == masterSize {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(legacy))
		if err == nil && cfg.Width >= n {
			return fitTMDBSource(ctx, im, legacy, legacyType, size, n)
		}
	}
	if im.cachedArtworkOnly(ctx) {
		return cachedTMDBFallback(legacy, legacyType, readSource, cacheOnly, stockPoster)
	}
	data, ct, err := readSource(ctx, sourceSize)
	if err != nil && ctx.Err() == nil {
		// Keep working artwork available offline and revalidate the response
		// so a temporary provider failure cannot pin a small rendition.
		if len(legacy) == 0 && sourceSize != masterSize {
			legacy, legacyType, _ = im.getImmutableURL(cacheOnly, legacyKey, im.o.HTTPClient, im.o.ImageURL(path, masterSize))
		}
		legacy, legacyType, _ = cachedTMDBFallback(legacy, legacyType, readSource, cacheOnly, stockPoster)
		if len(legacy) == 0 && sourceSize != masterSize {
			legacy, legacyType, _ = readSource(ctx, masterSize)
		}
		if len(legacy) > 0 {
			kitimages.MarkNoStore(ctx)
			data, ct, err = legacy, legacyType, nil
		}
	}
	if err != nil {
		return nil, "", err
	}
	return resolve(data, ct)
}

// Imported artwork has provenance under its CDN key. Probe these entries
// only for an offline read or a failed upgrade, without rewriting their keys.
func cachedTMDBFallback(data []byte, ct string, read func(context.Context, string) ([]byte, string, error), ctx context.Context, preferStock bool) ([]byte, string, error) {
	if len(data) > 0 {
		return data, ct, nil
	}
	sizes := [...]string{"original", "w1280", "w780", "w500", "h632", "w342", "w300", "w185", "w154", "w92"}
	if preferStock {
		sizes = [...]string{"w500", "w342", "w780", "w300", "w185", "w154", "w92", "w1280", "h632", "original"}
	}
	for _, size := range sizes {
		if data, ct, err := read(ctx, size); err == nil {
			return data, ct, nil
		}
	}
	return nil, "", ErrNotFound
}

func fitTMDBSource(ctx context.Context, im *Images, data []byte, ct, size string, n int) ([]byte, string, error) {
	if im.cachedArtworkOnly(ctx) || kitimages.HasRasterFit(ctx) || n <= 0 {
		return data, ct, nil
	}
	t := kitimages.RasterTransform{Fit: true}
	if size[0] == 'h' {
		t.Height = n
	} else {
		t.Width = n
	}
	return kitimages.RasterVariant(ctx, im, data, ct, t)
}

// Bucket only applies in the production vault. Exact-fit is retained for
// explicit covers so that rounding never changes their crop aspect ratio.
func (im *Images) Bucket(width int) int {
	if im == nil || im.vault == nil || width <= 0 {
		return width
	}
	for _, bound := range [...]int{92, 154, 185, 300, 342, 500, 780, 1000, 1280, 1600, 1920, 2560, 3200, 4000} {
		if width <= bound {
			return bound
		}
	}
	return width
}

// BucketForRole keeps explicitly sized portraits at the device's requested size.
func (im *Images) BucketForRole(ctx context.Context, width int) int {
	if ctx.Value(artworkRoleKey{}) == "person" {
		return width
	}
	return im.Bucket(width)
}

func (im *Images) vaultRead(key string) ([]byte, string, time.Time, bool) {
	ctx, cancel := context.WithTimeout(im.bgCtx, 5*time.Second)
	defer cancel()
	return im.vault.read(ctx, artworkKey(key))
}

func (im *Images) recordVaultUse(ctx context.Context, key string) {
	if im.vault == nil || !im.vault.ready.Load() {
		return
	}
	hash := artworkKey(key)
	if kept, _ := ctx.Value(keptArtworkKey{}).(bool); kept {
		if im.vault.queue.promote(hash) {
			return
		}
		// The vault loop writes it with its next pass; a full queue drops it
		// and the next request for this image asks again.
		select {
		case im.vault.keeps <- hash:
			im.vault.markDirty()
		default:
		}
		return
	}
	select {
	case im.vault.touches <- hash:
		im.vault.markDirty()
	default:
	}
}

// variantContext marks a variant of kept source artwork as kept. digest is
// the SHA-256 of the source bytes.
func (im *Images) variantContext(ctx context.Context, digest [32]byte) context.Context {
	if im.vault == nil || ctx.Value(keptArtworkKey{}) == true {
		return ctx
	}
	var exists int
	err := im.vault.db.QueryRowContext(ctx, `SELECT 1 FROM artwork_entries WHERE node=? AND digest=? AND kept=1 LIMIT 1`, im.vault.node, hex.EncodeToString(digest[:])).Scan(&exists)
	if err == nil {
		return WithKeptArtwork(ctx)
	}
	return ctx
}

func (im *Images) ArtworkStorage(ctx context.Context) (ArtworkStorage, error) {
	if im == nil || im.vault == nil {
		return ArtworkStorage{}, errors.New("artwork storage unavailable")
	}
	return im.vault.stats(ctx)
}

func (im *Images) SetArtworkBudget(ctx context.Context, fixed int64) error {
	if im == nil || im.vault == nil || im.vault.locked || fixed < 0 || fixed > 1<<50 {
		return errors.New("artwork budget unavailable")
	}
	v := im.vault
	_, err := v.db.ExecContext(ctx, `INSERT INTO artwork_budget(node,bytes) VALUES(?,?)
ON CONFLICT(node) DO UPDATE SET bytes=excluded.bytes`, v.node, fixed)
	if err != nil {
		return err
	}
	v.updateBudget(ctx)
	v.signal()
	return nil
}

func (im *Images) ClearWorkingArtwork(ctx context.Context) error {
	if im == nil || im.vault == nil {
		return errors.New("artwork storage unavailable")
	}
	v := im.vault
	v.writeMu.Lock()
	v.queue.discard(func(w *packWrite) bool { return !w.kept.Load() })
	if v.active != nil {
		_ = v.active.Close()
		v.active, v.activeName, v.end, v.activeEntries = nil, "", 0, 0
	}
	_, err := v.db.ExecContext(ctx, `DELETE FROM artwork_entries WHERE node=? AND kept=0`, v.node)
	v.writeMu.Unlock()
	if err != nil {
		return err
	}
	im.mu.Lock()
	im.items.Clear()
	im.mu.Unlock()
	v.signal()
	return nil
}

func (im *Images) writeVaultEntry(ctx context.Context, key string, raw []byte, ct string) {
	kept, _ := ctx.Value(keptArtworkKey{}).(bool)
	w := &packWrite{key: artworkKey(key), raw: raw, ct: ct, used: im.now()}
	w.kept.Store(kept)
	if !im.vault.queue.enqueue(w) && ctx.Err() == nil {
		im.log.Debug("artwork write queue full or closed")
	}
}

func (im *Images) removeVaultEntry(key string) {
	ctx, cancel := context.WithTimeout(im.bgCtx, 5*time.Second)
	defer cancel()
	v := im.vault
	hash := artworkKey(key)
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	v.queue.discard(func(w *packWrite) bool { return w.key == hash })
	if _, err := v.db.ExecContext(ctx, `DELETE FROM artwork_entries WHERE node=? AND key=?`, v.node, hash); err != nil && ctx.Err() == nil {
		im.log.Warn("could not remove invalid artwork", "error", err)
	}
}

func (im *Images) RememberHashes(ctx context.Context, data []byte, blurhash, thumbhash string) {
	im.rememberImageMetadata(ctx, data, blurhash, thumbhash, "")
}

func (im *Images) RememberPalette(ctx context.Context, data []byte, palette any) {
	raw, err := json.Marshal(palette)
	if err == nil {
		im.rememberImageMetadata(ctx, data, "", "", string(raw))
	}
}

func (im *Images) rememberImageMetadata(ctx context.Context, data []byte, blurhash, thumbhash, palette string) {
	if im == nil || im.vault == nil {
		return
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	vault := im.vault
	const update = `UPDATE artwork_entries SET
blurhash=COALESCE(NULLIF(?,''),blurhash),thumbhash=COALESCE(NULLIF(?,''),thumbhash),palette=COALESCE(NULLIF(?,''),palette)
WHERE node=? AND digest=?`
	if store.HasBookkeeping(vault.db) {
		kind := "artwork pack hashes"
		if palette != "" {
			kind = "artwork pack palette"
		}
		store.QueueBookkeeping(vault.db, store.BookkeepingKey{Kind: kind, ID: vault.node + "/" + digest}, store.BookkeepingWrite{
			Apply: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, update, blurhash, thumbhash, palette, vault.node, digest)
				return err
			},
		})
		return
	}
	_, err := vault.db.ExecContext(ctx, update, blurhash, thumbhash, palette, vault.node, digest)
	if err != nil && ctx.Err() == nil {
		im.log.Debug("could not remember artwork metadata", "error", err)
	}
}
