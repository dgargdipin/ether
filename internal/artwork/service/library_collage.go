package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

const (
	libraryCollageSize     = 640
	maxLibraryCollageFiles = 1024
)

// LibraryCollageCache stores generated library-view JPEGs. The file name is
// the identity of the view and the child posters, so a content change stops
// serving the previous image.
type LibraryCollageCache struct {
	Dir    string
	mu     sync.Mutex
	pruned bool
}

type libraryCollageMeta struct {
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	BlurHash string `json:"blurHash"`
}

type libraryPoster struct {
	key      core.RatingKey
	path     string
	pluginID string
}

// LibraryCollage builds a square tile of the first few visible child posters.
// It is a generated image, not one child's poster. An empty selection is an error.
func (a Source) LibraryCollage(ctx context.Context, viewer *core.User, _ core.Device, viewID string, children []core.Title) (frontend.Image, error) {
	if a.Collages == nil || a.Collages.Dir == "" || viewer == nil || viewID == "" {
		return frontend.Image{}, core.ErrNotAvailable
	}
	selected := a.libraryPosters(ctx, viewer, children)
	if len(selected) == 0 {
		return frontend.Image{}, core.ErrNotFound
	}
	sum := sha256.Sum256([]byte(libraryCollageIdentity(viewID, selected)))
	id := hex.EncodeToString(sum[:])
	ref := frontend.LibraryCollagePrefix + id
	a.Collages.mu.Lock()
	defer a.Collages.mu.Unlock()
	if !a.Collages.pruned {
		if err := a.Collages.prune(id, maxLibraryCollageFiles-1); err != nil {
			return frontend.Image{}, err
		}
		a.Collages.pruned = true
	}
	if img, ok := a.Collages.cached(ref); ok {
		img.Subject = viewID
		return img, nil
	}
	posters := make([]image.Image, 0, len(selected))
	for _, poster := range selected {
		decoded, err := a.decodePoster(ctx, poster)
		if err != nil {
			return frontend.Image{}, err
		}
		posters = append(posters, decoded)
	}
	tile := drawLibraryCollage(posters)
	hash, err := artwork.BlurHash(tile, 4, 3)
	if err != nil {
		return frontend.Image{}, err
	}
	if err = a.Collages.store(id, tile, hash); err != nil {
		return frontend.Image{}, err
	}
	return libraryCollageImage(ref, viewID, hash), nil
}

func (a Source) libraryPosters(ctx context.Context, viewer *core.User, children []core.Title) []libraryPoster {
	ctx = core.WithCatalogViewer(ctx, viewer)
	out := make([]libraryPoster, 0, 4)
	for i := range children {
		title := &children[i]
		if a.Catalog != nil {
			// The catalogue's poster index returns only the key, type and path.
			// Load the rating and other policy facts before selecting a poster.
			full, err := a.title(ctx, title.Key)
			if err != nil || full == nil || full.Key != title.Key {
				continue
			}
			title = full
		}
		if !validRemoteArtwork(title.PosterPath) || !a.visible(ctx, viewer, title) {
			continue
		}
		out = append(out, libraryPoster{key: title.Key, path: title.PosterPath, pluginID: title.ItemRef.Plugin()})
		if len(out) == 4 {
			break
		}
	}
	return out
}

func libraryCollageIdentity(viewID string, posters []libraryPoster) string {
	var b strings.Builder
	b.WriteString("library-collage-v1\n")
	b.WriteString(viewID)
	for _, poster := range posters {
		b.WriteByte('\n')
		b.WriteString(poster.key.String())
		b.WriteByte('\t')
		b.WriteString(poster.path)
	}
	return b.String()
}

func (c *LibraryCollageCache) cached(ref string) (frontend.Image, bool) {
	file, ok := libraryCollageFile(c.Dir, ref)
	if !ok {
		return frontend.Image{}, false
	}
	raw, err := os.ReadFile(file + ".json")
	if err != nil {
		return frontend.Image{}, false
	}
	var meta libraryCollageMeta
	if json.Unmarshal(raw, &meta) != nil || meta.Width <= 0 || meta.Height <= 0 || meta.BlurHash == "" {
		return frontend.Image{}, false
	}
	if _, err = os.Stat(file + ".jpg"); err != nil {
		return frontend.Image{}, false
	}
	return libraryCollageImage(ref, "", meta.BlurHash), true
}

func libraryCollageImage(ref, viewID, hash string) frontend.Image {
	return frontend.Image{
		Kind: frontend.ImagePoster, Path: ref, Tag: ref, Subject: viewID,
		Width: libraryCollageSize, Height: libraryCollageSize, BlurHash: hash,
	}
}

func (c *LibraryCollageCache) store(id string, tile image.Image, hash string) error {
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return err
	}
	file := filepath.Join(c.Dir, id)
	if err := c.prune(id, maxLibraryCollageFiles-1); err != nil {
		return err
	}
	var jpegData bytes.Buffer
	if err := jpeg.Encode(&jpegData, tile, &jpeg.Options{Quality: 85}); err != nil {
		return err
	}
	if err := atomicfile.Write(file+".jpg", jpegData.Bytes(), 0o600); err != nil {
		return err
	}
	meta, err := json.Marshal(libraryCollageMeta{Width: libraryCollageSize, Height: libraryCollageSize, BlurHash: hash})
	if err != nil {
		return err
	}
	return atomicfile.Write(file+".json", meta, 0o600)
}

