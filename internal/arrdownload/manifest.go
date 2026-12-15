package arrdownload

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type manifestState int

const (
	manifestMissing manifestState = iota
	manifestComplete
	manifestRepairable
	manifestConflicting
)

var errSaveCompleted = errors.New("Ether could not save the completed download")

// checkManifest runs under the job lock. A retained folder belongs to the
// current manifest only at its recorded root. Earlier roots can still contain
// files Arr asked Ether to keep.
func (s *Service) checkManifest(ctx context.Context, c Connection, protocol, root, id string) (manifestState, Job, []int, int, error) {
	var job Job
	var localRoot, files string
	var removed int
	err := s.DB.QueryRowContext(ctx, `SELECT id,name,category,path,failure,files,local_root,removed FROM arr_download_jobs
 WHERE connection_id=? AND protocol=? AND id=?`, c.ID, protocol, id).
		Scan(&job.ID, &job.Name, &job.Category, &job.Path, &job.Failure, &files, &localRoot, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return manifestMissing, Job{}, nil, 0, nil
	}
	if err != nil || json.Unmarshal([]byte(files), &job.Files) != nil {
		return manifestConflicting, Job{}, nil, 0, errDownloadHistory
	}
	if job.Path == "" || len(job.Files) == 0 {
		return manifestMissing, Job{}, nil, 0, nil
	}
	if localRoot != root {
		if removed == 0 && job.Failure == "" {
			return manifestConflicting, Job{}, nil, 0, nil
		}
		return manifestMissing, Job{}, nil, 0, nil
	}

	next, err := s.nextStreamIndex(ctx, c.ID, protocol, id)
	first := next - len(job.Files)
	if err != nil || first < 0 {
		return manifestConflicting, Job{}, nil, 0, errDownloadHistory
	}
	var count int
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM arr_download_streams
 WHERE connection_id=? AND protocol=? AND id=? AND stream_index>=? AND stream_index<?`,
		c.ID, protocol, id, first, next).Scan(&count)
	if err != nil || count != len(job.Files) {
		return manifestConflicting, Job{}, nil, 0, errDownloadHistory
	}

	dir, err := os.OpenRoot(root)
	if err == nil {
		defer dir.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return manifestConflicting, Job{}, nil, 0, errReleaseFolderExists
	}
	var missing []int
	for i, file := range job.Files {
		name := filepath.Join(id, job.Name, streamFilename(file.Name))
		if dir == nil {
			missing = append(missing, i)
			continue
		}
		present, err := checkStream(dir, name, streamURI(c, id, first+i))
		if err != nil {
			return manifestConflicting, Job{}, nil, 0, nil
		}
		if !present {
			missing = append(missing, i)
		}
	}
	if len(missing) != 0 {
		return manifestRepairable, job, missing, first, nil
	}
	return manifestComplete, job, nil, first, nil
}

func checkStream(dir *os.Root, name, uri string) (bool, error) {
	for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
		info, err := dir.Lstat(parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return false, errReleaseFolderExists
		}
	}
	info, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, errReleaseFolderExists
	}
	f, err := dir.Open(name)
	if err != nil {
		return false, errReleaseFolderExists
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(len(uri)+3)))
	if err != nil || strings.TrimSpace(string(data)) != uri {
		return false, errReleaseFolderExists
	}
	return true, nil
}

func repairManifest(root string, c Connection, job Job, missing []int, firstIndex int) error {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return errReleaseFolderExists
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return errReleaseFolderExists
	}
	defer dir.Close()
	staging := ".repair-" + rand.Text()
	if err := dir.Mkdir(staging, 0o750); err != nil {
		return errReleaseFolderExists
	}
	defer func() { _ = dir.RemoveAll(staging) }()
	for _, i := range missing {
		name := filepath.Join(job.ID, job.Name, streamFilename(job.Files[i].Name))
		uri := streamURI(c, job.ID, firstIndex+i)
		present, err := checkStream(dir, name, uri)
		if err != nil {
			return err
		}
		if present {
			continue
		}
		temp := filepath.Join(staging, name)
		if err := writeStream(dir, temp, uri); err != nil {
			return err
		}
		// Link publishes a complete STRM and refuses to overwrite an existing path.
		if err := dir.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			return errReleaseFolderExists
		}
		if err := dir.Link(temp, name); err != nil {
			if present, _ := checkStream(dir, name, uri); !present {
				return errReleaseFolderExists
			}
		}
	}
	return nil
}
