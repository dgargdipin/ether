package onair

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/store"
	"strings"
	"time"
	"unicode/utf8"
)

func init() {
	store.Register("onair", 8, `
        CREATE TABLE onair_reel_sources(digest TEXT PRIMARY KEY REFERENCES onair_assets(digest),size BIGINT NOT NULL);
        INSERT INTO onair_reel_sources(digest,size)
            SELECT a.digest,a.size FROM onair_assets a WHERE a.size>0
            AND EXISTS(SELECT 1 FROM onair_reel_clips c WHERE c.source_digest=a.digest);
        INSERT INTO onair_settings(k,v) SELECT 'reel_bytes',CAST(COALESCE(SUM(size),0) AS TEXT) FROM onair_reel_sources;
        UPDATE onair_assets SET duration_ms=NULL WHERE kind IN ('video','audio','reel') AND duration_ms=0 AND stored<>'link';
    `)
	store.Register("onair", 7, "SELECT 1;")
	store.RegisterApply("onair", 7, func(ctx context.Context, tx *sql.Tx) error {
		if err := migrateLookAssets(ctx, tx); err != nil {
			return err
		}
		return alignStylePackageIDs(ctx, tx)
	})
	store.Register("onair", 6, `DROP TABLE IF EXISTS onair_copy;`)
	// Media facts live with the asset so every node sees them. duration_ms is
	// NULL until probed; 0 means the asset has no duration (or could not be read).
	store.Register("onair", 4, `ALTER TABLE onair_assets ADD COLUMN duration_ms INTEGER;
 ALTER TABLE onair_assets ADD COLUMN width INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE onair_assets ADD COLUMN height INTEGER NOT NULL DEFAULT 0;`)
	store.Register("onair", 3, `CREATE TABLE onair_imports(id TEXT PRIMARY KEY,reel_id TEXT NOT NULL,data TEXT NOT NULL);
 ALTER TABLE onair_assets ADD COLUMN source TEXT NOT NULL DEFAULT '';
 ALTER TABLE onair_assets ADD COLUMN attribution TEXT NOT NULL DEFAULT '';`)
	store.Register("onair", 1, `
CREATE TABLE onair_looks(id TEXT PRIMARY KEY,data TEXT NOT NULL,pack_id TEXT NOT NULL DEFAULT '',updated_at INTEGER NOT NULL);
CREATE TABLE onair_families(id TEXT PRIMARY KEY,data TEXT NOT NULL,pack_id TEXT NOT NULL);
CREATE TABLE onair_assets(digest TEXT PRIMARY KEY,kind TEXT NOT NULL,name TEXT NOT NULL,mime TEXT NOT NULL,size INTEGER NOT NULL,license TEXT NOT NULL,content BLOB NOT NULL,created_at INTEGER NOT NULL);
CREATE TABLE onair_look_assets(look_id TEXT NOT NULL REFERENCES onair_looks(id) ON DELETE CASCADE,digest TEXT NOT NULL REFERENCES onair_assets(digest),PRIMARY KEY(look_id,digest));
CREATE TABLE onair_reels(id TEXT PRIMARY KEY,data TEXT NOT NULL,pack_id TEXT NOT NULL DEFAULT '',updated_at INTEGER NOT NULL);
CREATE TABLE onair_reel_clips(id TEXT PRIMARY KEY,reel_id TEXT NOT NULL REFERENCES onair_reels(id) ON DELETE CASCADE,name TEXT NOT NULL,duration_ms INTEGER NOT NULL,source_digest TEXT NOT NULL REFERENCES onair_assets(digest),status TEXT NOT NULL,error TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL,data TEXT NOT NULL);
CREATE INDEX onair_reel_clips_reel ON onair_reel_clips(reel_id);
CREATE TABLE onair_settings(k TEXT PRIMARY KEY,v TEXT NOT NULL);
`)
}

var ErrNotFound = errors.New("onair: not found")
var ErrUsed = errors.New("onair: asset is in use")

func newID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b[:])
}
func normalizeFont(s string) string {
	return strings.ToLower(strings.NewReplacer(" ", "", "-", "", "_", "").Replace(s))
}

type lookAssetQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) validateLook(ctx context.Context, l Look) error {
	return validateLookWithAssets(ctx, s.db, l)
}

