package loudness

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("loudness", 2, `
CREATE TABLE loudness_video_tracks (
	rating_key INTEGER NOT NULL,
	source TEXT NOT NULL,
	stream_index INTEGER NOT NULL,
	lufs REAL NOT NULL,
	peak_dbtp REAL NOT NULL,
	range_lu REAL NOT NULL,
	threshold_lufs REAL NOT NULL,
	PRIMARY KEY (rating_key, source, stream_index)
);`)
}

type videoTrackKey struct {
	key    core.RatingKey
	source string
	stream int
}

func videoTrack(input core.VideoLoudnessInput) videoTrackKey {
	return videoTrackKey{input.Key, frontend.LoudnessSource(input.Size), input.Stream}
}

// VideoCompleted queues a measurement of the played stream. All storage and
// decoding run on the worker, and the queue never blocks playback.
func (s *Service) VideoCompleted(input core.VideoLoudnessInput) {
	if s == nil || s.o.DB == nil || s.o.FFmpeg == nil || input.Size <= 0 {
		return
	}
	k := videoTrack(input)
	s.videoMu.Lock()
	defer s.videoMu.Unlock()
	if _, ok := s.video[k]; ok || s.videoPending[k] {
		return
	}
	select {
	case s.videoQueue <- input:
		s.videoPending[k] = true
	default:
	}
}

// VideoTrackLoudness serves metadata and playback decisions from memory.
func (s *Service) VideoTrackLoudness(key core.RatingKey, source string, stream int) (core.Loudness, bool) {
	s.videoMu.RLock()
	defer s.videoMu.RUnlock()
	value, ok := s.video[videoTrackKey{key, source, stream}]
	return value, ok
}

func (s *Service) loadVideo(ctx context.Context) error {
	if s.o.DB == nil {
		return nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT rating_key, source, stream_index, lufs, peak_dbtp, range_lu, threshold_lufs FROM loudness_video_tracks`)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make(map[videoTrackKey]core.Loudness)
	for rows.Next() {
		var k videoTrackKey
		var r Result
		if err := rows.Scan(&k.key, &k.source, &k.stream, &r.LUFS, &r.PeakDBFS, &r.RangeLU, &r.ThresholdLUFS); err != nil {
			return err
		}
		values[k] = videoLoudness(r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.videoMu.Lock()
	s.video = values
	s.videoMu.Unlock()
	return nil
}

func videoLoudness(r Result) core.Loudness {
	return core.Loudness{Source: core.LoudnessMeasured, LUFS: r.LUFS, PeakDBTP: r.PeakDBFS,
		TrackGainDB: r.GainDB(), TrackPeak: r.PeakLinear(), RangeLU: r.RangeLU, ThresholdLUFS: r.ThresholdLUFS}
}

func (s *Service) runVideo(ctx context.Context, input core.VideoLoudnessInput) {
	k := videoTrack(input)
	defer func() {
		s.videoMu.Lock()
		delete(s.videoPending, k)
		s.videoMu.Unlock()
	}()
	if _, ok := s.VideoTrackLoudness(k.key, k.source, k.stream); ok {
		return
	}
	r, err := s.measureVideo(ctx, input)
	if err == nil {
		_, err = s.o.DB.ExecContext(ctx, `INSERT INTO loudness_video_tracks(rating_key, source, stream_index, lufs, peak_dbtp, range_lu, threshold_lufs)
			VALUES(?, ?, ?, ?, ?, ?, ?) ON CONFLICT (rating_key, source, stream_index) DO NOTHING`,
			int64(k.key), k.source, k.stream, r.LUFS, r.PeakDBFS, r.RangeLU, r.ThresholdLUFS)
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.o.Logger.Debug("loudness: video track not measured", "key", k.key, "stream", k.stream, "err", err)
		}
		return
	}
	s.videoMu.Lock()
	s.video[k] = videoLoudness(r)
	s.videoMu.Unlock()
}

func (s *Service) measureVideo(ctx context.Context, input core.VideoLoudnessInput) (Result, error) {
	src, release, ok := input.Open()
	if !ok {
		return Result{}, core.ErrNotAvailable
	}
	defer release()
	// Use a seekable private input for containers with headers at the tail.
	// Reads bypass the playback timeline and use background priority.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	server := &http.Server{
		BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			reader := videoAnalysisReader{req.Context(), src}
			http.ServeContent(w, req, src.Name(), time.Time{}, io.NewSectionReader(reader, 0, input.Size))
		}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	defer func() {
		cancel()
		_ = server.Shutdown(context.Background())
		<-done
	}()
	r, err := analyzeInput(ctx, s.o.FFmpeg(), "http://"+listener.Addr().String()+"/media", "0:"+strconv.Itoa(input.Stream), nil, 15*time.Minute)
	if err == nil && !core.ReachedWatchedThreshold(time.Duration(r.DurationMs)*time.Millisecond, input.Duration) {
		return Result{}, io.ErrUnexpectedEOF
	}
	return r, err
}

type videoAnalysisReader struct {
	ctx context.Context
	src core.MediaSource
}

func (r videoAnalysisReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if src, ok := r.src.(core.PrefetchReaderAt); ok {
		return src.ReadAtPrefetchContext(r.ctx, p, off)
	}
	if src, ok := r.src.(core.ContextReaderAt); ok {
		return src.ReadAtContext(r.ctx, p, off)
	}
	return r.src.ReadAt(p, off)
}
