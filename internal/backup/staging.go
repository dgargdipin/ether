package backup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

type checkProgressKey struct{}

// WithCheckProgress observes reading a saved backup and its subsequent checks.
func WithCheckProgress(ctx context.Context, report func(done, total int64)) context.Context {
	return context.WithValue(ctx, checkProgressKey{}, report)
}

type progressReader struct {
	io.Reader
	done, total int64
	reported    int64
	report      func(int64, int64)
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.done += int64(n)
	if n > 0 && (r.done-r.reported >= 1<<20 || r.done >= r.total) {
		r.reported = r.done
		r.report(min(r.done, r.total), r.total)
	}
	return n, err
}

// Staged is a validated bundle waiting in a staging folder.
type Staged struct {
	// ID is the staging folder's name in the data directory.
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
	// Created is when the backup was taken.
	Created      time.Time `json:"created"`
	EtherVersion string    `json:"etherVersion,omitempty"`
	NewerSchema  bool      `json:"newerSchema,omitempty"`
	NewerEther   bool      `json:"newerEther,omitempty"`
	// Logical is set for a PostgreSQL-style dump: it is imported into
	// this server's own database when it starts.
	Logical      bool  `json:"logical,omitempty"`
	Size         int64 `json:"size"`
	OnAirSkipped bool  `json:"onairSkipped,omitempty"`
	OnAirMissing int   `json:"onairMissing,omitempty"`
	// Path is the staging folder, for the guided restore on a cluster.
	Path string `json:"path"`
}

// errNotStaged means a staging folder named in a request does not exist.
var errNotStaged = errors.New("no such prepared backup")

// newStagingDir names a fresh staging folder in dataDir.
func newStagingDir(dataDir string) string {
	return filepath.Join(dataDir, StagedPrefix+time.Now().UTC().Format("20060102T150405.000000000"))
}

// StageUpload validates an encrypted uploaded bundle into a new staging folder
// in dataDir.
func StageUpload(ctx context.Context, dataDir string, r io.Reader, password, source string) (Staged, error) {
	body := bufio.NewReaderSize(r, 64<<10)
	head, _ := body.Peek(len(encMagic))
	dest := newStagingDir(dataDir)
	if !IsEncrypted(head) {
		return Staged{}, errors.New("upload an encrypted backup")
	}
	err := RestoreEncrypted(ctx, body, password, dest)
	if err != nil {
		return Staged{}, err
	}
	return describeCheckedStaged(ctx, dataDir, filepath.Base(dest), "upload", source)
}

// StageSnapshot validates a bundle kept on this server into a staging
// folder.
func (s *Service) StageSnapshot(ctx context.Context, name string) (Staged, error) {
	if filepath.Base(name) != name || !strings.HasPrefix(name, "ether-") || !strings.HasSuffix(name, ".tar.gz") {
		return Staged{}, os.ErrNotExist
	}
	path, err := s.locate(ctx, name)
	if err != nil {
		return Staged{}, err
	}
	return stageFile(ctx, filepath.Dir(s.configPath), path)
}

// LocalSnapshots lists the bundles kept in a standalone server's data
// directory, read without its database (a start that failed).
func LocalSnapshots(dataDir string) ([]Snapshot, error) {
	return listDir(filepath.Join(dataDir, "backups"))
}

// StageLocal validates a bundle kept in a standalone server's data
// directory (LocalSnapshots) into a staging folder.
func StageLocal(ctx context.Context, dataDir, name string) (Staged, error) {
	if filepath.Base(name) != name || !strings.HasPrefix(name, "ether-") || !strings.HasSuffix(name, ".tar.gz") {
		return Staged{}, os.ErrNotExist
	}
	return stageFile(ctx, dataDir, filepath.Join(dataDir, "backups", name))
}

func stageFile(ctx context.Context, dataDir, path string) (Staged, error) {
	f, err := os.Open(path)
	if err != nil {
		return Staged{}, err
	}
	defer f.Close()
	dest := newStagingDir(dataDir)
	if err := RestoreBundle(ctx, f, dest); err != nil {
		return Staged{}, err
	}
	return describeCheckedStaged(ctx, dataDir, filepath.Base(dest), "snapshot", filepath.Base(path))
}

// describeStaged summarises a staging folder from its manifest.
func describeStaged(dataDir, id, kind, source string) (Staged, error) {
	dir := filepath.Join(dataDir, id)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return Staged{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Staged{}, err
	}
	st := Staged{
		ID: id, Kind: kind, Source: source, Created: m.Created, Logical: m.Dialect != "", Path: dir,
		EtherVersion: m.EtherVersion, OnAirSkipped: m.OnAirSkipped, OnAirMissing: m.OnAirMissing,
	}
	if fi, ok := statOK(filepath.Join(dir, dbEntry(m.Dialect))); ok {
		st.Size = fi.Size()
	}
	// Remember where the bundle came from for the confirmation and report.
	_ = writeJSON(filepath.Join(dir, "staged.json"), st)
	return st, nil
}

