package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/store"
)

const mediuxSchema = `
CREATE TABLE artwork_owner_write_gate (id INTEGER PRIMARY KEY, seq BIGINT NOT NULL);
INSERT INTO artwork_owner_write_gate(id,seq) VALUES(1,0);
CREATE TABLE artwork_mediux_preview (
 id TEXT PRIMARY KEY, owner BIGINT NOT NULL, expires BIGINT NOT NULL, payload TEXT NOT NULL
);
CREATE INDEX artwork_mediux_preview_expiry ON artwork_mediux_preview(expires);
CREATE TABLE artwork_mediux_application (
 id TEXT PRIMARY KEY, owner BIGINT NOT NULL, target BIGINT NOT NULL, created BIGINT NOT NULL,
 next_sync BIGINT NOT NULL DEFAULT 0, selection TEXT NOT NULL, payload TEXT NOT NULL
);
CREATE INDEX artwork_mediux_app_owner ON artwork_mediux_application(owner,created DESC,id);
CREATE TABLE artwork_mediux_asset (
 application TEXT NOT NULL REFERENCES artwork_mediux_application(id) ON DELETE CASCADE,
 asset TEXT NOT NULL, target BIGINT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL,
 applied TEXT NOT NULL, reverted INTEGER NOT NULL DEFAULT 0, prior_data BYTEA, prior_type TEXT NOT NULL, prior_stamp TEXT NOT NULL,
 PRIMARY KEY(application,asset)
);
CREATE INDEX artwork_mediux_asset_target ON artwork_mediux_asset(target,kind,application);
`

func init() {
	store.RegisterAfter("artwork_mediux", "catalog")
	store.Register("artwork_mediux", 1, mediuxSchema)
	store.RegisterPostgresIndexDrop("artwork_mediux", 2, "artwork_mediux_app_sync")
	store.RegisterDialect("artwork_mediux", 2, store.SQLite, `DROP INDEX IF EXISTS artwork_mediux_app_sync;`)
}

type MediUXPreviewAsset struct {
	ID                 string
	Source             mediux.Asset
	Key                core.RatingKey
	Label              string
	Block              string
	Version            string
	Current            string
	Applied            bool
	CurrentAttribution *artwork.MediuxAttribution `json:"-"`
}

type MediUXPreview struct {
	LibraryBatch string
	ID           string
	Set          mediux.Set
	Target       core.RatingKey
	Expires      time.Time
	Assets       []MediUXPreviewAsset
}

type MediUXApplication struct {
	LibraryBatch      string `json:"LibraryBatch,omitempty"`
	ID                string
	Target            core.RatingKey
	Set               mediux.Ref
	Header            mediux.Header
	AppliedAt         time.Time
	AutoSync          bool
	Reverted          bool `json:",omitempty"`
	SkipTitleOverlays bool
	Excluded          []MediUXSlot
	Assets            []MediUXAppliedAsset
}

type MediUXAppliedAsset struct {
	MediUXPreviewAsset
	Status string
}

type MediUXSlot struct {
	Target core.RatingKey
	Kind   mediux.AssetKind
}

type MediUXSyncGroup struct {
	Set        mediux.Ref
	Provider   string
	ProviderID int64
	Kind       mediux.AssetKind
}

func (a MediUXPreviewAsset) SyncGroup() MediUXSyncGroup {
	return MediUXSyncGroup{a.Source.Set, a.Source.Target.Provider, a.Source.Target.ProviderID, a.Source.Kind}
}

func (app MediUXApplication) SyncAvailable() bool {
	return app.Set.ID > 0 && !app.Reverted && app.LibraryBatch == ""
}

type MediUXImage struct {
	Asset MediUXPreviewAsset
	Data  []byte
	Type  string
}

type MediUXConflict struct {
	AssetID string `json:"assetId"`
	Reason  string `json:"reason"`
}

var ErrMediUXExpired = errors.New("mediux: preview expired")
var ErrMediUXChanged = errors.New("mediux: selection changed")

func mediuxID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes[:]), nil
}

