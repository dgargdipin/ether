package extras

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	trailerPictureSuffix  = ".active-picture-v2.json"
	trailerPictureRetry   = time.Minute
	maxTrailerPictureJobs = 8
)

type trailerPicture struct {
	rect    *frontend.ActivePicture
	retryAt time.Time
}

// TrailerActivePicture returns any known crop and lazily queues a check on a
// miss. The preview caller never reads metadata from disk or waits for FFmpeg.
func (s *Service) TrailerActivePicture(c CachedTrailer, ffmpeg, ffprobe string) *frontend.ActivePicture {
	s.cacheFlightsMu.Lock()
	defer s.cacheFlightsMu.Unlock()
	if p := s.trailerPictures[c.Path]; p != nil && (p.retryAt.IsZero() || s.now().Before(p.retryAt)) {
		return p.rect
	}
	if c.Path == "" || s.themeCtx.Err() != nil || s.pictureJobs >= maxTrailerPictureJobs {
		return nil
	}
	if s.trailerPictures == nil {
		s.trailerPictures = make(map[string]*trailerPicture)
	}
	p := &trailerPicture{}
	s.trailerPictures[c.Path] = p
	s.pictureJobs++
	s.cacheFlightsWG.Add(1)
	go s.loadTrailerPicture(c.Path, p, ffmpeg, ffprobe)
	return nil
}

func (s *Service) loadTrailerPicture(path string, p *trailerPicture, ffmpeg, ffprobe string) {
	defer s.cacheFlightsWG.Done()
	rect, known := s.measureTrailerPicture(path, ffmpeg, ffprobe)
	s.cacheFlightsMu.Lock()
	defer s.cacheFlightsMu.Unlock()
	s.pictureJobs--
	if s.trailerPictures[path] != p {
		return // the media was evicted while this job was pending
	}
	if known {
		p.rect = rect
	} else {
		p.retryAt = s.now().Add(trailerPictureRetry)
	}
}

func (s *Service) measureTrailerPicture(path, ffmpeg, ffprobe string) (*frontend.ActivePicture, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	sidecar := path + trailerPictureSuffix
	var rect *frontend.ActivePicture
	if data, err := os.ReadFile(sidecar); err == nil && json.Unmarshal(data, &rect) == nil && validActivePicture(rect) {
		return rect, true
	}
	if ffmpeg == "" || ffprobe == "" {
		return nil, false
	}
	var known bool
	ctx, cancel := context.WithTimeout(s.themeCtx, 2*time.Minute)
	defer cancel()
	for {
		run, finish := transcode.WaitForIdleAnalysis(ctx)
		if finish == nil {
			return nil, false
		}
		if current, err := os.Stat(path); err != nil || !os.SameFile(info, current) {
			finish()
			return nil, false
		}
		rect, known = detectTrailerPicture(run, ffmpeg, ffprobe, path)
		if finish() {
			break
		}
	}
	if !known {
		return nil, false
	}
	s.saveTrailerPicture(path, info, rect)
	return rect, true
}

func validActivePicture(rect *frontend.ActivePicture) bool {
	return rect == nil || rect.X >= 0 && rect.Y >= 0 && rect.Width > 0 && rect.Height > 0 &&
		rect.X+rect.Width <= 1.000000001 && rect.Y+rect.Height <= 1.000000001
}

func (s *Service) saveTrailerPicture(path string, info os.FileInfo, rect *frontend.ActivePicture) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".active-picture-*.part")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	writeErr := json.NewEncoder(tmp).Encode(rect)
	if err := tmp.Close(); err != nil || writeErr != nil {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if current, err := os.Stat(path); err == nil && os.SameFile(info, current) {
		_ = os.Rename(tmp.Name(), path+trailerPictureSuffix)
	}
}

func (s *Service) evictTrailer(path string) error {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	_ = os.Remove(path + trailerPictureSuffix)
	_ = os.Remove(path + ".active-picture-v1.json")
	if err := os.Remove(path); err != nil {
		return err
	}
	s.cacheFlightsMu.Lock()
	delete(s.trailerPictures, path)
	s.cacheFlightsMu.Unlock()
	return nil
}