func validateLookWithAssets(ctx context.Context, assets lookAssetQueryer, l Look) error {
	if l.Screens != nil {
		for _, v := range []string{l.Screens.OffAir, l.Screens.NoSignal} {
			if !strings.Contains(" card static bars brb testcard error ", " "+v+" ") {
				return fmt.Errorf("unknown screen style %q", v)
			}
		}
	}

	if e := l.Bug.Validate(); e != nil {
		return e
	}
	if strings.TrimSpace(l.Name) == "" || utf8.RuneCountInString(l.Name) > 120 || utf8.RuneCountInString(l.Brand.Tagline) > 40 {
		return fmt.Errorf("name required (120 characters maximum); tagline maximum 40 characters")
	}
	known := " " + strings.Join(BundledFonts, " ") + " "
	for _, f := range []string{l.Brand.Type.Display, l.Brand.Type.Body} {
		if !strings.Contains(known, " "+normalizeFont(f)+" ") {
			var n int
			if e := assets.QueryRowContext(ctx, "SELECT COUNT(*) FROM onair_assets WHERE digest=? AND kind='font'", f).Scan(&n); e != nil || n == 0 {
				return fmt.Errorf("unknown font %q", f)
			}
		}
	}
	bg, bgOK := hexLuminance(l.Brand.Palette.Background)
	fg, fgOK := hexLuminance(l.Brand.Palette.Text)
	_, accentOK := hexLuminance(l.Brand.Palette.Accent)
	_, glowOK := hexLuminance(l.Brand.Palette.Glow)
	if !bgOK || !fgOK || !accentOK || !glowOK {
		return fmt.Errorf("palette must use #RRGGBB")
	}
	if contrastRatio(bg, fg) < minTextContrast {
		return fmt.Errorf("text contrast must be at least 4.5:1")
	}
	if l.Brand.Energy < 0 || l.Brand.Energy > 1 {
		return fmt.Errorf("energy must be between 0 and 1")
	}
	return validateScenes(ctx, assets, l)
}
func (s *Service) Looks(ctx context.Context) ([]Look, error) {
	rows, e := s.db.QueryContext(ctx, "SELECT data FROM onair_looks ORDER BY id")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Look{}
	for rows.Next() {
		var b string
		var l Look
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(b), &l); e != nil {
			return nil, e
		}
		l.emptyCollections()
		s.mu.Lock()
		p := s.progress[l.ID]
		if p != nil {
			v := *p
			l.Render = &v
		}
		s.mu.Unlock()
		out = append(out, l)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	rows.Close()
	if s.o.StyleChannels != nil {
		usage, err := s.o.StyleChannels(ctx)
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i].ChannelIDs = append([]string{}, usage[out[i].ID]...)
			out[i].ChannelCount = len(out[i].ChannelIDs)
		}
	}
	return out, nil
}
func (s *Service) Look(ctx context.Context, id string) (Look, error) {
	l, e := s.storedLook(ctx, id)
	if e == nil && s.o.StyleChannels != nil {
		usage, err := s.o.StyleChannels(ctx)
		if err != nil {
			return l, err
		}
		l.ChannelIDs = append([]string{}, usage[l.ID]...)
		l.ChannelCount = len(l.ChannelIDs)
	}
	return l, e
}

func (s *Service) storedLook(ctx context.Context, id string) (Look, error) {
	var b string
	var l Look
	e := s.db.QueryRowContext(ctx, "SELECT data FROM onair_looks WHERE id=?", id).Scan(&b)
	if errors.Is(e, sql.ErrNoRows) {
		return l, ErrNotFound
	}
	if e == nil {
		e = json.Unmarshal([]byte(b), &l)
		l.emptyCollections()
	}
	return l, e
}
func (s *Service) SaveLook(ctx context.Context, l Look) (Look, error) {
	saved, err := s.saveLook(ctx, l)
	if err == nil {
		s.notifyLookChanged(ctx)
	}
	return saved, err
}

// The save has committed. Guide invalidation can be retried independently
// by Live TV, and must not turn this save into an apparent failed mutation.
func (s *Service) notifyLookChanged(ctx context.Context) {
	if s.o.Changed != nil {
		if err := s.o.Changed(ctx); err != nil {
			s.o.Logger.Warn("onair: saved style, guide refresh pending", "err", err)
		}
	}
}

func (s *Service) saveLook(ctx context.Context, l Look) (Look, error) {
	if l.ID == "" {
		l.ID = newID()
	}
	if l.ChannelIDs == nil {
		l.ChannelIDs = []string{}
	}
	l.Render = nil
	l.Pack = nil // Owner edits turn a package style into a local style.
	s.assetMu.Lock()
	defer s.assetMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return l, err
	}
	defer tx.Rollback()
	if err := validateLookWithAssets(ctx, tx, l); err != nil {
		return l, err
	}
	if err := writeLook(ctx, tx, l); err != nil {
		return l, err
	}
	if err := tx.Commit(); err != nil {
		return l, err
	}
	s.publishLook(l)
	return l, nil
}

func writeLook(ctx context.Context, tx *sql.Tx, l Look) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	packID := ""
	if l.Pack != nil {
		packID = l.Pack.ID
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO onair_looks(id,data,updated_at,pack_id) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data,updated_at=excluded.updated_at,pack_id=excluded.pack_id", l.ID, string(b), time.Now().Unix(), packID); err != nil {
		return err
	}
	return indexLookAssets(ctx, tx, l, false)
}