func describeCheckedStaged(ctx context.Context, dataDir, id, kind, source string) (Staged, error) {
	st, err := describeStaged(dataDir, id, kind, source)
	if err != nil {
		return Staged{}, err
	}
	entry := "ether.db"
	if st.Logical {
		entry = LogicalDumpFile
	}
	migrations, err := stagedMigrations(ctx, filepath.Join(st.Path, entry), st.Logical)
	if err != nil {
		_ = DiscardStaged(dataDir, id)
		return Staged{}, err
	}
	known := store.KnownMigrations()
	for component, level := range migrations {
		if level > known[component] {
			st.NewerSchema = true
			break
		}
	}
	return st, nil
}

// CompareEtherVersion marks whether the backup came from a newer release.
func (st *Staged) CompareEtherVersion(running string) {
	order, err := updater.CompareVersions(st.EtherVersion, running)
	st.NewerEther = err == nil && order > 0
}

func stagedMigrations(ctx context.Context, path string, logical bool) (map[string]int, error) {
	if logical {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		header, err := store.ReadLogicalHeader(f)
		return header.Migrations, err
	}
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return store.AppliedMigrations(ctx, db)
}

// StagedInfo returns the summary of a staging folder.
func StagedInfo(dataDir, id string) (Staged, error) {
	if filepath.Base(id) != id || !strings.HasPrefix(id, StagedPrefix) {
		return Staged{}, errNotStaged
	}
	var st Staged
	if err := readJSON(filepath.Join(dataDir, id, "staged.json"), &st); err != nil {
		return Staged{}, errNotStaged
	}
	return st, nil
}

// DiscardStaged removes a staging folder the owner decided not to restore.
func DiscardStaged(dataDir, id string) error {
	if filepath.Base(id) != id || !strings.HasPrefix(id, StagedPrefix) {
		return errNotStaged
	}
	if p, _ := ReadPending(dataDir); p != nil && p.Staged == id {
		return errors.New("this backup is about to be restored")
	}
	stage := filepath.Join(dataDir, id)
	storage, err := liveRestoreStorage(dataDir)
	if err != nil {
		return err
	}
	if storage.inside(stage) {
		return errors.New("this folder holds live server files")
	}
	return os.RemoveAll(stage)
}

// CleanStaged removes staging folders older than age that no restore is
// waiting for: each holds a whole database.
func CleanStaged(dataDir string, age time.Duration) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return
	}
	p, err := ReadPending(dataDir)
	if err != nil {
		return
	}
	storage, err := liveRestoreStorage(dataDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), StagedPrefix) || (p != nil && p.Staged == e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > age {
			stage := filepath.Join(dataDir, e.Name())
			if !storage.inside(stage) {
				_ = os.RemoveAll(stage)
			}
		}
	}
}

// restoreStorage protects an explicitly configured (or previously restored)
// live directory even when its parent looks like a staging folder.
type restoreStorage []string

func liveRestoreStorage(dataDir string) (restoreStorage, error) {
	cfg, err := config.Read(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(filepath.Join(dataDir, "config.json")); errors.Is(statErr, os.ErrNotExist) {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return restoreStorage{cfg.EffectiveCache().Dir, cfg.Transcode.TempDir}, nil
}

func (storage restoreStorage) inside(stage string) bool {
	realStage := storagePath(stage)
	for _, dir := range storage {
		if dir == "" {
			continue
		}
		if withinPath(stage, dir) || withinPath(realStage, storagePath(dir)) {
			return true
		}
	}
	return false
}

func withinPath(parent, dir string) bool {
	absParent, err := filepath.Abs(parent)
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absParent, absDir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Resolve symlinks even if the final storage directory has yet to be created.
func storagePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(storagePath(parent), filepath.Base(abs))
}

// PrepareStaged makes a staged bundle's settings fit this server before it
// is restored here: the listening port and address stay this server's (so
// the console reconnects after the restart), and the database setting is
// cleared, because a guided restore only replaces a standalone server's own
// database (a cluster's dump is imported into it).
func PrepareStaged(dataDir, id string, current config.Server) error {
	if _, err := StagedInfo(dataDir, id); err != nil {
		return err
	}
	return config.PrepareRestoreSettings(filepath.Join(dataDir, id), dataDir, current)
}

// RequestStaged records a pending restore of a staging folder.
func RequestStaged(dataDir, id string) error {
	st, err := StagedInfo(dataDir, id)
	if err != nil {
		return err
	}
	return RequestRestore(dataDir, Pending{
		Staged: id, Kind: st.Kind, Source: st.Source, BackupCreated: st.Created,
		OnAirSkipped: st.OnAirSkipped, OnAirMissing: st.OnAirMissing,
	})
}

// OneClick reports whether this server can restore in place: only a
// standalone server, whose database is a file in its own data directory. A
// cluster node shares a PostgreSQL database with the other nodes, so
// replacing it is a guided, cluster-wide procedure.
func (s *Service) OneClick() bool {
	return s.clusterNode() == nil && store.DialectOf(s.db) != store.Postgres
}
