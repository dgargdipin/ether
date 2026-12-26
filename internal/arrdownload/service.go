package arrdownload

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("arr_download", 1, `
CREATE TABLE arr_download_connections (
 connection_id TEXT PRIMARY KEY, secret TEXT NOT NULL,
 target TEXT NOT NULL DEFAULT '', registration_fingerprint TEXT NOT NULL DEFAULT '', registration_at BIGINT NOT NULL DEFAULT 0, torrent_client INTEGER NOT NULL DEFAULT 0, usenet_client INTEGER NOT NULL DEFAULT 0, registered INTEGER NOT NULL DEFAULT 0,
 last_grab BIGINT NOT NULL DEFAULT 0, registration_error TEXT NOT NULL DEFAULT '', grab_error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE arr_download_categories (
 connection_id TEXT NOT NULL, name TEXT NOT NULL, PRIMARY KEY(connection_id, name)
);
CREATE TABLE arr_download_jobs (
 connection_id TEXT NOT NULL, protocol TEXT NOT NULL, id TEXT NOT NULL,
 name TEXT NOT NULL, category TEXT NOT NULL, path TEXT NOT NULL, local_root TEXT NOT NULL,
 files TEXT NOT NULL, failure TEXT NOT NULL, removed INTEGER NOT NULL DEFAULT 0, created BIGINT NOT NULL,
 PRIMARY KEY(connection_id, protocol, id)
);
CREATE INDEX arr_download_history ON arr_download_jobs(connection_id, protocol, removed, created);
`)
	store.Register("arr_download", 2, `
ALTER TABLE arr_download_connections ADD COLUMN setup_address TEXT NOT NULL DEFAULT '';
ALTER TABLE arr_download_connections ADD COLUMN setup_path TEXT NOT NULL DEFAULT '';
ALTER TABLE arr_download_connections ADD COLUMN folder_state TEXT NOT NULL DEFAULT '';
`)
	store.Register("arr_download", 6, `
ALTER TABLE arr_download_connections ADD COLUMN last_successful_grab_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE arr_download_connections ADD COLUMN last_grab_error_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE arr_download_connections ADD COLUMN grab_error_action TEXT NOT NULL DEFAULT '';
UPDATE arr_download_connections SET
 last_successful_grab_at=CASE WHEN grab_error='' THEN last_grab * 1000000 ELSE 0 END,
 last_grab_error_at=CASE WHEN grab_error<>'' THEN last_grab * 1000000 ELSE 0 END,
 grab_error_action=CASE
   WHEN grab_error='Ether ran out of time checking the download. Try again.' THEN 'retry'
   WHEN grab_error='The download has too many missing pieces' THEN 'failed_history'
   ELSE '' END;
`)
}

type Source interface {
	Prepare(context.Context, Grab) (Prepared, error)
	Resolve(context.Context, string, Prepared) ([]File, error)
	Pin(context.Context, string, []File) error
	Open(context.Context, core.Release) (core.MediaSource, error)
}

type Prepared struct {
	ID, Name          string
	Release           core.Release
	ReleaseHold       func()   // optional vault hold, released after publication or failure
	SparseUsenetFiles []string // dropped file names from this submission, before vault deduplication
}

type Service struct {
	DB     *sql.DB
	Lookup func(string) (config.ArrIntegration, bool)
	Source Source
	// Serialize publishing and deleting the same job folder.
	jobs [64]sync.Mutex
}

var jobHashSeed = maphash.MakeSeed()

func (s *Service) jobLock(id string) *sync.Mutex {
	return &s.jobs[maphash.String(jobHashSeed, id)%uint64(len(s.jobs))]
}

const usenetImportTimeoutMessage = "Ether ran out of time checking the download."

var errUsenetImportTimeout = errors.New(usenetImportTimeoutMessage + " Try again.")

var errReleaseFolderExists = errors.New("Ether could not create the release folder")

const (
	grabRetry         = "retry"
	grabFailedHistory = "failed_history"
)

