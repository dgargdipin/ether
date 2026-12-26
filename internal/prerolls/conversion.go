package prerolls

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func (s *Service) attach(ctx context.Context, previous Preroll, source, path, generation string) (Preroll, error) {
	for {
		p, err := scanPreroll(s.db.QueryRowContext(ctx, `UPDATE prerolls SET video_state=?,video_problem='',video_source=?,source_path=?,
			video_owner=?,video_generation=?,thumb_ready=0,duration_ms=0,width=0,height=0,bitrate_kbps=0,size_bytes=0,media_json='',updated_at=?
			WHERE seq=? AND video_generation=? RETURNING `+prerollCols,
			StateProcessing, source, path, s.owner, generation, s.now().UnixNano(), previous.seq, previous.generation))
		if errors.Is(err, sql.ErrNoRows) {
			previous, err = s.bySeq(ctx, previous.seq)
			if err == nil {
				continue
			}
		}
		if err != nil {
			if errors.Is(err, ErrNotFound) && source == SourceUpload {
				_ = os.Remove(path)
			}
			return Preroll{}, err
		}
		s.invalidate()
		s.signal()
		if previous.owner == s.owner || previous.owner == "" {
			s.discard(previous)
		}
		if counts, err := s.plays30d(ctx); err == nil {
			p.Plays30d = counts[p.seq]
		}
		return p, nil
	}
}