func lockOwnerArtwork(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE artwork_owner_write_gate SET seq=seq+1 WHERE id=1`)
	return err
}

func mediuxSlot(kind mediux.AssetKind) string {
	switch kind {
	case mediux.Poster, mediux.SeasonPoster, mediux.CollectionPoster:
		return frontend.ImagePoster
	case mediux.TitleCard:
		return frontend.ImageStill
	case mediux.Logo:
		return frontend.ImageLogo
	case mediux.Backdrop:
		return frontend.ImageBackdrop
	default:
		return ""
	}
}

func (a Source) SaveMediUXPreview(ctx context.Context, owner int64, preview MediUXPreview) (MediUXPreview, error) {
	if a.ManualArtworkDB == nil || owner <= 0 {
		return MediUXPreview{}, core.ErrNotAvailable
	}
	var err error
	preview.ID, err = mediuxID()
	if err != nil {
		return MediUXPreview{}, err
	}
	preview.Expires = a.now().Add(20 * time.Minute)
	// Preview rows keep only the current owner's bounded working set.
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return MediUXPreview{}, err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return MediUXPreview{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artwork_mediux_preview WHERE id IN (
		SELECT id FROM artwork_mediux_preview WHERE expires<=? ORDER BY expires LIMIT 64)`, a.now().Unix()); err != nil {
		return MediUXPreview{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artwork_mediux_preview WHERE id IN (
		SELECT id FROM artwork_mediux_preview WHERE owner=? ORDER BY expires DESC,id DESC LIMIT 128 OFFSET 11)`, owner); err != nil {
		return MediUXPreview{}, err
	}
	payload, err := json.Marshal(preview)
	if err != nil {
		return MediUXPreview{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO artwork_mediux_preview(id,owner,expires,payload) VALUES(?,?,?,?)`,
		preview.ID, owner, preview.Expires.Unix(), string(payload)); err != nil {
		return MediUXPreview{}, err
	}
	return preview, tx.Commit()
}

func (a Source) LoadMediUXPreview(ctx context.Context, owner int64, id string) (MediUXPreview, error) {
	var payload string
	err := a.ManualArtworkDB.QueryRowContext(ctx, `SELECT payload FROM artwork_mediux_preview WHERE owner=? AND id=? AND expires>?`, owner, id, a.now().Unix()).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return MediUXPreview{}, ErrMediUXExpired
	}
	if err != nil {
		return MediUXPreview{}, err
	}
	var p MediUXPreview
	err = json.Unmarshal([]byte(payload), &p)
	return p, err
}

func (a Source) MediUXArtworkVersions(ctx context.Context, assets []MediUXPreviewAsset) []MediUXPreviewAsset {
	keys := make([]core.RatingKey, 0, len(assets))
	for _, asset := range assets {
		if asset.Key != 0 {
			keys = append(keys, asset.Key)
		}
	}
	ctx = a.withOwnerArtworkKeys(ctx, keys)
	wantedCredits := make(map[core.RatingKey]bool)
	for i := range assets {
		asset := &assets[i]
		if asset.Key == 0 {
			continue
		}
		kind := mediuxSlot(asset.Source.Kind)
		stamp := a.manualArtworkStamp(ctx, asset.Key, kind)
		asset.Version = stamp
		if stamp != "" {
			asset.Current = "upload"
			asset.Applied = mediuxStampMatches(stamp, asset.Source.Set, asset.Source.Art.ID)
			if len(stamp) >= len("mediux:") && stamp[:len("mediux:")] == "mediux:" {
				asset.Current = "mediux"
				wantedCredits[ownerStorageKey(asset.Key)] = true
			}
		} else if stamp := ownerFileStamp(a.ownerPath(asset.Key, kind)); stamp != "" {
			asset.Version, asset.Current = stamp, "upload"
		}
	}
	if len(wantedCredits) != 0 {
		keys = keys[:0]
		for key := range wantedCredits {
			keys = append(keys, key)
		}
		credits := a.currentMediuxCredits(ctx, keys)
		for i := range assets {
			asset := &assets[i]
			slot := ownerArtworkSlot{ownerStorageKey(asset.Key), mediuxSlot(asset.Source.Kind)}
			if credit := credits[slot]; credit != nil && credit.Revision == asset.Version {
				asset.CurrentAttribution = credit
			}
		}
	}
	return assets
}