type Status struct {
	Registered           bool   `json:"registered"`
	LastGrab             int64  `json:"lastGrab,omitempty"`
	LastSuccessfulGrabAt int64  `json:"lastSuccessfulGrabAt,omitempty"` // Unix microseconds
	LastGrabErrorAt      int64  `json:"lastGrabErrorAt,omitempty"`      // Unix microseconds
	GrabError            string `json:"grabError,omitempty"`
	GrabErrorAction      string `json:"grabErrorAction,omitempty"`
	RegistrationError    string `json:"registrationError,omitempty"`
	LastError            string `json:"lastError,omitempty"`
	EtherURL             string `json:"etherUrl,omitempty"`
	FolderPath           string `json:"folderPath,omitempty"`
	FolderState          string `json:"folderState,omitempty"`
}

// Status describes the latest check. Connection keeps using the last verified
// address for links to files that Ether has already published.
func (s *Service) Status(ctx context.Context, id string) Status {
	var status Status
	_ = s.DB.QueryRowContext(ctx, `SELECT registered,last_grab,last_successful_grab_at,
 last_grab_error_at,grab_error,grab_error_action,registration_error,
 CASE WHEN registration_error<>'' OR (registered=0 AND folder_state='') THEN '' ELSE setup_address END,
 CASE WHEN folder_state='' THEN '' ELSE setup_path END, folder_state
 FROM arr_download_connections WHERE connection_id=?`, id).Scan(
		&status.Registered, &status.LastGrab, &status.LastSuccessfulGrabAt,
		&status.LastGrabErrorAt, &status.GrabError, &status.GrabErrorAction, &status.RegistrationError,
		&status.EtherURL, &status.FolderPath, &status.FolderState)
	if status.LastGrabErrorAt <= status.LastSuccessfulGrabAt {
		status.GrabError, status.GrabErrorAction = "", ""
	}
	status.LastError = status.RegistrationError
	if status.LastError == "" {
		status.LastError = status.GrabError
	}
	return status
}

func (s *Service) Secret(ctx context.Context, id string) (string, error) {
	var secret string
	err := s.DB.QueryRowContext(ctx, `SELECT secret FROM arr_download_connections WHERE connection_id=?`, id).Scan(&secret)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = s.DB.ExecContext(ctx, `INSERT INTO arr_download_connections(connection_id,secret) VALUES(?,?) ON CONFLICT DO NOTHING`, id, rand.Text()); err != nil {
			return "", err
		}
		err = s.DB.QueryRowContext(ctx, `SELECT secret FROM arr_download_connections WHERE connection_id=?`, id).Scan(&secret)
	}
	return secret, err
}

func (s *Service) Connection(ctx context.Context, id string) (Connection, bool) {
	row, ok := s.Lookup(id)
	if !ok {
		return Connection{}, false
	}
	c := Connection{ID: id, Enabled: row.HandlesDownloads() && !row.Disabled}
	var folderState string
	var registered bool
	err := s.DB.QueryRowContext(ctx, `SELECT secret,setup_address,setup_path,folder_state,registered FROM arr_download_connections WHERE connection_id=?`, id).Scan(&c.Secret, &c.EtherURL, &c.Path, &folderState, &registered)
	c.FolderMissing = folderState == "missing"
	c.SetupPending = folderState != "" && !registered
	if c.Path == "" {
		c.Path = mappedRoot(row)
	}
	if c.EtherURL == "" {
		c.EtherURL = row.DownloadClient.EtherURL
	}
	return c, err == nil
}

func mappedRoot(row config.ArrIntegration) string {
	root := row.DownloadClient.RemotePath
	if root == "" {
		root = row.DownloadClient.CompletedPath
	}
	return remoteJoin(root, row.ID)
}

func remoteJoin(root string, names ...string) string {
	if strings.Contains(root, "\\") {
		return strings.TrimRight(root, "\\/") + "\\" + strings.Join(names, "\\")
	}
	return path.Join(append([]string{root}, names...)...)
}

func safeName(name string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" || name == "/" {
		return "release"
	}
	name = truncateName(name, "", 240)
	if name == "" {
		return "release"
	}
	return name
}