func (s *Service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run drains durable work at startup and after each attachment. A delayed
// retry keeps transient failures resumable without spinning on a bad write.
// The server starts it once it listens; alongside, it describes clips
// published before their descriptions were stored (describeStored).
func (s *Service) Run(ctx context.Context) {
	if s.conv == nil {
		return
	}
	var described sync.WaitGroup
	described.Go(func() { s.describeStored(ctx) })
	defer described.Wait()
	for ctx.Err() == nil {
		if err := s.drain(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("pre-roll conversion queue", "err", err)
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
	}
}

func (s *Service) drain(ctx context.Context) error {
	var firstErr error
	for _, owner := range []string{s.owner, ""} {
		var seq int64
		for ctx.Err() == nil {
			p, err := scanPreroll(s.db.QueryRowContext(ctx, `SELECT `+prerollCols+` FROM prerolls
				WHERE video_state=? AND video_owner=? AND seq>? ORDER BY seq LIMIT 1`,
				StateProcessing, owner, seq))
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
			seq = p.seq
			if owner == "" {
				p, err = s.adoptLegacy(ctx, p)
				if err != nil {
					return err
				}
				if p.generation == "" {
					continue
				}
			}
			if err := s.process(ctx, p); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Older path attachments had no owner. A node may adopt a readable path;
// an older upload can only be adopted from its original local directory.
func (s *Service) adoptLegacy(ctx context.Context, p Preroll) (Preroll, error) {
	source, err := filepath.EvalSymlinks(p.sourcePath)
	if err != nil {
		return Preroll{}, nil
	}
	source, err = filepath.Abs(source)
	if err != nil || !fileExists(source) || (p.Video.Source == SourceUpload && filepath.Dir(source) != s.dir) {
		return Preroll{}, nil
	}
	generation := p.generation
	if generation == "" {
		generation = newPublicID()
	}
	err = s.db.QueryRowContext(ctx, `UPDATE prerolls SET video_owner=?,video_generation=?,source_path=?
		WHERE seq=? AND video_state=? AND video_owner='' AND video_generation=? AND source_path=?
		RETURNING video_generation`, s.owner, generation, source, p.seq, StateProcessing, p.generation, p.sourcePath).Scan(&p.generation)
	if errors.Is(err, sql.ErrNoRows) {
		return Preroll{}, nil
	}
	p.owner, p.sourcePath = s.owner, source
	return p, err
}

// SQLite is local to a process. PostgreSQL needs a session lock that
// survives across conversion and is released automatically on disconnect.
var localConversions sync.Map

var errConversionClaimed = errors.New("pre-roll conversion already claimed")

func (s *Service) process(ctx context.Context, p Preroll) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.owner != s.owner || p.generation == "" {
		return nil
	}
	key := "preroll-conversion:" + p.generation
	if _, held := localConversions.LoadOrStore(key, struct{}{}); held {
		return errConversionClaimed
	}
	defer localConversions.Delete(key)
	unlock, acquired, err := store.TrySessionLock(ctx, s.db, key)
	if err != nil {
		return err
	}
	if !acquired {
		return errConversionClaimed
	}
	if unlock != nil {
		defer unlock()
	}
	current, err := s.bySeq(ctx, p.seq)
	switch {
	case errors.Is(err, ErrNotFound):
		s.discard(p)
		return nil
	case err != nil:
		return err
	case current.generation != p.generation:
		s.discard(p)
		return nil
	case current.owner != s.owner || current.Video.State != StateProcessing:
		return nil
	}

	videoPath := s.artifact(current, ".mp4")
	thumbPath := s.artifact(current, ".jpg")
	if fileExists(videoPath) {
		v := s.outputMetadata(ctx, videoPath)
		if v.state == StateReady {
			return s.publish(ctx, current, v, videoPath, thumbPath)
		}
	}

	// Keep temporary conversion output beside the media directory so both
	// final renames stay on the same filesystem.
	stage, err := os.MkdirTemp(filepath.Dir(s.dir), ".preroll-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	part, thumb := filepath.Join(stage, "video.part.mp4"), filepath.Join(stage, "thumb.part.jpg")
	v := s.convert(ctx, current, part, thumb)
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.publish(ctx, current, v, part, thumb)
}

// publish locks the current row before installing files. The source survives
// a failed or interrupted commit so the next worker can finish publication.
func (s *Service) publish(ctx context.Context, p Preroll, v videoUpdate, part, thumb string) error {
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	videoPath, thumbPath := s.artifact(p, ".mp4"), s.artifact(p, ".jpg")
	thumbSize := fileBytes(thumb)
	if v.state == StateReady {
		available := s.maxTotal - s.usedBytes() + fileBytes(videoPath) + fileBytes(thumbPath)
		if v.size+thumbSize > available {
			v = videoUpdate{state: StateFailed, problem: ProblemStorageFull}
		}
	}
	thumbReady := v.state == StateReady && thumbSize > 0
	res, err := tx.ExecContext(ctx, `UPDATE prerolls SET video_state=?,video_problem=?,thumb_ready=?,
		duration_ms=?,width=?,height=?,bitrate_kbps=?,size_bytes=?,media_json=?,updated_at=?,
		source_path=CASE WHEN video_source=? THEN '' ELSE source_path END
		WHERE seq=? AND video_owner=? AND video_generation=? AND source_path=? AND video_state=?`,
		v.state, v.problem, store.BoolInt(thumbReady), v.durationMs, v.width, v.height, v.bitrate, v.size, v.media(),
		s.now().UnixNano(), SourceUpload, p.seq, s.owner, p.generation, p.sourcePath, StateProcessing)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// This claim owns only the files for this generation.
		s.discard(p)
		return nil
	}

	if v.state == StateReady && part != videoPath {
		if err := os.Remove(thumbPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(part, videoPath); err != nil {
			return err
		}
		if thumbReady && os.Rename(thumb, thumbPath) != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE prerolls SET thumb_ready=0 WHERE seq=?`, p.seq); err != nil {
				return err
			}
		}
	}
	if v.state == StateFailed {
		for _, path := range []string{videoPath, thumbPath} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidate()
	s.removeUpload(p)
	return nil
}

func (s *Service) artifact(p Preroll, ext string) string {
	if p.owner != "" && p.generation != "" {
		ext = "." + p.generation + ext
	}
	return s.path(p.seq, ext)
}

func (s *Service) removeUpload(p Preroll) {
	if p.Video.Source == SourceUpload && filepath.Dir(p.sourcePath) == s.dir {
		_ = os.Remove(p.sourcePath)
	}
}

func (s *Service) discard(p Preroll) {
	for _, ext := range []string{".mp4", ".jpg", ".part.mp4", ".part.jpg"} {
		_ = os.Remove(s.artifact(p, ext))
	}
	s.removeUpload(p)
}
