package onair

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/plugins/pkgdigest"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/go-chi/chi/v5"
)

const packLimit = 128 << 20

type packAsset struct {
	Digest      string `json:"digest"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	License     string `json:"license"`
	Attribution string `json:"attribution"`
	Source      string `json:"source"`
	MIME        string `json:"mime"`
}

func redistributable(license string) bool {
	switch strings.ToLower(strings.TrimSpace(license)) {
	case "ofl", "ofl-1.1", "sil open font license", "sil open font license 1.1", "apache-2.0", "mit", "cc0", "cc0-1.0", "public domain", "cc-by-4.0", "cc-by-sa-4.0":
		return true
	}
	return false
}

// ExportStylePack uses the plugin package digest and data runtime; no executable
// files, credentials, viewers or channel bindings leave this server.
func (s *Service) ExportStylePack(ctx context.Context, id string) ([]byte, []string, error) {
	l, e := s.storedLook(ctx, id)
	if e != nil {
		return nil, nil, e
	}
	l.ID = ""
	l.ChannelIDs = []string{}
	l.ChannelCount = 0
	l.Render = nil
	l.Pack = nil
	refs := lookAssetDigests(l)
	files := map[string][]byte{}
	warnings := []string{}
	assets := []packAsset{}
	excludedFonts := map[string]bool{}
	for _, digest := range slices.Sorted(maps.Keys(refs)) {
		var a packAsset
		a.Digest = digest
		e = s.db.QueryRowContext(ctx, "SELECT name,kind,license,mime,source,attribution FROM onair_assets WHERE digest=?", digest).
			Scan(&a.Name, &a.Kind, &a.License, &a.MIME, &a.Source, &a.Attribution)
		if e != nil {
			return nil, nil, fmt.Errorf("referenced Library asset %s is unavailable: %w", digest, e)
		}
		if a.Kind == "font" && !redistributable(a.License) {
			warnings = append(warnings, fmt.Sprintf("Font %s excluded: its licence does not permit redistribution. Replaced with bundled Inter in this pack.", a.Name))
			excludedFonts[digest] = true
			continue
		}
		content, e := s.assetBytes(ctx, digest)
		if e != nil {
			return nil, nil, fmt.Errorf("referenced Library asset %s is unavailable: %w", digest, e)
		}
		files["assets/"+digest] = content
		assets = append(assets, a)
	}
	if len(excludedFonts) > 0 {
		mapLookAssets(&l, func(value, kind string, _ *StyleScene) string {
			if kind == "font" && excludedFonts[value] {
				return "inter"
			}
			return value
		})
	}
	b, e := json.Marshal(l)
	if e != nil {
		return nil, nil, e
	}
	files["looks/style.json"] = b
	files["assets.json"], _ = json.Marshal(assets)
	files["warnings.json"], _ = json.Marshal(warnings)
	manifest := map[string]any{"id": "ether.style." + id, "name": l.Name, "version": "1.0.0", "description": "Channel style pack", "ether": map[string]any{"protocol": 1, "kind": "extension", "summary": "Adds a channel style and its licensed artwork", "runtime": map[string]string{"kind": "data"}, "capabilities": []string{"livetv_pack"}, "contributes": map[string]any{"looks": []map[string]string{{"id": "style", "file": "looks/style.json"}}}}}
	files["manifest.json"], _ = json.Marshal(manifest)
	files["digest"] = []byte(pkgdigest.Sum(files))
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	names := []string{}
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	total := 0
	for _, name := range names {
		total += len(files[name])
		if len(files[name]) > 64<<20 || total > packLimit {
			return nil, nil, fmt.Errorf("style pack exceeds the 128 MB limit")
		}
		w, e := z.Create(name)
		if e != nil {
			return nil, nil, e
		}
		if _, e = w.Write(files[name]); e != nil {
			return nil, nil, e
		}
	}
	if e = z.Close(); e != nil {
		return nil, nil, e
	}
	return buf.Bytes(), warnings, nil
}
func decodeStylePack(raw []byte) (Look, []packAsset, map[string][]byte, error) {
	z, e := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if e != nil {
		return Look{}, nil, nil, e
	}
	files := map[string][]byte{}
	total := 0
	for _, f := range z.File {
		if len(files) > 512 || f.UncompressedSize64 > 64<<20 || path.Clean(f.Name) != f.Name || strings.HasPrefix(f.Name, "/") || strings.Contains(f.Name, "\\") || strings.HasPrefix(f.Name, "../") {
			return Look{}, nil, nil, fmt.Errorf("invalid package entry")
		}
		if _, ok := files[f.Name]; ok {
			return Look{}, nil, nil, fmt.Errorf("duplicate package entry")
		}
		r, e := f.Open()
		if e != nil {
			return Look{}, nil, nil, e
		}
		b, e := io.ReadAll(io.LimitReader(r, 64<<20+1))
		r.Close()
		total += len(b)
		if e != nil || len(b) > 64<<20 || total > packLimit {
			return Look{}, nil, nil, fmt.Errorf("package is too large")
		}
		files[f.Name] = b
	}
	if !pkgdigest.Matches(files) {
		return Look{}, nil, nil, fmt.Errorf("package digest does not match its contents")
	}
	var manifest struct {
		Ether struct {
			Runtime struct {
				Kind string `json:"kind"`
			} `json:"runtime"`
			Contributes struct {
				Looks []struct {
					File string `json:"file"`
				} `json:"looks"`
			} `json:"contributes"`
		} `json:"ether"`
	}
	if e = json.Unmarshal(files["manifest.json"], &manifest); e != nil || manifest.Ether.Runtime.Kind != "data" || len(manifest.Ether.Contributes.Looks) != 1 {
		return Look{}, nil, nil, fmt.Errorf("choose a data package containing one style")
	}
	var l Look
	if e = json.Unmarshal(files[manifest.Ether.Contributes.Looks[0].File], &l); e != nil {
		return Look{}, nil, nil, e
	}
	l.ID = ""
	l.Pack = nil
	l.Render = nil
	l.ChannelIDs = []string{}
	l.ChannelCount = 0
	var assets []packAsset
	if e = json.Unmarshal(files["assets.json"], &assets); e != nil {
		return Look{}, nil, nil, e
	}
	for _, a := range assets {
		b, ok := files["assets/"+a.Digest]
		sum := sha256.Sum256(b)
		if !ok || hex.EncodeToString(sum[:]) != a.Digest {
			return Look{}, nil, nil, fmt.Errorf("asset digest mismatch for %s", a.Name)
		}
		if a.Kind == "font" && !redistributable(a.License) {
			return Look{}, nil, nil, fmt.Errorf("font %s has no redistributable licence", a.Name)
		}
	}
	// Decode every document before any assets or records are written.
	for _, sc := range l.Scenes {
		b, _ := json.Marshal(sc)
		var checked StyleScene
		if e = json.Unmarshal(b, &checked); e != nil {
			return Look{}, nil, nil, e
		}
	}
	return l, assets, files, nil
}

func (s *Service) StudioRoutes(r chi.Router) {
	r.Post("/draft", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Prompt  string `json:"prompt"`
			Style   Look   `json:"style"`
			SceneID string `json:"sceneId"`
		}
		if !body(w, r, &v) {
			return
		}
		summary := ""
		if len(v.Style.ChannelIDs) > 0 && s.o.Bindings != nil {
			bindings, err := s.o.Bindings(r.Context(), v.Style.ChannelIDs[0], "", time.Now())
			if err != nil {
				result(w, nil, err)
				return
			}
			b, _ := json.Marshal(bindings)
			summary = string(b)
		}
		l, e := s.GenerateScene(r.Context(), v.Prompt, summary, v.Style, v.SceneID)
		result(w, map[string]any{"style": l, "summary": "Your proposed scene design is ready to preview."}, e)
	})
	r.Get("/looks/{id}/pack", func(w http.ResponseWriter, r *http.Request) {
		b, warnings, e := s.ExportStylePack(r.Context(), chi.URLParam(r, "id"))
		if e != nil {
			result(w, nil, e)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="style.etherpkg"`)
		if len(warnings) > 0 {
			w.Header().Set("X-Ether-Pack-Warnings", strings.Join(warnings, " "))
		}
		_, _ = w.Write(b)
	})
}