func truncateName(stem, suffix string, limit int) string {
	if len(stem)+len(suffix) > limit {
		end := limit - len(suffix)
		if end <= 0 {
			return suffix
		}
		if end < len(stem) {
			for end > 0 && !utf8.RuneStart(stem[end]) {
				end--
			}
			stem = strings.TrimRight(stem[:end], ". ")
		}
	}
	return stem + suffix
}

func streamFilename(name string) string {
	return filepath.FromSlash(name) + ".strm"
}

func videoFiles(files []File) ([]File, error) {
	out := make([]File, 0, len(files))
	seen := map[string]bool{}
	for _, file := range files {
		original := strings.ReplaceAll(file.Name, "\\", "/")
		ext := path.Ext(original)
		if !nzb.IsVideoExt(strings.TrimPrefix(ext, ".")) {
			continue
		}
		parts := strings.Split(original, "/")
		dirs := make([]string, 0, len(parts)-1)
		for _, part := range parts[:len(parts)-1] {
			if part != "" && part != "." && part != ".." {
				dirs = append(dirs, safeName(part))
			}
		}
		dir := path.Join(dirs...)
		stem := safeName(strings.TrimSuffix(parts[len(parts)-1], ext))
		name := path.Join(dir, truncateName(stem, ext, 240))
		for n := 2; seen[strings.ToLower(name)]; n++ {
			name = path.Join(dir, truncateName(stem, fmt.Sprintf(" (%d)%s", n, ext), 240))
		}
		file.Name = name
		seen[strings.ToLower(name)] = true
		out = append(out, file)
	}
	if len(out) == 0 {
		return nil, errors.New("The release has no playable video files")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Service) Add(ctx context.Context, c Connection, g Grab) (Job, error) {
	row, ok := s.Lookup(c.ID)
	if !ok || row.Disabled || !row.HandlesDownloads() {
		return Job{}, errors.New("Ether's download client is disabled")
	}
	if c.FolderMissing {
		return Job{}, errors.New("The completed folder is not visible to Radarr or Sonarr")
	}
	if c.EtherURL == "" || c.SetupPending {
		return Job{}, errors.New("Ether is still checking the download client address")
	}
	// Servarr submits one descriptor at a time.
	if g.Category == "" {
		g.Category = Category
	}
	if !validCategory(g.Category) {
		return Job{}, errCategory
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	job := Job{Category: g.Category}
	var prepared Prepared
	var prepareErr error
	if g.Protocol == core.ProtocolUsenet {
		data := g.Data
		if len(data) == 0 {
			data = []byte(g.URL)
		}
		hash := sha256.Sum256(data)
		job.ID = "SABnzbd_nzo_" + hex.EncodeToString(hash[:16])
	} else {
		prepared, prepareErr = s.Source.Prepare(ctx, g)
		job.ID = prepared.ID
		if !validID(job.ID) {
			if prepareErr != nil {
				return Job{}, prepareErr
			}
			return Job{}, errors.New("The release has no valid download ID")
		}
	}

	lock := s.jobLock(job.ID)
	lock.Lock()
	defer lock.Unlock()
	root := filepath.Join(row.DownloadClient.CompletedPath, row.ID)
	job, err := s.addLocked(ctx, c, g, root, job, prepared, prepareErr)
	if err != nil {
		if g.Protocol == core.ProtocolUsenet && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			statusCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			s.noteGrab(statusCtx, c.ID, usenetImportTimeoutMessage, grabRetry)
			return job, errUsenetImportTimeout
		}
		return job, err
	}
	if job.Failure != "" && g.Protocol != core.ProtocolUsenet {
		return job, errors.New(job.Failure)
	}
	return job, nil
}

func (s *Service) addLocked(ctx context.Context, c Connection, g Grab, root string, job Job, prepared Prepared, prepareErr error) (Job, error) {
	state, existing, missing, firstIndex, err := s.checkManifest(ctx, c, g.Protocol, root, job.ID)
	if err != nil {
		return job, err
	}
	if state == manifestConflicting {
		return job, errReleaseFolderExists
	}
	if state == manifestComplete || state == manifestRepairable {
		if state == manifestRepairable {
			if err := repairManifest(root, c, existing, missing, firstIndex); err != nil {
				return job, err
			}
		}
		existing.Category, existing.Failure = job.Category, ""
		existing.Path = remoteJoin(c.Path, existing.ID, existing.Name)
		if _, err := s.DB.ExecContext(ctx, `UPDATE arr_download_jobs SET category=?,path=?,failure='',removed=0
 WHERE connection_id=? AND protocol=? AND id=?`, existing.Category, existing.Path, c.ID, g.Protocol, existing.ID); err != nil {
			return job, errSaveCompleted
		}
		s.applyPendingPin(ctx, c.ID, g.Protocol, existing)
		s.noteGrab(ctx, c.ID, "", "")
		return existing, nil
	}

	if g.Protocol == core.ProtocolUsenet {
		prepared, prepareErr = s.Source.Prepare(ctx, g)
	}
	if prepared.ReleaseHold != nil {
		defer prepared.ReleaseHold()
	}
	job.Name = prepared.Name
	if job.Name == "" {
		job.Name = strings.TrimSuffix(g.Name, ".nzb")
	}
	err = prepareErr
	if err == nil {
		job.Files, err = s.Source.Resolve(ctx, c.ID, prepared)
	}
	if err == nil {
		job.Files, err = videoFiles(job.Files)
		if job.Name == "" && len(job.Files) == 1 {
			job.Name = strings.TrimSuffix(path.Base(job.Files[0].Name), path.Ext(job.Files[0].Name))
		}
	}
	if g.Protocol == core.ProtocolUsenet {
		// Return an add error so Arr can retry without blocklisting a failed job.
		if ctx.Err() != nil {
			return job, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return job, err
		}
	}
	job.Name = safeName(job.Name)
	storageCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err == nil {
		err = s.complete(storageCtx, root, c, g.Protocol, &job)
	}
	if errors.Is(err, errReleaseFolderExists) {
		return job, err
	}
	if err != nil {
		job.Failure = err.Error()
		job.Files, job.Path = nil, ""
		if saveErr := saveJob(storageCtx, s.DB, c.ID, g.Protocol, root, job); saveErr != nil {
			return job, failureSaveError{cause: err, storage: saveErr}
		}
	} else {
		s.applyPendingPin(storageCtx, c.ID, g.Protocol, job)
	}
	action := ""
	if job.Failure != "" && g.Protocol == core.ProtocolUsenet {
		action = grabFailedHistory
	}
	s.noteGrab(storageCtx, c.ID, job.Failure, action)
	return job, nil
}

type failureSaveError struct {
	cause, storage error
}

func (e failureSaveError) Error() string {
	return e.cause.Error() + ". Ether could not save the failed download"
}

func (e failureSaveError) Unwrap() []error {
	return []error{e.cause, e.storage}
}

func (s *Service) noteGrab(ctx context.Context, connection, failure, action string) {
	now := time.Now()
	var err error
	if failure == "" {
		_, err = s.DB.ExecContext(ctx, `UPDATE arr_download_connections SET
 last_grab=CASE WHEN last_grab<? THEN ? ELSE last_grab END, last_successful_grab_at=?
 WHERE connection_id=? AND last_successful_grab_at<?`, now.Unix(), now.Unix(), now.UnixMicro(), connection, now.UnixMicro())
	} else {
		_, err = s.DB.ExecContext(ctx, `UPDATE arr_download_connections SET
 last_grab=CASE WHEN last_grab<? THEN ? ELSE last_grab END,
 last_grab_error_at=?, grab_error=?, grab_error_action=?
 WHERE connection_id=? AND last_grab_error_at<=?`, now.Unix(), now.Unix(), now.UnixMicro(), failure, action, connection, now.UnixMicro())
	}
	if err != nil {
		slog.Warn("Could not update Arr download status", "connection", connection, "err", err)
	}
}

func (s *Service) complete(ctx context.Context, root string, c Connection, protocol string, job *Job) error {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return errors.New("Ether could not create the completed folder")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return errors.New("Ether could not open the completed folder")
	}
	defer dir.Close()
	staging := ".grab-" + rand.Text()
	if err := dir.Mkdir(staging, 0o750); err != nil {
		return errReleaseFolderExists
	}
	defer func() { _ = dir.RemoveAll(staging) }()
	folder := filepath.Join(staging, job.Name)
	if err := dir.Mkdir(folder, 0o750); err != nil {
		return errReleaseFolderExists
	}
	firstIndex, err := s.nextStreamIndex(ctx, c.ID, protocol, job.ID)
	if err != nil {
		return errors.New("Ether could not assign stream links")
	}
	for i, file := range job.Files {
		name := filepath.Join(folder, streamFilename(file.Name))
		if err := writeStream(dir, name, streamURI(c, job.ID, firstIndex+i)); err != nil {
			return err
		}
	}
	// Reserve the final directory without replacing an existing path. The
	// populated release folder becomes visible with one rename into it.
	if err := dir.Mkdir(job.ID, 0o750); err != nil {
		return errReleaseFolderExists
	}
	if err := dir.Rename(folder, filepath.Join(job.ID, job.Name)); err != nil {
		_ = dir.Remove(job.ID)
		return errReleaseFolderExists
	}
	job.Path = remoteJoin(c.Path, job.ID, job.Name)
	if err := s.saveCompleted(ctx, c.ID, protocol, root, *job, firstIndex); err != nil {
		_ = dir.RemoveAll(filepath.Join(job.ID, job.Name))
		_ = dir.Remove(job.ID)
		slog.Warn("Could not commit Arr download", "connection", c.ID, "err", err)
		return errSaveCompleted
	}
	return nil
}

