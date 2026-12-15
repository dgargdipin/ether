package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	_ "golang.org/x/image/webp"
)

// Owner uploads are durable source images, separate from disposable transforms.
func (a Source) ownerPath(key core.RatingKey, kind string) string {
	if a.OwnerDir == "" {
		return ""
	}
	return filepath.Join(a.OwnerDir, key.String()+"-"+kind)
}
func (a Source) ownerImage(ctx context.Context, key core.RatingKey, kind string) ([]byte, string) {
	p := a.selectedOwnerPath(ctx, key, kind)
	if p == "" {
		return nil, ""
	}
	info, err := os.Stat(p)
	if err != nil || info.Size() > MaxImageBytes {
		return nil, ""
	}
	return nil, fmt.Sprintf("owner:%d:%d", info.ModTime().UnixNano(), info.Size())
}
func (a Source) Upload(ctx context.Context, req frontend.ArtworkRequest, kind string, data []byte, ct string) error {
	return a.upload(ctx, req, kind, data, ct, false)
}

func (a Source) upload(ctx context.Context, req frontend.ArtworkRequest, kind string, data []byte, ct string, initial bool) error {
	if err := a.checkArtworkUploader(req, kind); err != nil {
		return err
	}
	if req.Item.Kind() == core.KindPlaylist {
		if !validArtworkUpload(data, ct) {
			return core.ErrNotAvailable
		}
		return a.storePlaylistPoster(ctx, req, data, ct)
	}
	if a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return core.ErrNotAvailable
	}
	if !manualArtworkKind(kind) {
		return core.ErrNotAvailable
	}
	var (
		t   *core.Title
		err error
	)
	if a.isPersonalKey(req.Item) {
		t, err = a.PersonalItem(ctx, req.Viewer, req.Device, req.Item)
		if err != nil || t == nil {
			return core.ErrNotFound
		}
	} else {
		t, err = a.title(ctx, req.Item)
		if err != nil || t == nil || !a.visible(ctx, req.Viewer, t) {
			return core.ErrNotFound
		}
	}
	if kind == frontend.ImageStill && t.Type != core.TypeEpisode || initial && (kind != frontend.ImageStill || t.ManualType != "episode") {
		return core.ErrUnsupported
	}
	if !validArtworkUpload(data, ct) {
		return core.ErrNotAvailable
	}
	if (t.ManualType != "" || kind == frontend.ImageStill && t.Type == core.TypeEpisode) && a.ManualArtworkDB != nil {
		tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		bits := map[string]int{frontend.ImagePoster: core.ManualPoster, frontend.ImageBackdrop: core.ManualBackdrop, frontend.ImageLogo: core.ManualLogo, frontend.ImageStill: core.ManualStill}
		res, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET manual_artwork=manual_artwork | ? WHERE key=? AND (manual_type<>'' OR type='episode' AND ?='still')`, bits[kind], req.Item, kind)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return core.ErrNotFound
		}
		stamp := fmt.Sprintf("owner:%x", sha256.Sum256(data))
		if initial {
			var overridden bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_title_overrides WHERE key=? AND field='stillImage')`, req.Item).Scan(&overridden); err != nil {
				return err
			}
			if overridden {
				return nil
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp)
 VALUES(?,'still-source',?,?,?) ON CONFLICT DO NOTHING`, req.Item, data, ct, stamp)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil || n == 0 {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp)
		VALUES(?,?,?,?,?)
		ON CONFLICT(key,kind) DO UPDATE SET data=excluded.data,content_type=excluded.content_type,stamp=excluded.stamp`,
			req.Item, kind, data, ct, stamp)
		if err != nil {
			return err
		}
		if kind == frontend.ImageStill && !initial {
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_title_overrides(key,field,source_value,value)
 VALUES(?,'stillImage','','') ON CONFLICT DO NOTHING`, req.Item); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if a.ManualArtworkChanged != nil {
			a.ManualArtworkChanged()
		}
		return nil
	}
	if kind == frontend.ImageLogo {
		return core.ErrNotAvailable
	}
	p := a.ownerPath(req.Item, kind)
	if p == "" {
		return core.ErrNotAvailable
	}
	if err := os.MkdirAll(a.OwnerDir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(a.OwnerDir, ".upload-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func validArtworkUpload(data []byte, ct string) bool {
	if len(data) == 0 || len(data) > MaxImageBytes || (ct != "image/jpeg" && ct != "image/png" && ct != "image/webp") || http.DetectContentType(data) != ct {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= 40000000
}

func (a Source) checkArtworkUploader(req frontend.ArtworkRequest, kind string) error {
	if req.Viewer == nil || req.Viewer.Delegated {
		return core.ErrUnauthorized
	}
	if req.Item.Kind() == core.KindPlaylist && kind == frontend.ImagePoster {
		return nil
	}
	if !req.Viewer.IsOwner || req.Item.Kind() == core.KindPlaylist {
		return core.ErrUnauthorized
	}
	return nil
}

func requestContentType(r *http.Request) (string, bool) {
	vals := r.Header.Values("Content-Type")
	if len(vals) == 0 {
		return "", true
	}
	if len(vals) > 1 {
		return "", false
	}
	raw := strings.TrimSpace(vals[0])
	if raw == "" {
		return "", true
	}
	ct, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", false
	}
	if ct == "application/octet-stream" || ct == "binary/octet-stream" {
		return "", true
	}
	return ct, true
}

// UploadRequest shares bounded decoding and URL fetching between adapters.
func (a Source) UploadRequest(w http.ResponseWriter, r *http.Request, req frontend.ArtworkRequest, kind string, encoded bool) error {
	if err := a.checkArtworkUploader(req, kind); err != nil {
		return err
	}
	if req.Item.Kind() == core.KindPlaylist {
		if err := a.checkPlaylistPosterAccess(r.Context(), req); err != nil {
			return err
		}
	}
	var data []byte
	var ct string
	var err error
	if u := r.URL.Query().Get("url"); u != "" {
		if a.URLImages == nil {
			return core.ErrNotAvailable
		}
		data, ct, err = a.URLImages.GetUntrustedURL(r.Context(), u)
	} else {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if !encoded && mediaType == "multipart/form-data" {
			r.Body = http.MaxBytesReader(w, r.Body, MaxImageBytes+65536)
			parts, err := r.MultipartReader()
			if err != nil {
				return err
			}
			for {
				part, err := parts.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				if part.FileName() == "" {
					continue
				}
				if data != nil {
					return core.ErrUnsupported
				}
				data, err = io.ReadAll(io.LimitReader(part, MaxImageBytes+1))
				if err != nil {
					return err
				}
				if len(data) > MaxImageBytes {
					return core.ErrNotAvailable
				}
			}
			return a.Upload(r.Context(), req, kind, data, http.DetectContentType(data))
		}
		var ok bool
		ct, ok = requestContentType(r)
		if !ok {
			return core.ErrNotAvailable
		}
		var body io.Reader = http.MaxBytesReader(w, r.Body, MaxImageBytes*2)
		if encoded {
			body = base64.NewDecoder(base64.StdEncoding, body)
		}
		data, err = io.ReadAll(io.LimitReader(body, MaxImageBytes+1))
		if err == nil && !encoded && ct == "" {
			ct = http.DetectContentType(data)
		}
	}
	if err != nil {
		return err
	}
	return a.Upload(r.Context(), req, kind, data, ct)
}

func (a Source) OwnerArtwork(ctx context.Context, req frontend.ArtworkRequest, kind string) ([]byte, string, error) {
	if req.Viewer == nil {
		return nil, "", core.ErrNotFound
	}
	if req.Item.Kind() == core.KindPlaylist {
		if kind != frontend.ImagePoster {
			return nil, "", core.ErrNotFound
		}
		return a.ReadPlaylistPoster(ctx, req, "")
	}
	var t *core.Title
	var err error
	personal := a.isPersonalKey(req.Item)
	if req.Item.IsPluginKey() {
		if a.PluginItem == nil {
			return nil, "", core.ErrNotFound
		}
		t, _, err = a.PluginItem(ctx, req.Viewer, req.Device, req.Item)
	} else if personal {
		t, err = a.PersonalItem(ctx, req.Viewer, req.Device, req.Item)
	} else {
		t, err = a.title(ctx, req.Item)
		if t != nil && !a.visible(ctx, req.Viewer, t) {
			return nil, "", core.ErrNotFound
		}
	}
	if err != nil || t == nil || t.Key != req.Item || (!personal && !t.IsReleased(a.now())) {
		return nil, "", core.ErrNotFound
	}
	if !manualArtworkKind(kind) {
		return nil, "", core.ErrNotFound
	}
	if t.ManualArtwork != 0 && a.ManualArtworkDB != nil && (a.OwnerEnabled == nil || a.OwnerEnabled()) {
		var data []byte
		var ct string
		err := a.ManualArtworkDB.QueryRowContext(ctx, `SELECT data,content_type FROM catalog_manual_artwork WHERE key=? AND kind=?`, req.Item, kind).Scan(&data, &ct)
		if err == nil {
			return data, ct, nil
		}
	}
	p := a.selectedOwnerPath(ctx, req.Item, kind)
	if p == "" {
		return nil, "", core.ErrNotFound
	}
	var f *os.File
	if p != a.ownerPath(req.Item, kind) && a.AssetFolder != nil {
		folder := a.AssetFolder()
		root, e := os.OpenRoot(folder)
		if e != nil {
			return nil, "", e
		}
		defer root.Close()
		relative, e := filepath.Rel(folder, p)
		if e != nil {
			return nil, "", e
		}
		f, err = root.Open(relative)
	} else {
		f, err = os.Open(p)
	}
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxImageBytes+1))
	if err != nil || len(data) > MaxImageBytes {
		return nil, "", core.ErrNotAvailable
	}
	ct := http.DetectContentType(data)
	cfg, _, e := image.DecodeConfig(bytes.NewReader(data))
	if e != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > 40000000 || (ct != "image/jpeg" && ct != "image/png" && ct != "image/webp") {
		return nil, "", core.ErrNotAvailable
	}
	return data, ct, nil
}

func (a Source) selectedOwnerPath(ctx context.Context, key core.RatingKey, kind string) string {
	if a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return ""
	}
	p := a.ownerPath(key, kind)
	if p != "" {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	if kind == frontend.ImagePoster && a.Assets != nil && a.AssetFolder != nil && key.IsTitleKey() {
		if t, err := a.title(ctx, key); err == nil {
			return a.Assets.Path(a.AssetFolder(), t)
		}
	}
	return ""
}

// OwnerArtworkVersion uses file metadata, never reading image bytes on a list.
func (a Source) OwnerArtworkVersion(t *core.Title, kind string) string {
	if t == nil {
		return ""
	}
	ctx := frontend.WithArtworkTitle(context.Background(), t)
	stamp := ""
	if t.ManualArtwork != 0 {
		stamp = a.manualArtworkStamp(ctx, t.Key, kind)
	}
	if stamp == "" {
		_, stamp = a.ownerImage(ctx, t.Key, kind)
		if stamp == "" {
			return ""
		}
	}
	sum := sha256.Sum256([]byte(stamp))
	return fmt.Sprintf("%x", sum[:8])
}

// OwnerStatus only runs when an owner opens the integration. Work is bounded;
// it never walks the catalog or reads image bytes.
func (a Source) OwnerStatus() (count int, last time.Time, limited bool, err error) {
	if a.OwnerDir == "" {
		return
	}
	f, err := os.Open(a.OwnerDir)
	if os.IsNotExist(err) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(10001)
	if err == io.EOF {
		err = nil
	}
	limited = len(entries) > 10000
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), "-"+frontend.ImagePoster) {
			continue
		}
		info, e := entry.Info()
		if e != nil {
			return count, last, limited, e
		}
		count++
		if info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return
}

// ClearOwner removes only upload filenames in the private owner directory.
// A bounded batch keeps this administrative request from monopolizing I/O.
func (a Source) ClearOwner() (bool, error) {
	if a.OwnerDir == "" {
		return false, nil
	}
	f, err := os.Open(a.OwnerDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(256)
	if err != nil && err != io.EOF {
		return false, err
	}
	removed := 0
	for _, entry := range entries {
		if !entry.Type().IsRegular() || (!strings.HasSuffix(entry.Name(), "-"+frontend.ImagePoster) && !strings.HasSuffix(entry.Name(), "-"+frontend.ImageBackdrop)) {
			continue
		}
		if err := os.Remove(filepath.Join(a.OwnerDir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		removed++
	}
	return len(entries) == 256 && removed > 0, nil
}

func manualArtworkKind(kind string) bool {
	return kind == frontend.ImagePoster || kind == frontend.ImageBackdrop || kind == frontend.ImageLogo || kind == frontend.ImageStill
}

func (a Source) manualArtworkStamp(ctx context.Context, key core.RatingKey, kind string) string {
	if a.ManualArtworkDB == nil || !manualArtworkKind(kind) || a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return ""
	}
	var stamp string
	_ = a.ManualArtworkDB.QueryRowContext(ctx, `SELECT stamp FROM catalog_manual_artwork WHERE key=? AND kind=?`, key, kind).Scan(&stamp)
	return stamp
}

func (a Source) UploadManualArtwork(w http.ResponseWriter, r *http.Request, viewer *core.Viewer, key core.RatingKey, kind string) error {
	if r.URL.Query().Get("url") == "" {
		// The console posts a bounded binary body and lets the image service
		// identify and validate the actual file format.
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxImageBytes))
		if err != nil {
			return core.ErrUnsupported
		}
		return a.upload(r.Context(), frontend.ArtworkRequest{Item: key, Viewer: viewer}, kind, data, http.DetectContentType(data), r.URL.Query().Get("initial") == "1")
	}
	return a.UploadRequest(w, r, frontend.ArtworkRequest{Item: key, Viewer: viewer}, kind, false)
}