func indexLookAssets(ctx context.Context, tx *sql.Tx, l Look, migration bool) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM onair_look_assets WHERE look_id=?", l.ID); err != nil {
		return err
	}
	for digest, kind := range lookAssetDigests(l) {
		if migration && kind == "video" {
			// Older reel uploads overwrote the original Library kind.
			if _, err := tx.ExecContext(ctx, "UPDATE onair_assets SET kind='video' WHERE digest=? AND kind='reel' AND stored<>'link'", digest); err != nil {
				return err
			}
		}
		query := "INSERT INTO onair_look_assets(look_id,digest) VALUES(?,?)"
		if migration {
			// Keep old styles readable even if an asset was already lost.
			query = "INSERT INTO onair_look_assets(look_id,digest) SELECT ?,digest FROM onair_assets WHERE digest=?"
		}
		if _, err := tx.ExecContext(ctx, query, l.ID, digest); err != nil {
			return assetProblem{copy: invalidAssetChoice}
		}
	}
	return nil
}

func migrateLookAssets(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE INDEX onair_look_assets_digest ON onair_look_assets(digest,look_id);
        CREATE INDEX onair_reel_clips_source ON onair_reel_clips(source_digest,reel_id)`); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,data FROM onair_looks")
	if err != nil {
		return err
	}
	defer rows.Close()
	var looks []Look
	for rows.Next() {
		var id, raw string
		var look Look
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &look); err != nil {
			return err
		}
		look.ID = id
		looks = append(looks, look)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, look := range looks {
		if err := indexLookAssets(ctx, tx, look, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) publishLook(l Look) {
	s.mu.Lock()
	s.looks[l.ID] = l
	s.lookRevision++
	s.mu.Unlock()
	// Only refresh accounting here. Rendering starts when a viewer needs it.
	s.refreshLookHashes(l)
	s.WakeUpcoming()
}

func (s *Service) DeleteLook(ctx context.Context, id string) error {
	s.assetMu.Lock()
	_, err := s.db.ExecContext(ctx, "DELETE FROM onair_looks WHERE id=?", id)
	if err == nil {
		s.mu.Lock()
		delete(s.looks, id)
		delete(s.progress, id)
		delete(s.lookJobs, id)
		s.lookRevision++
		s.mu.Unlock()
	}
	s.assetMu.Unlock()
	if err == nil {
		s.WakeUpcoming()
		s.notifyLookChanged(ctx)
	}
	return err
}

func (s *Service) seed(ctx context.Context) error {
	var existing string
	if s.db.QueryRowContext(ctx, "SELECT v FROM onair_settings WHERE k='seeded'").Scan(&existing) == nil {
		return nil
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	res, e := tx.ExecContext(ctx, "INSERT INTO onair_settings(k,v) VALUES('seeded','1') ON CONFLICT(k) DO NOTHING")
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n == 0 {
		return tx.Commit()
	}
	// The decade looks ship with their showcase channels (showcase.go).
	for _, v := range [][10]string{{"nocturne", "Nocturne", "late-night", "#060508", "#C8102E", "#EDE6D6", "#8FA3B8", "Playfair Display", "Special Elite", "Late night · lights off"}, {"meridian", "Meridian", "cinema", "#070d1d", "#D8B26E", "#F4EEDF", "#17254a", "Fraunces", "Inter", "A world of cinema"}, {"blorp", "BLORP!", "kids", "#6B2BD9", "#FF7A00", "#ffffff", "#7CE03A", "Bungee", "Fredoka", "Totally gooey TV"}, {"neon", "NEON 84", "retro", "#12002b", "#ff4fd8", "#ffffff", "#22e6ff", "Orbitron", "VT323", "Stay tuned"}, {"personal", "Your TV", "personal", "#100b23", "#9b85ff", "#ffffff", "#ff5ca8", "Space Grotesk", "Inter", "Made for you"}} {
		l := familyLook(v[2], v[1])
		l.ID = v[0]
		l.Brand.Palette.Background = v[3]
		l.Brand.Palette.Accent = v[4]
		l.Brand.Palette.Text = v[5]
		l.Brand.Palette.Glow = v[6]
		l.Brand.Type.Display = v[7]
		l.Brand.Type.Body = v[8]
		l.Brand.Tagline = v[9]
		l.Brand.Energy = .5
		l.Brand.Language = "en"
		l.Brand.Textures = []string{"grain"}
		b, _ := json.Marshal(l)
		if _, e = tx.ExecContext(ctx, "INSERT INTO onair_looks(id,data,updated_at) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING", l.ID, string(b), time.Now().Unix()); e != nil {
			return e
		}
	}
	return tx.Commit()
}