func streamURI(c Connection, id string, index int) string {
	i := strconv.Itoa(index)
	return c.EtherURL + Prefix + c.ID + "/stream/" + id + "/" + i + "?token=" + url.QueryEscape(StreamToken(c.Secret, id, i))
}

func writeStream(dir *os.Root, name, uri string) error {
	if err := dir.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		return errors.New("Ether could not create the release folder")
	}
	out, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return errors.New("Ether could not create a stream file")
	}
	_, writeErr := fmt.Fprintln(out, uri)
	if closeErr := out.Close(); writeErr != nil || closeErr != nil {
		return errors.New("Ether could not write a stream file")
	}
	return nil
}

func validID(id string) bool {
	return len(id) <= 80 && id != "" && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_')
	}) < 0
}

func saveJob(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, conn, protocol, root string, job Job) error {
	files, err := json.Marshal(job.Files)
	if err != nil {
		return err
	}
	// A failed attempt can update history, but an imported stream still
	// needs the last known descriptors and a retained folder still needs its path.
	result, err := db.ExecContext(ctx, `INSERT INTO arr_download_jobs(connection_id,protocol,id,name,category,path,local_root,files,failure,created)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(connection_id,protocol,id) DO UPDATE SET
 name=CASE WHEN excluded.files IN ('null','[]') AND arr_download_jobs.path<>'' THEN arr_download_jobs.name ELSE excluded.name END,
 category=excluded.category,
 path=CASE WHEN excluded.files IN ('null','[]') THEN arr_download_jobs.path ELSE excluded.path END,
 local_root=CASE WHEN excluded.files IN ('null','[]') THEN arr_download_jobs.local_root ELSE excluded.local_root END,
 files=CASE WHEN excluded.files IN ('null','[]') THEN arr_download_jobs.files ELSE excluded.files END,
 failure=excluded.failure,removed=0,created=excluded.created WHERE arr_download_jobs.removed<>0 OR arr_download_jobs.failure<>''`,
		conn, protocol, job.ID, job.Name, job.Category, job.Path, root, string(files), job.Failure, time.Now().Unix())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("The download history changed")
	}
	return nil
}