func (a Source) ApplyMediUX(ctx context.Context, owner int64, p MediUXPreview, images []MediUXImage, choice string,
	autoSync, skip bool) (MediUXApplication, []MediUXConflict, error) {
	if a.ManualArtworkDB == nil || owner <= 0 || len(images) == 0 || a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return MediUXApplication{}, nil, core.ErrNotAvailable
	}
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return MediUXApplication{}, nil, err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return MediUXApplication{}, nil, err
	}
	if old, saved, err := a.loadMediUXApplication(ctx, tx, owner, p.ID); err == nil {
		if saved != choice {
			return MediUXApplication{}, nil, ErrMediUXChanged
		}
		return old, nil, nil
	} else if !errors.Is(err, core.ErrNotFound) {
		return MediUXApplication{}, nil, err
	}
	if p.LibraryBatch != "" {
		if err := a.checkMediUXLibraryApply(ctx, tx, owner, p); err != nil {
			return MediUXApplication{}, nil, err
		}
	}
	app := MediUXApplication{ID: p.ID, LibraryBatch: p.LibraryBatch, Target: ownerStorageKey(p.Target), Set: p.Set.Ref, Header: p.Set.Header, AppliedAt: a.now(), AutoSync: autoSync, SkipTitleOverlays: skip}
	selected := make(map[MediUXSlot]bool, len(images))
	for _, img := range images {
		selected[MediUXSlot{img.Asset.Key, img.Asset.Source.Kind}] = true
	}
	excluded := make(map[MediUXSlot]bool)
	for _, item := range p.Assets {
		slot := MediUXSlot{item.Key, item.Source.Kind}
		if item.Key != 0 && !selected[slot] && !excluded[slot] {
			excluded[slot] = true
			app.Excluded = append(app.Excluded, slot)
		}
	}
	if err := saveMediUXApplication(ctx, tx, owner, app, choice, app.nextSync(a.now(), 12*time.Hour)); err != nil {
		return MediUXApplication{}, nil, err
	}
	seen := make(map[string]bool, len(images))
	var conflicts []MediUXConflict
	if err := a.lockMediUXTitles(ctx, tx, images); err != nil {
		return MediUXApplication{}, nil, err
	}
	for _, img := range images {
		asset := img.Asset
		kind := mediuxSlot(asset.Source.Kind)
		slot := ownerStorageKey(asset.Key).String() + "/" + kind
		if asset.Key == 0 || asset.Block != "" || kind == "" || seen[slot] || !validArtworkUpload(img.Data, img.Type) {
			return MediUXApplication{}, nil, core.ErrUnsupported
		}
		seen[slot] = true
		prior, err := a.priorMediUXImage(ctx, tx, asset.Key, kind, asset.Version)
		if errors.Is(err, ErrMediUXChanged) {
			conflicts = append(conflicts, MediUXConflict{asset.ID, "edited_after"})
			continue
		}
		if err != nil {
			return MediUXApplication{}, nil, err
		}
		if err := storeMediUXImage(ctx, tx, app.ID, img, prior); err != nil {
			return MediUXApplication{}, nil, err
		}
		app.Assets = append(app.Assets, MediUXAppliedAsset{asset, "applied"})
	}
	if len(conflicts) != 0 {
		return MediUXApplication{}, conflicts, ErrMediUXChanged
	}
	if err := a.commitOwnerArtwork(tx); err != nil {
		return MediUXApplication{}, nil, err
	}
	return app, nil, nil
}

