package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/store"
)

const mediuxLibrarySelection = "library"

var ErrMediUXLibraryActive = errors.New("mediux: this library already has an application")

type MediUXLibrarySample struct {
	Key     string           `json:"key"`
	Title   string           `json:"title"`
	Creator string           `json:"creator"`
	Set     mediux.Ref       `json:"set"`
	Image   mediux.Art       `json:"image"`
	Kind    mediux.AssetKind `json:"kind"`
}

type MediUXLibraryJob struct {
	ID               string                `json:"id"`
	Options          mediux.LibraryOptions `json:"options"`
	Library          string                `json:"library"`
	Phase            string                `json:"phase"`
	Scanned          int                   `json:"scanned"`
	Eligible         int                   `json:"eligible"`
	Total            int                   `json:"total"`
	Done             int                   `json:"done"`
	Excluded         []string              `json:"excluded,omitempty"`
	Creators         []string              `json:"creators,omitempty"`
	WithSets         int                   `json:"withSets"`
	Processed        int                   `json:"processed"`
	Applied          int                   `json:"applied"`
	InitiallyApplied int                   `json:"initiallyApplied"`
	Restored         int                   `json:"restored"`
	Preserved        int                   `json:"preserved"`
	Skipped          int                   `json:"skipped"`
	Samples          []MediUXLibrarySample `json:"samples"`
	Started          bool                  `json:"started"`
	Waiting          bool                  `json:"waiting"`

	// Cursor and window are internal checkpoints. They travel with the job in
	// the existing application payload, independently of the applied assets.
	Cursor       core.RatingKey `json:"cursor,omitempty"`
	RevertCursor string         `json:"revertCursor,omitempty"`
	Media        core.MediaType `json:"media,omitempty"`
	Through      int64          `json:"through,omitempty"`
	Until        int64          `json:"until,omitempty"`
	Next         int64          `json:"next,omitempty"`
	stored       string
}

func (a Source) CreateMediUXLibrary(ctx context.Context, owner int64, job MediUXLibraryJob) (MediUXLibraryJob, error) {
	var err error
	job.ID, err = mediuxID()
	if err != nil {
		return job, err
	}
	body, err := json.Marshal(job)
	if err != nil {
		return job, err
	}
	job.stored = string(body)
	_, err = store.WorkDB(ctx, a.ManualArtworkDB).ExecContext(ctx, `INSERT INTO artwork_mediux_application
		(id,owner,target,created,next_sync,selection,payload) VALUES (?,?, -1,?,?,?,?)`,
		job.ID, owner, a.now().UnixMilli(), job.Next, mediuxLibrarySelection, string(body))
	return job, err
}

func readMediUXLibrary(ctx context.Context, db artworkQueryer, owner int64, id string) (MediUXLibraryJob, error) {
	var body string
	var job MediUXLibraryJob
	err := db.QueryRowContext(ctx, `SELECT payload FROM artwork_mediux_application WHERE id=? AND owner=? AND target=-1`, id, owner).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return job, core.ErrNotFound
	}
	if err != nil {
		return job, err
	}
	err = json.Unmarshal([]byte(body), &job)
	job.stored = body
	return job, err
}

func (a Source) ReadMediUXLibrary(ctx context.Context, owner int64, id string) (MediUXLibraryJob, error) {
	return readMediUXLibrary(ctx, store.WorkDB(ctx, a.ManualArtworkDB), owner, id)
}

func (job MediUXLibraryJob) SameCheckpoint(other MediUXLibraryJob) bool {
	return job.stored == other.stored
}

type mediuxLibraryWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (a Source) SaveMediUXLibrary(ctx context.Context, owner int64, job *MediUXLibraryJob) error {
	return saveMediUXLibrary(ctx, store.WorkDB(ctx, a.ManualArtworkDB), owner, job)
}

