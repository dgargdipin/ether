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
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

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
}

type Source interface {
	Prepare(context.Context, Grab) (Prepared, error)
	Resolve(context.Context, string, Prepared) ([]File, error)
	Pin(context.Context, string, []File) error
	Open(context.Context, core.Release) (core.MediaSource, error)
}

type Prepared struct {
	ID, Name string
	Release  core.Release
}

type Service struct {
	DB     *sql.DB
	Lookup func(string) (config.ArrIntegration, bool)
	Source Source
	// Serialize writes to the completed folder with deletions.
	mu sync.Mutex
}

var errReleaseFolderExists = errors.New("Ether could not create the release folder")

type Status struct {
	Registered  bool   `json:"registered"`
	LastGrab    int64  `json:"lastGrab,omitempty"`
	LastError   string `json:"lastError,omitempty"`
	EtherURL    string `json:"etherUrl,omitempty"`
	FolderPath  string `json:"folderPath,omitempty"`
	FolderState string `json:"folderState,omitempty"`
}

func (s *Service) Status(ctx context.Context, id string) Status {
	var status Status
	_ = s.DB.QueryRowContext(ctx, `SELECT registered,last_grab,
 CASE WHEN registration_error<>'' THEN registration_error ELSE grab_error END, setup_address, setup_path, folder_state
 FROM arr_download_connections WHERE connection_id=?`, id).Scan(&status.Registered, &status.LastGrab, &status.LastError, &status.EtherURL, &status.FolderPath, &status.FolderState)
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
	if name == "" || len(name) > 240 {
		return "release"
	}
	return name
}

func streamFilename(name string) string {
	return safeName(name) + ".strm"
}

func videoFiles(files []File) ([]File, error) {
	out := make([]File, 0, len(files))
	seen := map[string]bool{}
	for _, file := range files {
		file.Name = safeName(file.Name)
		if !nzb.IsVideoExt(strings.TrimPrefix(path.Ext(file.Name), ".")) {
			continue
		}
		key := strings.ToLower(file.Name)
		if seen[key] {
			return nil, errors.New("The release contains duplicate video filenames")
		}
		seen[key] = true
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
	prepared, err := s.Source.Prepare(ctx, g)
	job := Job{ID: prepared.ID, Name: prepared.Name, Category: g.Category}
	if g.Protocol == core.ProtocolUsenet {
		// SAB reports failures in history even if the descriptor was invalid.
		hash := sha256.Sum256(g.Data)
		if len(g.Data) == 0 {
			hash = sha256.Sum256([]byte(g.URL))
		}
		job.ID = "SABnzbd_nzo_" + hex.EncodeToString(hash[:16])
	}
	if job.Name == "" {
		job.Name = strings.TrimSuffix(g.Name, ".nzb")
	}
	if !validID(job.ID) && err == nil {
		err = errors.New("The release has no valid download ID")
	}
	if err == nil {
		if existing, lookupErr := s.find(ctx, c.ID, g.Protocol, job.ID, false); lookupErr == nil && existing.Failure == "" {
			return existing, nil
		}
		job.Files, err = s.Source.Resolve(ctx, c.ID, prepared)
	}
	if err == nil {
		job.Files, err = videoFiles(job.Files)
		if job.Name == "" && len(job.Files) == 1 {
			job.Name = strings.TrimSuffix(job.Files[0].Name, path.Ext(job.Files[0].Name))
		}
	}
	job.Name = safeName(job.Name)
	storageCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err == nil {
		err = s.complete(storageCtx, row, c, g.Protocol, &job)
	}
	if errors.Is(err, errReleaseFolderExists) {
		// Another completion owns the folder. Leave its files and history alone.
		return job, err
	}
	if err != nil {
		job.Failure = err.Error()
		job.Files = nil
		job.Path = ""
		if validID(job.ID) {
			root := filepath.Join(row.DownloadClient.CompletedPath, row.ID)
			_ = s.save(storageCtx, c.ID, g.Protocol, root, job)
		}
	}
	_, statusErr := s.DB.ExecContext(storageCtx, `UPDATE arr_download_connections SET last_grab=?,grab_error=? WHERE connection_id=?`, time.Now().Unix(), job.Failure, c.ID)
	if statusErr != nil {
		return Job{}, errors.New("Ether could not update the download history")
	}
	if g.Protocol == core.ProtocolTorrent && err != nil {
		return job, err
	}
	return job, nil
}

func (s *Service) complete(ctx context.Context, row config.ArrIntegration, c Connection, protocol string, job *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, err := s.find(ctx, c.ID, protocol, job.ID, false); err == nil && existing.Failure == "" {
		*job = existing
		return nil
	}
	root := filepath.Join(row.DownloadClient.CompletedPath, row.ID)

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
		return errors.New("Ether could not create the release folder")
	}
	defer func() { _ = dir.RemoveAll(staging) }()
	folder := filepath.Join(staging, job.Name)
	if err := dir.Mkdir(folder, 0o750); err != nil {
		return errors.New("Ether could not create the release folder")
	}
	for i, file := range job.Files {
		index := strconv.Itoa(i)
		uri := c.EtherURL + Prefix + c.ID + "/stream/" + job.ID + "/" + index + "?token=" + url.QueryEscape(StreamToken(c.Secret, job.ID, index))
		name := filepath.Join(folder, streamFilename(file.Name))
		out, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		if err != nil {
			return errors.New("Ether could not create a stream file")
		}
		_, writeErr := fmt.Fprintln(out, uri)
		if closeErr := out.Close(); writeErr != nil || closeErr != nil {
			return errors.New("Ether could not write a stream file")
		}
	}
	// Publishing a populated directory cannot replace another populated job.
	// Each attempt owns its staging folder until this rename succeeds.
	if err := dir.Rename(staging, job.ID); err != nil {
		if _, statErr := dir.Stat(job.ID); statErr == nil {
			return s.reuseCompletedFolder(ctx, dir, root, c, protocol, job)
		}
		return errors.New("Ether could not create the release folder")
	}
	done := false
	defer func() {
		if !done {
			_ = dir.RemoveAll(job.ID)
		}
	}()
	job.Path = remoteJoin(c.Path, job.ID, job.Name)
	if err := s.Source.Pin(ctx, c.ID, job.Files); err != nil {
		return err
	}
	if err := s.save(ctx, c.ID, protocol, root, *job); err != nil {
		return errors.New("Ether could not save the completed download")
	}
	done = true
	return nil
}