func (a Source) priorMediUXImage(ctx context.Context, tx *sql.Tx, key core.RatingKey, kind, version string) (ownerArtworkRow, error) {
	prior, err := ownerRow(ctx, tx, key, kind)
	if err != nil {
		return ownerArtworkRow{}, err
	}
	if prior.stamp != "" {
		if prior.stamp != version {
			return ownerArtworkRow{}, ErrMediUXChanged
		}
		return prior, nil
	}
	path := a.ownerPath(key, kind)
	if ownerFileStamp(path) != version {
		return ownerArtworkRow{}, ErrMediUXChanged
	}
	if version == "" {
		return prior, nil
	}
	data, ct, err := a.readOwnerPath(key, kind, path)
	if err != nil {
		return ownerArtworkRow{}, err
	}
	if ownerFileStamp(path) != version {
		return ownerArtworkRow{}, ErrMediUXChanged
	}
	return ownerArtworkRow{data, ct, "owner:" + artworkDigest(data)}, nil
}

func (app MediUXApplication) nextSync(now time.Time, delay time.Duration) int64 {
	if app.AutoSync && app.SyncAvailable() {
		return now.Add(delay).Unix()
	}
	return 0
}

func saveMediUXApplication(ctx context.Context, tx *sql.Tx, owner int64, app MediUXApplication, choice string, next int64) error {
	app.Assets = nil
	body, err := json.Marshal(app)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO artwork_mediux_application(id,owner,target,created,next_sync,selection,payload)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET next_sync=excluded.next_sync,payload=excluded.payload`,
		app.ID, owner, app.Target, app.AppliedAt.Unix(), next, choice, string(body))
	return err
}

func storeMediUXImage(ctx context.Context, tx *sql.Tx, application string, img MediUXImage, prior ownerArtworkRow) error {
	kind := mediuxSlot(img.Asset.Source.Kind)
	stamp := mediuxStamp(application, img)
	if err := writeOwnerRow(ctx, tx, img.Asset.Key, kind, ownerArtworkRow{img.Data, img.Type, stamp}); err != nil {
		return err
	}
	body, err := json.Marshal(img.Asset)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO artwork_mediux_asset(application,asset,target,kind,payload,applied,prior_data,prior_type,prior_stamp)
		VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(application,asset) DO UPDATE SET payload=excluded.payload,applied=excluded.applied`,
		application, img.Asset.ID, ownerStorageKey(img.Asset.Key), kind, string(body), stamp, prior.data, prior.contentType, prior.stamp)
	return err
}

func mediuxStamp(app string, img MediUXImage) string {
	return "mediux:" + app + ":" + string(img.Asset.Source.Set.Kind) + ":" +
		strconv.FormatInt(img.Asset.Source.Set.ID, 10) + ":" + img.Asset.Source.Art.ID + ":" + artworkDigest(img.Data)
}

func mediuxStampMatches(stamp string, source mediux.Ref, assetID string) bool {
	parts := strings.Split(stamp, ":")
	return len(parts) == 6 && parts[0] == "mediux" && parts[2] == string(source.Kind) &&
		parts[3] == strconv.FormatInt(source.ID, 10) && parts[4] == assetID
}

type artworkQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (a Source) loadMediUXApplication(ctx context.Context, db artworkQueryer, owner int64, id string) (MediUXApplication, string, error) {
	var payload, selection string
	err := db.QueryRowContext(ctx, `SELECT payload,selection FROM artwork_mediux_application WHERE owner=? AND id=? AND target>=0`, owner, id).Scan(&payload, &selection)
	if errors.Is(err, sql.ErrNoRows) {
		return MediUXApplication{}, "", core.ErrNotFound
	}
	if err != nil {
		return MediUXApplication{}, "", err
	}
	var app MediUXApplication
	if err := json.Unmarshal([]byte(payload), &app); err != nil {
		return MediUXApplication{}, "", err
	}
	rows, err := db.QueryContext(ctx, `SELECT asset.payload,asset.applied,asset.reverted,COALESCE(current.stamp,'')
		FROM artwork_mediux_asset asset LEFT JOIN catalog_manual_artwork current ON current.key=asset.target AND current.kind=asset.kind
		WHERE asset.application=? ORDER BY asset.asset`, id)
	if err != nil {
		return MediUXApplication{}, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var asset MediUXAppliedAsset
		var stamp, current string
		var reverted int
		if err := rows.Scan(&payload, &stamp, &reverted, &current); err != nil {
			return MediUXApplication{}, "", err
		}
		if err := json.Unmarshal([]byte(payload), &asset.MediUXPreviewAsset); err != nil {
			return MediUXApplication{}, "", err
		}
		asset.Version = current
		switch {
		case reverted != 0:
			asset.Status = "reverted"
		case stamp == current:
			asset.Status = "applied"
		default:
			asset.Status = "edited_after"
		}
		app.Assets = append(app.Assets, asset)
	}
	return app, selection, rows.Err()
}