const jobSelect = `SELECT id,name,category,path,failure,files FROM arr_download_jobs WHERE connection_id=?`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var job Job
	var files string
	if err := row.Scan(&job.ID, &job.Name, &job.Category, &job.Path, &job.Failure, &files); err != nil {
		return Job{}, err
	}
	err := json.Unmarshal([]byte(files), &job.Files)
	return job, err
}

func (s *Service) Delete(ctx context.Context, c Connection, protocol string, ids []string, deleteFiles bool) error {
	for _, id := range ids {
		if !validID(id) {
			return errors.New("Invalid download ID")
		}
		lock := s.jobLock(id)
		lock.Lock()
		err := s.deleteJob(ctx, c, protocol, id, deleteFiles)
		lock.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) deleteJob(ctx context.Context, c Connection, protocol, id string, deleteFiles bool) error {
	var root, completedPath string
	err := s.DB.QueryRowContext(ctx, `SELECT local_root,path FROM arr_download_jobs WHERE connection_id=? AND protocol=? AND id=?`, c.ID, protocol, id).Scan(&root, &completedPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if deleteFiles && completedPath != "" {
		dir, err := os.OpenRoot(root)
		if err == nil {
			err = dir.RemoveAll(id)
			dir.Close()
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("Ether could not remove the completed folder")
		}
		completedPath = ""
	}
	// Removed jobs disappear from history. Their stream links still resolve.
	if _, err := s.DB.ExecContext(ctx, `UPDATE arr_download_jobs SET removed=1,path=? WHERE connection_id=? AND protocol=? AND id=?`, completedPath, c.ID, protocol, id); err != nil {
		return err
	}
	return nil
}

func (s *Service) SetCategory(ctx context.Context, c Connection, ids []string, name string) error {
	if name != "" && !validCategory(name) {
		return errCategory
	}
	for _, id := range ids {
		lock := s.jobLock(id)
		lock.Lock()
		_, err := s.DB.ExecContext(ctx, `UPDATE arr_download_jobs SET category=? WHERE connection_id=? AND protocol=? AND id=?`, name, c.ID, core.ProtocolTorrent, id)
		lock.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Categories(ctx context.Context, c Connection) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT name FROM arr_download_categories WHERE connection_id=? ORDER BY name LIMIT 100`, c.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (s *Service) CreateCategory(ctx context.Context, c Connection, name string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO arr_download_categories(connection_id,name) VALUES(?,?) ON CONFLICT DO NOTHING`, c.ID, name)
	return err
}

func (s *Service) Open(ctx context.Context, c Connection, id string, index int) (core.MediaSource, error) {
	rel, err := s.release(ctx, c.ID, id, index)
	if err != nil {
		return nil, err
	}
	return s.Source.Open(ctx, rel)
}

// ResolveSTRM validates the address and the download token and resolves the
// exact recorded release without sending a request to the URL.
func (s *Service) ResolveSTRM(ctx context.Context, connectionID string, u *url.URL) (core.Release, error) {
	c, ok := s.Connection(ctx, connectionID)
	if !ok || c.EtherURL == "" || u == nil || u.User != nil || u.Fragment != "" {
		return core.Release{}, core.ErrNotFound
	}
	base, err := url.Parse(c.EtherURL)
	if err != nil || !strings.EqualFold(base.Scheme, u.Scheme) || !strings.EqualFold(base.Host, u.Host) {
		return core.Release{}, core.ErrNotFound
	}
	prefix := strings.TrimRight(base.EscapedPath(), "/") + Prefix + connectionID + "/stream/"
	rest, ok := strings.CutPrefix(u.EscapedPath(), prefix)
	id, index, found := strings.Cut(rest, "/")
	n, err := strconv.Atoi(index)
	if !ok || !found || err != nil || !validID(id) || n < 0 || !equal(u.Query().Get("token"), StreamToken(c.Secret, id, index)) {
		return core.Release{}, core.ErrNotFound
	}
	return s.release(ctx, c.ID, id, n)
}
