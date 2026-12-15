package subtitles

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/subtext"
)

// MovieHash reads exactly the first and last 64 KiB. Call only on cached
// source ranges so hashing does not fetch a release during first-frame startup.
// Implemented from the published OpenSubtitles algorithm, without copied code.
func MovieHash(r io.ReaderAt, size int64) (string, error) {
	if size < 131072 {
		return "", errors.New("moviehash requires at least 128 KiB")
	}
	sum := uint64(size)
	buf := make([]byte, 65536)
	for _, off := range []int64{0, size - 65536} {
		n, err := r.ReadAt(buf, off)
		if n != len(buf) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return "", err
		}
		for i := 0; i < len(buf); i += 8 {
			sum += binary.LittleEndian.Uint64(buf[i : i+8])
		}
	}
	return fmt.Sprintf("%016x", sum), nil
}

// Shift applies an offset and playback-rate correction without mutating input.
// Negative cues are dropped or clipped, preserving valid SRT/WebVTT times.
func Shift(cues []Cue, offset time.Duration, rate float64) ([]Cue, error) {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0.5 || rate > 2 {
		return nil, errors.New("subtitle rate must be between 0.5 and 2")
	}
	return (Timeline{Offset: offset, Rate: rate}).Cues(cues), nil
}

// Timeline maps source time to presentation time. Use a positive Rate.
type Timeline struct {
	Offset time.Duration
	Rate   float64
}

func (t Timeline) presentation(source time.Duration) time.Duration {
	if t.Rate == 1 {
		return source + t.Offset
	}
	return time.Duration(math.Round(float64(source)*t.Rate)) + t.Offset
}

// SourceRange maps inclusive presentation bounds to source query bounds.
// Round outward so a cue at a sub-tick boundary can still be fetched.
func (t Timeline) SourceRange(from, to time.Duration) (time.Duration, time.Duration, bool) {
	from -= t.Offset
	to -= t.Offset
	if to < 0 {
		return 0, 0, false
	}
	from = max(0, from)
	if t.Rate == 1 {
		return from, to, true
	}
	return time.Duration(math.Floor(float64(from) / t.Rate)),
		time.Duration(math.Ceil(float64(to) / t.Rate)), true
}

// Cues transforms a text track without changing the original. Cues crossing
// zero keep their visible portion. Cues entirely before zero are dropped.
func (t Timeline) Cues(cues []Cue) []Cue {
	var out []Cue
	for _, c := range cues {
		start, end, keep := t.cueBounds(c.Start, c.End)
		if keep {
			c.Start, c.End = start, end
			out = append(out, c)
		}
	}
	return out
}

func (t Timeline) cueBounds(start, end time.Duration) (time.Duration, time.Duration, bool) {
	start = max(0, t.presentation(start))
	end = t.presentation(end)
	return start, end, end > start
}

// SyncHandler serves GET / of cached sidecars and POST /{id} as a
// manual timing adjust written into the correction store.
func (s *Service) SyncHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Trim(r.URL.Path, "/") == "" {
			items, err := s.CachedSubtitles()
			if err != nil {
				http.Error(w, "Subtitles unavailable", 500)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		if r.Method == http.MethodPost {
			s.handleManualAdjust(w, r)
			return
		}
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
}

func (s *Service) handleManualAdjust(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(strings.Trim(r.URL.Path, "/"), URLPrefix)
	if id == "" || strings.ContainsAny(id, "/\\") {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	if strings.Contains(id, "..") {
		http.Error(w, "Invalid subtitle id", http.StatusBadRequest)
		return
	}
	var body struct {
		OffsetMs  int64   `json:"offsetMs"`
		Rate      float64 `json:"rate"`
		Reference string  `json:"reference"`
		Apply     bool    `json:"apply"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body) != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	if body.OffsetMs < -3600000 || body.OffsetMs > 3600000 {
		http.Error(w, "Offset must be within ±1 hour", http.StatusBadRequest)
		return
	}
	rate := body.Rate
	if rate == 0 {
		rate = 1
	}
	if rate < 0.5 || rate > 2 {
		http.Error(w, "Rate must be between 0.5 and 2", http.StatusBadRequest)
		return
	}
	c := correction{
		Offset: time.Duration(body.OffsetMs) * time.Millisecond,
		Rate:   rate, Applied: body.Apply, Manual: true, Measured: false, Method: "manual",
		Confidence: 1, Inliers: 1, At: s.now().UTC(),
	}
	// Keep deletion from removing this track between reading it and saving its timing.
	s.correctionMu.Lock()
	defer s.correctionMu.Unlock()
	cues, err := s.cuesByCachedID(id)
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		writeSubtitleTimingError(w, http.StatusNotFound, "subtitle_not_found", "Subtitles not found.")
		return
	}
	if err != nil || len(cues) == 0 {
		writeSubtitleTimingError(w, http.StatusInternalServerError, "subtitle_timing_read", "Could not read the downloaded subtitles.")
		return
	}
	if body.Reference != "" {
		ref, rerr := parseReference(body.Reference)
		if rerr != nil {
			http.Error(w, rerr.Error(), http.StatusBadRequest)
			return
		}
		fit, ok := FitTiming(cues, ref)
		if !ok {
			writeSubtitleTimingError(w, http.StatusUnprocessableEntity, "subtitle_reference_no_match", "Could not match the reference subtitles.")
			return
		}
		c.Offset, c.Rate = fit.Offset, fit.Rate
		c.Confidence, c.Inliers = fit.Confidence, fit.Inliers
	}
	shifted, err := Shift(cues, c.Offset, c.Rate)
	if err != nil {
		http.Error(w, "Could not adjust subtitle timing.", http.StatusUnprocessableEntity)
		return
	}
	if len(shifted) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"warning": "empty"})
		return
	}
	resultID := id
	if c.Applied {
		err = s.saveCorrection(id, manualSource, c, shifted)
	} else {
		resultID, err = s.renderCorrectedCopy(id, shifted)
	}
	if err != nil {
		s.log.Warn("could not save subtitle timing", "id", id, "error", err)
		writeSubtitleTimingError(w, http.StatusInternalServerError, "subtitle_timing_save", "Could not save the subtitle timing.")
		return
	}
	if c.Applied {
		s.log.Info("subtitle alignment applied",
			"id", id,
			"source", manualSource,
			"method", "manual",
			"offset", c.Offset.Round(time.Millisecond),
			"offset_ms", c.Offset.Milliseconds(),
			"scale", math.Round(c.Rate*1e6)/1e6,
		)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"externalUrl": URLPrefix + resultID})
}

func writeSubtitleTimingError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "error": message})
}

func parseReference(text string) ([]Cue, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("Reference subtitles are empty")
	}
	cues, err := subtext.Decode(text, "")
	if err != nil {
		return nil, errors.New("Could not read the reference subtitles.")
	}
	return cues, nil
}