func (a Source) RetryMediUXApplication(ctx context.Context, owner int64, id, choice string) (MediUXApplication, error) {
	app, saved, err := a.loadMediUXApplication(ctx, a.ManualArtworkDB, owner, id)
	if err == nil && saved != choice {
		return app, ErrMediUXChanged
	}
	return app, err
}

func (a Source) ReadMediUXApplication(ctx context.Context, owner int64, id string) (MediUXApplication, error) {
	app, _, err := a.loadMediUXApplication(ctx, a.ManualArtworkDB, owner, id)
	return app, err
}

func (a Source) ListMediUXApplications(ctx context.Context, owner int64, target core.RatingKey) ([]MediUXApplication, error) {
	target = ownerStorageKey(target)
	rows, err := a.ManualArtworkDB.QueryContext(ctx, `SELECT app.id FROM artwork_mediux_application app WHERE owner=? AND target>=0
		AND (CAST(? AS BIGINT)=0 OR target=? OR EXISTS(SELECT 1 FROM artwork_mediux_asset asset LEFT JOIN catalog_titles t ON t.key=asset.target
			WHERE (asset.target=? OR t.show_key=?) AND asset.application=app.id))
		ORDER BY created DESC,id DESC LIMIT 40`, owner, target, target, target, target)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]MediUXApplication, 0, len(ids))
	for _, id := range ids {
		app, err := a.ReadMediUXApplication(ctx, owner, id)
		if err != nil {
			return nil, err
		}
		out = append(out, app)
	}
	return out, nil
}