// ImportStyleFiles applies a style package within its own transaction.
func (s *Service) ImportStyleFiles(ctx context.Context, packID string, files map[string][]byte) (Look, error) {
	stage, err := s.prepareStylePack(ctx, packID, files)
	if err != nil {
		return Look{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Look{}, err
	}
	defer tx.Rollback()
	if err := stage.write(ctx, tx); err != nil {
		return Look{}, err
	}
	if err := tx.Commit(); err != nil {
		return Look{}, err
	}
	stage.publish(ctx)
	return stage.saved, nil
}

func zipStyleFiles(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, b := range files {
		w, e := z.Create(name)
		if e != nil {
			return nil, e
		}
		if _, e = w.Write(b); e != nil {
			return nil, e
		}
	}
	if e := z.Close(); e != nil {
		return nil, e
	}
	return buf.Bytes(), nil
}

// StageStyleUpdate prepares assets and returns a writer and a post-commit
// callback. The plugin installer commits the look with its package.
func (s *Service) StageStyleUpdate(ctx context.Context, packID string, files map[string][]byte) (func(context.Context, *sql.Tx) error, func(), error) {
	stage, err := s.prepareStylePack(ctx, packID, files)
	if err != nil {
		return nil, nil, err
	}
	return stage.write, func() { stage.publish(ctx) }, nil
}

type preparedPackAsset struct {
	meta packAsset
	data []byte
}

type stagedStylePack struct {
	service  *Service
	look     Look
	assets   []preparedPackAsset
	saved    Look
	inserted []preparedPackAsset
}

func (s *Service) prepareStylePack(ctx context.Context, packID string, files map[string][]byte) (*stagedStylePack, error) {
	raw, err := zipStyleFiles(files)
	if err != nil {
		return nil, err
	}
	look, assets, decoded, err := decodeStylePack(raw)
	if err != nil {
		return nil, err
	}
	staged := make([]preparedPackAsset, 0, len(assets))
	remapped := map[string]string{}
	for _, a := range assets {
		data, mime, err := s.validateAssetUpload(ctx, a.Kind, a.License, bytes.NewReader(decoded["assets/"+a.Digest]))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if digest != a.Digest {
			remapped[a.Digest] = digest
		}
		a.Digest, a.MIME = digest, mime
		staged = append(staged, preparedPackAsset{a, data})
	}
	if len(remapped) > 0 {
		mapLookAssets(&look, func(value, _ string, _ *StyleScene) string {
			if digest, ok := remapped[value]; ok {
				return digest
			}
			return value
		})
	}
	// Use the same lock order when different packages share artwork.
	sort.SliceStable(staged, func(i, j int) bool { return staged[i].meta.Digest < staged[j].meta.Digest })
	if packID != "" {
		look.Pack = &Pack{ID: packID, Name: look.Name}
	}
	return &stagedStylePack{service: s, look: look, assets: staged}, nil
}

func (p *stagedStylePack) write(ctx context.Context, tx *sql.Tx) error {
	look := p.look
	if look.Pack != nil {
		dialect := store.DialectOf(p.service.db)
		if err := store.LockKey(ctx, dialect, tx, "onair.style-pack:"+look.Pack.ID); err != nil {
			return err
		}
		var previous string
		err := tx.QueryRowContext(ctx, "SELECT id,data FROM onair_looks WHERE pack_id=? AND pack_id<>''"+store.ForUpdate(dialect), look.Pack.ID).Scan(&look.ID, &previous)
		switch {
		case err == nil:
			var old struct {
				ChannelIDs   []string `json:"channelIds"`
				ChannelCount int      `json:"channelCount"`
			}
			if err := json.Unmarshal([]byte(previous), &old); err != nil {
				return err
			}
			look.ChannelIDs, look.ChannelCount = old.ChannelIDs, old.ChannelCount
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	if look.ID == "" {
		look.ID = newID()
	}
	look.emptyCollections()

	p.inserted = p.inserted[:0]
	for _, prepared := range p.assets {
		a := prepared.meta
		// Store new bytes transactionally. The Library's existing credits,
		// licence and media facts belong to the shared asset.
		result, err := tx.ExecContext(ctx, `INSERT INTO onair_assets(digest,kind,name,mime,size,license,content,created_at,stored,source,attribution)
			VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(digest) DO NOTHING`,
			a.Digest, a.Kind, a.Name, a.MIME, len(prepared.data), a.License, prepared.data, time.Now().Unix(), "db", a.Source, a.Attribution)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 0 {
			p.inserted = append(p.inserted, prepared)
		}
	}
	if err := validateLookWithAssets(ctx, tx, look); err != nil {
		return err
	}
	if err := writeLook(ctx, tx, look); err != nil {
		return err
	}
	p.saved = look
	return nil
}

func (p *stagedStylePack) publish(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	s := p.service

	// An owner save or a second package update can commit before this callback.
	// Publish the current row while serializing with local edits and deletions.
	s.assetMu.Lock()
	look, err := s.storedLook(ctx, p.saved.ID)
	if err == nil {
		s.publishLook(look)
	}
	s.assetMu.Unlock()
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.o.Logger.Warn("onair: publish style package", "style", p.saved.ID, "err", err)
	}

	for _, prepared := range p.inserted {
		a := prepared.meta
		path, err := s.assetPath(ctx, a.Digest)
		if err != nil {
			s.o.Logger.Warn("onair: load asset after updating style package", "asset", a.Digest, "err", err)
			continue
		}
		s.recordFacts(ctx, Asset{Digest: a.Digest, Kind: a.Kind}, prepared.data, path)
	}
	if len(p.inserted) > 0 {
		s.announceAssets(ctx)
	}
	s.notifyLookChanged(ctx)
}
