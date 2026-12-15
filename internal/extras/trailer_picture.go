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
	maxTrailerPictureJobs = maxTrailerCacheEntries
)

type trailerPicture struct {
	rect    *frontend.ActivePicture
	retryAt time.Time
}

// KnownTrailerPicture reads existing metadata. Listing a trailer never starts
// a download or measurement.
func (s *Service) KnownTrailerPicture(e Extra) *frontend.ActivePicture {
	if s.cacheDir == "" || !e.IsTrailer() || e.Source == SourceClientYouTube || s.cfg().TrailerCacheMaxBytes < 0 {
		return nil
	}
	path := filepath.Join(s.cacheDir, s.trailerGeneration(e)+".mp4")
	if rect := s.cachedTrailerPicture(path); rect != nil {
		return rect
	}
	rect, _ := readTrailerPicture(path)
	return rect
}

// CachedTrailerPicture reads the current result without filesystem I/O.
func (s *Service) CachedTrailerPicture(c CachedTrailer) *frontend.ActivePicture {
	return s.cachedTrailerPicture(c.Path)
}

func (s *Service) cachedTrailerPicture(path string) *frontend.ActivePicture {
	s.cacheFlightsMu.Lock()
	defer s.cacheFlightsMu.Unlock()
	if p := s.trailerPictures[path]; p != nil {
		return p.rect
	}
	return nil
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
	if rect, ok := readTrailerPicture(path); ok {
		return rect, true
	}
	if ffmpeg == "" || ffprobe == "" {
		return nil, false
	}
	var rect *frontend.ActivePicture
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

func readTrailerPicture(path string) (*frontend.ActivePicture, bool) {
	var rect *frontend.ActivePicture
	data, err := os.ReadFile(path + trailerPictureSuffix)
	if err != nil || json.Unmarshal(data, &rect) != nil || !validActivePicture(rect) {
		return nil, false
	}
	if rect == nil {
		// Older cache metadata wrote JSON null for a measured full frame.
		rect = &frontend.ActivePicture{Width: 1, Height: 1}
	}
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

func (s *Service) evictTrailerLocked(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(path + trailerSizeSuffix)
	_ = os.Remove(path + trailerPictureSuffix)
	_ = os.Remove(path + ".active-picture-v1.json")
	s.cacheFlightsMu.Lock()
	delete(s.trailerPictures, path)
	s.cacheFlightsMu.Unlock()
	return nil
}