func (a Source) RevertMediUX(ctx context.Context, owner int64, id string, assets []string) (MediUXApplication, int, []MediUXConflict, error) {
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	app, choice, err := a.loadMediUXApplication(ctx, tx, owner, id)
	if err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	var restored int
	var conflicts []MediUXConflict
	chosen := 0
	var childKeys []int64
	for _, asset := range app.Assets {
		if asset.Status == "applied" && (len(assets) == 0 || slices.Contains(assets, asset.ID)) {
			childKeys = append(childKeys, int64(asset.Key))
		}
	}
	if err := a.lockOwnerTitles(ctx, tx, childKeys); err != nil {
		return app, 0, nil, err
	}
	for i := range app.Assets {
		asset := &app.Assets[i]
		if len(assets) != 0 && !slices.Contains(assets, asset.ID) {
			continue
		}
		chosen++
		if asset.Status == "edited_after" {
			conflicts = append(conflicts, MediUXConflict{asset.ID, asset.Status})
			continue
		}
		if asset.Status != "applied" {
			continue
		}
		if _, err := a.priorMediUXImage(ctx, tx, asset.Key, mediuxSlot(asset.Source.Kind), asset.Version); err != nil {
			if errors.Is(err, ErrMediUXChanged) {
				asset.Status = "edited_after"
				conflicts = append(conflicts, MediUXConflict{asset.ID, asset.Status})
				continue
			}
			return app, 0, nil, err
		}
		var old ownerArtworkRow
		if err := tx.QueryRowContext(ctx, `SELECT prior_data,prior_type,prior_stamp FROM artwork_mediux_asset WHERE application=? AND asset=?`,
			id, asset.ID).Scan(&old.data, &old.contentType, &old.stamp); err != nil {
			return MediUXApplication{}, 0, nil, err
		}
		kind := mediuxSlot(asset.Source.Kind)
		if old.stamp == "" && kind == frontend.ImageStill {
			old, err = ownerRow(ctx, tx, asset.Key, "still-source")
			if err != nil {
				return app, 0, nil, err
			}
		}
		if err := writeOwnerRow(ctx, tx, asset.Key, kind, old); err != nil {
			if app.LibraryBatch == "" || !errors.Is(err, core.ErrNotFound) {
				return MediUXApplication{}, 0, nil, err
			}
			// A removed episode has no catalogue slot for its previous still.
			// Clear its orphaned card and keep restoring the remaining artwork.
			if err := writeOwnerRow(ctx, tx, asset.Key, kind, ownerArtworkRow{}); err != nil {
				return MediUXApplication{}, 0, nil, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE artwork_mediux_asset SET reverted=1,prior_data=NULL,prior_type='',prior_stamp='' WHERE application=? AND asset=?`,
			id, asset.ID); err != nil {
			return MediUXApplication{}, 0, nil, err
		}
		asset.Status = "reverted"
		restored++
	}
	if len(assets) != 0 && chosen != len(assets) {
		return MediUXApplication{}, 0, nil, core.ErrNotFound
	}
	if len(assets) == 0 || !slices.ContainsFunc(app.Assets, func(asset MediUXAppliedAsset) bool {
		return asset.Status == "applied"
	}) {
		app.AutoSync = false
		app.Reverted = true
	}
	if err := saveMediUXApplication(ctx, tx, owner, app, choice, app.nextSync(a.now(), 12*time.Hour)); err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	if err := a.commitOwnerArtwork(tx); err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	return app, restored, conflicts, nil
}

func (a Source) UpdateMediUX(ctx context.Context, owner int64, id string, autoSync, skip *bool) (MediUXApplication, error) {
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return MediUXApplication{}, err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return MediUXApplication{}, err
	}
	app, choice, err := a.loadMediUXApplication(ctx, tx, owner, id)
	if err != nil {
		return MediUXApplication{}, err
	}
	if autoSync != nil {
		if *autoSync && !app.SyncAvailable() {
			return MediUXApplication{}, core.ErrUnsupported
		}
		app.AutoSync = *autoSync
	}
	if skip != nil {
		app.SkipTitleOverlays = *skip
	}
	if err := saveMediUXApplication(ctx, tx, owner, app, choice, app.nextSync(a.now(), 12*time.Hour)); err != nil {
		return MediUXApplication{}, err
	}
	return app, a.commitOwnerArtwork(tx)
}

// MediUXOverlayPolicy describes the applied owner source without reading its bytes.
func (a Source) MediUXOverlayPolicy(ctx context.Context, key core.RatingKey, kind string) (titled, skip bool) {
	revision := a.manualArtworkRevision(ctx, key, kind)
	return revision.titled, revision.skip
}

// SyncMediUX retains the first restore point for a slot, even across updates.
func (a Source) SyncMediUX(ctx context.Context, owner int64, id string, header mediux.Header, images []MediUXImage, automatic bool) (MediUXApplication, int, []MediUXConflict, error) {
	if a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return MediUXApplication{}, 0, nil, core.ErrNotAvailable
	}
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	if err := a.lockMediUXTitles(ctx, tx, images); err != nil {
		return MediUXApplication{}, 0, nil, err
	}
	app, choice, err := a.loadMediUXApplication(ctx, tx, owner, id)
	if err != nil {
		return app, 0, nil, err
	}
	if !app.SyncAvailable() || automatic && !app.AutoSync {
		return app, 0, nil, core.ErrUnsupported
	}
	byID := make(map[string]int, len(app.Assets))
	bySlot := make(map[ownerArtworkSlot]bool, len(app.Assets)+len(app.Excluded))
	active := make(map[MediUXSyncGroup]bool)
	for _, slot := range app.Excluded {
		bySlot[ownerArtworkSlot{ownerStorageKey(slot.Target), mediuxSlot(slot.Kind)}] = true
	}
	for i, asset := range app.Assets {
		byID[asset.ID] = i
		bySlot[ownerArtworkSlot{ownerStorageKey(asset.Key), mediuxSlot(asset.Source.Kind)}] = true
		if asset.Status == "applied" {
			active[asset.SyncGroup()] = true
		}
	}
	var conflicts []MediUXConflict
	var count int
	for _, image := range images {
		asset := image.Asset
		kind := mediuxSlot(asset.Source.Kind)
		slot := ownerArtworkSlot{ownerStorageKey(asset.Key), kind}
		if asset.Key == 0 || asset.Block != "" || kind == "" || !validArtworkUpload(image.Data, image.Type) {
			return app, 0, nil, core.ErrUnsupported
		}
		pos, exists := byID[asset.ID]
		if exists {
			current := app.Assets[pos]
			if current.Status != "applied" || current.Version != asset.Version || current.Key != asset.Key || current.SyncGroup() != asset.SyncGroup() {
				conflicts = append(conflicts, MediUXConflict{asset.ID, "edited_after"})
				continue
			}
		} else if bySlot[slot] || asset.Version != "" || !active[asset.SyncGroup()] ||
			(asset.Source.Kind != mediux.SeasonPoster && asset.Source.Kind != mediux.TitleCard) {
			conflicts = append(conflicts, MediUXConflict{asset.ID, "edited_after"})
			continue
		}
		prior, err := a.priorMediUXImage(ctx, tx, asset.Key, kind, asset.Version)
		if errors.Is(err, ErrMediUXChanged) {
			conflicts = append(conflicts, MediUXConflict{asset.ID, "edited_after"})
			continue
		}
		if err != nil {
			return app, 0, nil, err
		}
		if err := storeMediUXImage(ctx, tx, id, image, prior); err != nil {
			return app, 0, nil, err
		}
		asset.Version = mediuxStamp(id, image)
		result := MediUXAppliedAsset{asset, "applied"}
		if exists {
			app.Assets[pos] = result
		} else {
			app.Assets = append(app.Assets, result)
			bySlot[slot] = true
		}
		count++
	}
	if !header.UpdatedAt.Before(app.Header.UpdatedAt) {
		app.Header = header
	}
	if err := saveMediUXApplication(ctx, tx, owner, app, choice, app.nextSync(a.now(), 12*time.Hour)); err != nil {
		return app, 0, nil, err
	}
	if count == 0 {
		return app, 0, conflicts, tx.Commit()
	}
	return app, count, conflicts, a.commitOwnerArtwork(tx)
}

type MediUXSyncJob struct {
	ID    string
	Owner int64
}

func (a Source) DueMediUX(ctx context.Context) ([]MediUXSyncJob, error) {
	now := a.now()
	// The named cluster leader runs the queue. Reserving due rows prevents
	// a replacement leader from immediately retrying an interrupted pass.
	rows, err := a.ManualArtworkDB.QueryContext(ctx, `SELECT id,owner FROM artwork_mediux_application
		WHERE next_sync>0 AND next_sync<=? ORDER BY next_sync,id LIMIT 4`, now.Unix())
	if err != nil {
		return nil, err
	}
	var due []MediUXSyncJob
	for rows.Next() {
		var job MediUXSyncJob
		if err := rows.Scan(&job.ID, &job.Owner); err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var claimed []MediUXSyncJob
	for _, job := range due {
		result, err := a.ManualArtworkDB.ExecContext(ctx, `UPDATE artwork_mediux_application SET next_sync=?
			WHERE id=? AND next_sync>0 AND next_sync<=?`, now.Add(time.Hour).Unix(), job.ID, now.Unix())
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 1 {
			claimed = append(claimed, job)
		}
	}
	return claimed, nil
}

func (a Source) lockMediUXTitles(ctx context.Context, tx *sql.Tx, images []MediUXImage) error {
	if store.DialectOf(a.ManualArtworkDB) != store.Postgres {
		return nil
	}
	keys := make([]int64, 0, len(images))
	for _, image := range images {
		if !artworkCollectionKey(image.Asset.Key) {
			keys = append(keys, int64(image.Asset.Key))
		}
	}
	return a.lockOwnerTitles(ctx, tx, keys)
}