// StartMediUXLibraryApply serializes approval of previews for the same
// scope so only one application can own its artwork and one-time additions.
func (a Source) StartMediUXLibraryApply(ctx context.Context, owner int64, job *MediUXLibraryJob) error {
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT payload FROM artwork_mediux_application
		WHERE owner=? AND target=-1 AND id<>?`, owner, job.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		var other MediUXLibraryJob
		if err := rows.Scan(&body); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(body), &other); err != nil {
			return err
		}
		if other.Started && other.Phase != "reverted" && other.Options.LibraryID == job.Options.LibraryID &&
			(other.Options.LibraryID != 0 || other.Options.Type == job.Options.Type) {
			return ErrMediUXLibraryActive
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	staged := *job
	if err := saveMediUXLibrary(ctx, tx, owner, &staged); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	job.stored = staged.stored
	return nil
}

func saveMediUXLibrary(ctx context.Context, db mediuxLibraryWriter, owner int64, job *MediUXLibraryJob) error {
	next, err := json.Marshal(job)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `UPDATE artwork_mediux_application
		SET next_sync=?,payload=? WHERE id=? AND owner=? AND target=-1 AND payload=?`,
		job.Next, string(next), job.ID, owner, job.stored)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMediUXChanged
	}
	job.stored = string(next)
	return nil
}

// A catalogue title can join a custom library long after it was added to
// Ether (for example, when a collection gains an existing movie). Store a
// compact per-job membership checkpoint in the existing asset table. The
// job cursor and the processed keys move forward in the same transaction.
func (a Source) CheckpointMediUXLibrary(ctx context.Context, owner int64, job *MediUXLibraryJob, seen []int64) error {
	if len(seen) == 0 {
		return a.SaveMediUXLibrary(ctx, owner, job)
	}
	db := store.WorkDB(ctx, a.ManualArtworkDB)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	staged := *job
	if err := saveMediUXLibrary(ctx, tx, owner, &staged); err != nil {
		return err
	}
	source, arg := store.IntegerKeyRows(store.DialectOf(db), seen)
	if _, err := tx.ExecContext(ctx, `WITH known(k) AS (`+source+`) INSERT INTO artwork_mediux_asset
		(application,asset,target,kind,payload,applied,prior_type,prior_stamp)
		SELECT ?, CAST(k AS TEXT), k, 'library-membership', '', '', '', '' FROM known WHERE 1=1
		ON CONFLICT(application,asset) DO NOTHING`, arg, job.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	job.stored = staged.stored
	return nil
}

func (a Source) MediUXLibrarySeen(ctx context.Context, id string, candidates []int64) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool)
	if len(candidates) == 0 {
		return out, nil
	}
	db := store.WorkDB(ctx, a.ManualArtworkDB)
	source, arg := store.IntegerKeyRows(store.DialectOf(db), candidates)
	rows, err := db.QueryContext(ctx, `WITH known(k) AS (`+source+`) SELECT a.target FROM artwork_mediux_asset a
		WHERE a.application=? AND a.asset IN (SELECT CAST(k AS TEXT) FROM known)`, arg, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

func (a Source) ClearMediUXLibrarySeen(ctx context.Context, id string) error {
	const limit = 500
	db := store.WorkDB(ctx, a.ManualArtworkDB)
	for {
		result, err := db.ExecContext(ctx, `DELETE FROM artwork_mediux_asset
			WHERE application=? AND asset IN (SELECT asset FROM artwork_mediux_asset
				WHERE application=? AND kind='library-membership' ORDER BY asset LIMIT ?)`, id, id, limit)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if n < limit || err != nil {
			return err
		}
	}
}

func (a Source) ListMediUXLibraries(ctx context.Context, owner int64) ([]MediUXLibraryJob, error) {
	// Show the current operation for each scope even if many newer previews
	// exist elsewhere. A running or stopped application takes precedence over
	// a newer draft because it still owns the scope's rollback.
	libraryID := "json_extract(payload,'$.options.libraryId')"
	media := "json_extract(payload,'$.options.type')"
	started := "json_extract(payload,'$.started')"
	phase := "json_extract(payload,'$.phase')"
	if store.DialectOf(a.ManualArtworkDB) == store.Postgres {
		libraryID = "(payload::jsonb->'options'->>'libraryId')"
		media = "(payload::jsonb->'options'->>'type')"
		started = "CAST(payload::jsonb->>'started' AS BOOLEAN)"
		phase = "(payload::jsonb->>'phase')"
	}
	rows, err := a.ManualArtworkDB.QueryContext(ctx, `SELECT payload FROM (
		SELECT payload, created, id, ROW_NUMBER() OVER (
			PARTITION BY `+libraryID+`, CASE WHEN CAST(`+libraryID+` AS BIGINT)=0 THEN `+media+` ELSE '' END
			ORDER BY CASE WHEN (`+started+`) IS TRUE AND `+phase+`<>'reverted' THEN 0 ELSE 1 END, created DESC,id DESC
		) AS scope_order FROM artwork_mediux_application WHERE owner=? AND target=-1
	) scopes WHERE scope_order=1 ORDER BY created DESC,id DESC`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MediUXLibraryJob{}
	for rows.Next() {
		var job MediUXLibraryJob
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &job); err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (a Source) DueMediUXLibrary(ctx context.Context) (MediUXSyncJob, error) {
	var job MediUXSyncJob
	err := store.WorkDB(ctx, a.ManualArtworkDB).QueryRowContext(ctx, `SELECT id,owner FROM artwork_mediux_application
		WHERE target=-1 AND next_sync>0 AND next_sync<=? ORDER BY next_sync,id LIMIT 1`, a.now().Unix()).Scan(&job.ID, &job.Owner)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	return job, err
}

// Child IDs are deterministic so an interrupted pass can safely replay the
// title whose artwork committed before the job's cursor did.
func MediUXLibraryChild(batch string, key core.RatingKey) string {
	return batch + "." + key.String()
}

func (a Source) NextMediUXLibraryChild(ctx context.Context, owner int64, batch, after string) (string, error) {
	// Child keys are positive int64s in decimal. Keep the same punctuation
	// in both bounds so the primary-key range also works when PostgreSQL
	// sorts punctuation differently from SQLite's binary collation.
	prefix := batch + "."
	if after == "" {
		after = prefix + "0"
	}
	var id string
	err := store.WorkDB(ctx, a.ManualArtworkDB).QueryRowContext(ctx, `SELECT id FROM artwork_mediux_application
		WHERE id>? AND id<? AND owner=? AND selection=? ORDER BY id LIMIT 1`,
		after, prefix+"9999999999999999999", owner, batch).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	return id, err
}

// Extracted episode fallback stills have the same stamp as their stored
// source. They are eligible and remain available to the existing revert path.
const mediuxLibraryChosen = `a.kind NOT IN ('still-source') AND
	(a.kind<>'still' OR NOT EXISTS (SELECT 1 FROM catalog_manual_artwork s
		WHERE s.key=a.key AND s.kind='still-source' AND s.stamp=a.stamp)
	 OR EXISTS (SELECT 1 FROM catalog_title_overrides o WHERE o.key=a.key AND o.field='stillImage'))`

const mediuxLibraryProtectedSQL = `SELECT
	EXISTS(SELECT 1 FROM catalog_manual_artwork a WHERE a.key=? AND ` + mediuxLibraryChosen + `) OR
	EXISTS(SELECT 1 FROM catalog_titles t JOIN catalog_manual_artwork a ON a.key=t.key
	       WHERE t.show_key=? AND ` + mediuxLibraryChosen + `)`

func (a Source) MediUXLibraryProtected(ctx context.Context, key core.RatingKey) (bool, error) {
	var protected bool
	key = ownerStorageKey(key)
	err := store.WorkDB(ctx, a.ManualArtworkDB).QueryRowContext(ctx, mediuxLibraryProtectedSQL, key, key).Scan(&protected)
	return protected, err
}

func (a Source) checkMediUXLibraryApply(ctx context.Context, tx *sql.Tx, owner int64, p MediUXPreview) error {
	// No-op UPDATE holds the PostgreSQL row lock until artwork commits.
	// SQLite already holds the writer slot through the owner artwork gate.
	result, err := tx.ExecContext(ctx, `UPDATE artwork_mediux_application SET next_sync=next_sync
		WHERE id=? AND owner=? AND target=-1`, p.LibraryBatch, owner)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrNotFound
	}
	batch, err := readMediUXLibrary(ctx, tx, owner, p.LibraryBatch)
	if err != nil {
		return err
	}
	if batch.Phase != "applying" && batch.Phase != "adding" {
		return ErrMediUXChanged
	}
	var protected bool
	key := ownerStorageKey(p.Target)
	if err := tx.QueryRowContext(ctx, mediuxLibraryProtectedSQL, key, key).Scan(&protected); err != nil {
		return err
	}
	if protected {
		return ErrMediUXChanged
	}
	for _, kind := range []string{"poster", "backdrop", "logo"} {
		if ownerFileStamp(a.ownerPath(key, kind)) != "" {
			return ErrMediUXChanged
		}
	}
	for _, asset := range p.Assets {
		if ownerFileStamp(a.ownerPath(asset.Key, mediuxSlot(asset.Source.Kind))) != "" {
			return ErrMediUXChanged
		}
	}
	return nil
}

func (a Source) MediUXLibraryHasOwnerFile(ctx context.Context, key core.RatingKey, kinds ...string) bool {
	for _, kind := range kinds {
		if a.selectedOwnerPath(ctx, key, kind) != "" {
			return true
		}
	}
	return false
}