func (s *Service) reuseCompletedFolder(ctx context.Context, dir *os.Root, root string, c Connection, protocol string, job *Job) error {
	if existing, err := s.find(ctx, c.ID, protocol, job.ID, false); err == nil && existing.Failure == "" {
		*job = existing
		return nil
	}
	existing, err := s.find(ctx, c.ID, protocol, job.ID, true)
	if err != nil || existing.Path == "" || len(existing.Files) == 0 {
		return errReleaseFolderExists
	}
	// A previous delete may have kept the files. Their links depend on the
	// original order of the descriptors.
	for _, file := range existing.Files {
		if _, err := dir.Stat(filepath.Join(job.ID, existing.Name, streamFilename(file.Name))); err != nil {
			return errReleaseFolderExists
		}
	}
	existing.Path = remoteJoin(c.Path, job.ID, existing.Name)
	existing.Category, existing.Failure = job.Category, ""
	if err := s.Source.Pin(ctx, c.ID, existing.Files); err != nil {
		return err
	}
	if err := s.save(ctx, c.ID, protocol, root, existing); err != nil {
		return errors.New("Ether could not save the completed download")
	}
	*job = existing
	return nil
}

func validID(id string) bool {
	return len(id) <= 80 && id != "" && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_')
	}) < 0
}

func (s *Service) save(ctx context.Context, conn, protocol, root string, job Job) error {
	files, err := json.Marshal(job.Files)
	if err != nil {
		return err
	}
	// A failed attempt can update history, but an imported stream still
	// needs the last known descriptors and a retained folder still needs its path.
	_, err = s.DB.ExecContext(ctx, `INSERT INTO arr_download_jobs(connection_id,protocol,id,name,category,path,local_root,files,failure,created)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(connection_id,protocol,id) DO UPDATE SET
 name=CASE WHEN excluded.files IN ('null','[]') AND arr_download_jobs.path<>'' THEN arr_download_jobs.name ELSE excluded.name END,
 category=excluded.category,
 path=CASE WHEN excluded.files IN ('null','[]') THEN arr_download_jobs.path ELSE excluded.path END,
 local_root=CASE WHEN excluded.files IN ('null','[]') THEN arr_download_jobs.local_root ELSE excluded.local_root END,
 files=CASE WHEN excluded.files IN ('null','[]') THEN arr_download_jobs.files ELSE excluded.files END,
 failure=excluded.failure,removed=0,created=excluded.created WHERE arr_download_jobs.removed<>0 OR arr_download_jobs.failure<>''`,
		conn, protocol, job.ID, job.Name, job.Category, job.Path, root, string(files), job.Failure, time.Now().Unix())
	return err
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

func (s *Service) find(ctx context.Context, conn, protocol, id string, includeRemoved bool) (Job, error) {
	return scanJob(s.DB.QueryRowContext(ctx, jobSelect+` AND protocol=? AND id=? AND (removed=0 OR ?=1)`, conn, protocol, id, includeRemoved))
}

func (s *Service) List(ctx context.Context, c Connection, protocol string) ([]Job, error) {
	rows, err := s.DB.QueryContext(ctx, jobSelect+` AND protocol=? AND removed=0 ORDER BY created DESC,id LIMIT 2000`, c.ID, protocol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *Service) Delete(ctx context.Context, c Connection, protocol string, ids []string, deleteFiles bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if !validID(id) {
			return errors.New("Invalid download ID")
		}
		var root, completedPath string
		err := s.DB.QueryRowContext(ctx, `SELECT local_root,path FROM arr_download_jobs WHERE connection_id=? AND protocol=? AND id=?`, c.ID, protocol, id).Scan(&root, &completedPath)
		if errors.Is(err, sql.ErrNoRows) {
			continue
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
		// Keep the release descriptor so a stream file already imported by
		// Radarr/Sonarr still plays after the download entry is removed.
		if _, err := s.DB.ExecContext(ctx, `UPDATE arr_download_jobs SET removed=1,path=? WHERE connection_id=? AND protocol=? AND id=?`, completedPath, c.ID, protocol, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) SetCategory(ctx context.Context, c Connection, ids []string, name string) error {
	if name != "" && !validCategory(name) {
		return errCategory
	}
	for _, id := range ids {
		if _, err := s.DB.ExecContext(ctx, `UPDATE arr_download_jobs SET category=? WHERE connection_id=? AND protocol=? AND id=?`, name, c.ID, core.ProtocolTorrent, id); err != nil {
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

func (s *Service) release(ctx context.Context, conn, id string, index int) (core.Release, error) {
	protocol := core.ProtocolTorrent
	if strings.HasPrefix(id, "SABnzbd_nzo_") {
		protocol = core.ProtocolUsenet
	}
	job, err := s.find(ctx, conn, protocol, id, true)
	if err != nil || index < 0 || index >= len(job.Files) {
		return core.Release{}, errors.New("Grabbed release not found")
	}
	return job.Files[index].Release, nil
}