// prune bounds generated files, including incomplete pairs left by an
// interrupted write. Keep the requested identity and remove the oldest pairs.
func (c *LibraryCollageCache) prune(keep string, limit int) error {
	entries, err := os.ReadDir(c.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	updated := make(map[string]time.Time)
	for _, entry := range entries {
		name := entry.Name()
		ext := filepath.Ext(name)
		id := strings.TrimSuffix(name, ext)
		if entry.IsDir() || id == keep || (ext != ".jpg" && ext != ".json") {
			continue
		}
		if _, ok := libraryCollageFile(c.Dir, id); !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if t, seen := updated[id]; !seen || info.ModTime().After(t) {
			updated[id] = info.ModTime()
		}
	}
	if len(updated) <= limit {
		return nil
	}
	ids := make([]string, 0, len(updated))
	for id := range updated {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return updated[ids[i]].Before(updated[ids[j]]) })
	for _, id := range ids[:len(ids)-limit] {
		for _, ext := range []string{".json", ".jpg"} {
			if err := os.Remove(filepath.Join(c.Dir, id+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (a Source) HasLibraryCollage(ref string) bool {
	if a.Collages == nil || a.Collages.Dir == "" {
		return false
	}
	file, ok := libraryCollageFile(a.Collages.Dir, ref)
	if !ok {
		return false
	}
	_, err := os.Stat(file + ".jpg")
	return err == nil
}

func (a Source) readLibraryCollage(ref string) ([]byte, error) {
	if a.Collages == nil || a.Collages.Dir == "" {
		return nil, core.ErrNotFound
	}
	file, ok := libraryCollageFile(a.Collages.Dir, ref)
	if !ok {
		return nil, core.ErrNotFound
	}
	data, err := os.ReadFile(file + ".jpg")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	if len(data) == 0 {
		return nil, core.ErrNotFound
	}
	return data, nil
}

func libraryCollageFile(dir, ref string) (string, bool) {
	id := strings.TrimPrefix(ref, frontend.LibraryCollagePrefix)
	if len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
		return "", false
	}
	return filepath.Join(dir, id), true
}

func (a Source) decodePoster(ctx context.Context, poster libraryPoster) (image.Image, error) {
	data, _, err := a.readEntry(ctx, frontend.ArtworkRequest{Item: poster.key}, frontendArtworkEntry{
		remotePath: poster.path,
		pluginID:   poster.pluginID,
	}, 500)
	if err != nil {
		return nil, err
	}
	return kitimages.DecodeRaster(data)
}

func drawLibraryCollage(posters []image.Image) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, libraryCollageSize, libraryCollageSize))
	fill := color.NRGBA{R: 24, G: 24, B: 28, A: 255}
	for i := range dst.Pix {
		switch i % 4 {
		case 0:
			dst.Pix[i] = fill.R
		case 1:
			dst.Pix[i] = fill.G
		case 2:
			dst.Pix[i] = fill.B
		default:
			dst.Pix[i] = fill.A
		}
	}
	cell := libraryCollageSize / 2
	for n, poster := range posters {
		if n >= 4 || poster == nil {
			break
		}
		x := (n % 2) * cell
		y := (n / 2) * cell
		coverInto(dst, image.Rect(x, y, x+cell, y+cell), poster)
	}
	return dst
}

func coverInto(dst *image.NRGBA, cell image.Rectangle, src image.Image) {
	bounds := src.Bounds()
	sw, sh := bounds.Dx(), bounds.Dy()
	cw, ch := cell.Dx(), cell.Dy()
	if sw <= 0 || sh <= 0 || cw <= 0 || ch <= 0 {
		return
	}
	// Scale so the source covers the cell, then center-crop.
	scaleW := cw * sh
	scaleH := ch * sw
	cropX, cropY := 0, 0
	usedW, usedH := sw, sh
	if scaleW > scaleH {
		usedH = scaleH / cw
		if usedH < 1 {
			usedH = 1
		}
		cropY = (sh - usedH) / 2
	} else if scaleH > scaleW {
		usedW = scaleW / ch
		if usedW < 1 {
			usedW = 1
		}
		cropX = (sw - usedW) / 2
	}
	for y := 0; y < ch; y++ {
		sy := bounds.Min.Y + cropY + y*usedH/ch
		if sy >= bounds.Max.Y {
			sy = bounds.Max.Y - 1
		}
		for x := 0; x < cw; x++ {
			sx := bounds.Min.X + cropX + x*usedW/cw
			if sx >= bounds.Max.X {
				sx = bounds.Max.X - 1
			}
			dst.SetNRGBA(cell.Min.X+x, cell.Min.Y+y, color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA))
		}
	}
}
