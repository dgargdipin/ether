package loudness

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("loudness", 1, `
CREATE TABLE loudness_sources (
	rating_key        INTEGER NOT NULL,
	source            TEXT    NOT NULL,
	lufs              REAL    NOT NULL,
	peak_dbfs         REAL    NOT NULL,
	start_ms          INTEGER NOT NULL,
	end_ms            INTEGER NOT NULL,
	fade_in_end_ms    INTEGER NOT NULL,
	fade_out_start_ms INTEGER NOT NULL,
	duration_ms       INTEGER NOT NULL,
	measured_at       INTEGER NOT NULL,
	PRIMARY KEY (rating_key, source)
);
CREATE TABLE loudness_albums (
	parent_key  INTEGER PRIMARY KEY,
	lufs        REAL    NOT NULL,
	peak_dbfs   REAL    NOT NULL,
	tracks      INTEGER NOT NULL,
	measured_at INTEGER NOT NULL
);`)
	store.Register("loudness", 3, `
CREATE TABLE loudness_active_sources (
	rating_key INTEGER PRIMARY KEY,
	source TEXT NOT NULL
);
ALTER TABLE loudness_albums ADD COLUMN measurement_set TEXT NOT NULL DEFAULT '';`)
}

// Opener opens an item's playable media for a viewer (the source playback
// uses, from the resolver's cache).
type Opener func(ctx context.Context, viewer *core.Viewer, key core.RatingKey, source frontend.AudioSource) (*frontend.KindMedia, error)

// AlbumOf names an item's album (its parent) and every playable sibling in it,
// itself included; ok is false for items outside an album.
type AlbumOf func(ctx context.Context, key core.RatingKey) (parent core.RatingKey, tracks []core.RatingKey, ok bool)

// Options configure a Service.
type Options struct {
	DB      *sql.DB
	FFmpeg  func() string
	Open    Opener
	AlbumOf AlbumOf
	Logger  *slog.Logger
	Now     func() time.Time
	// Timeout bounds one analysis (default 3 minutes).
	Timeout time.Duration
}

// Service measures items after they are played through and answers the
// measurements in batches.
type Service struct {
	o            Options
	queue        chan job
	mu           sync.Mutex
	pending      map[pendingKey]bool
	videoQueue   chan core.VideoLoudnessInput
	videoMu      sync.RWMutex
	video        map[videoTrackKey]videoMeasurement
	videoPage    map[core.RatingKey]videoTrackKey
	videoPending map[videoTrackKey]bool
}

type job struct {
	viewer int64
	key    core.RatingKey
	source frontend.AudioSource
}

type pendingKey struct {
	key    core.RatingKey
	source frontend.AudioSource
}

// New builds a Service; Run starts its worker.
func New(o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Timeout <= 0 {
		o.Timeout = 3 * time.Minute
	}
	return &Service{o: o, queue: make(chan job, 256), pending: map[pendingKey]bool{},
		videoQueue:   make(chan core.VideoLoudnessInput, 16),
		video:        make(map[videoTrackKey]videoMeasurement),
		videoPage:    make(map[core.RatingKey]videoTrackKey),
		videoPending: make(map[videoTrackKey]bool),
	}
}

// Completed is told when a viewer has played an item through. A plugin item
// and source are queued once; a full queue drops it (the next
// play through queues it again).
func (s *Service) Completed(viewerID int64, key core.RatingKey, source frontend.AudioSource) {
	if s == nil || !key.IsPluginKey() {
		return
	}
	p := pendingKey{key, source}
	s.mu.Lock()
	if s.pending[p] {
		s.mu.Unlock()
		return
	}
	s.pending[p] = true
	s.mu.Unlock()
	select {
	case s.queue <- job{viewer: viewerID, key: key, source: source}:
	default:
		s.done(p)
	}
}

func (s *Service) done(key pendingKey) {
	s.mu.Lock()
	delete(s.pending, key)
	s.mu.Unlock()
}

// Run measures queued items one at a time until ctx ends.
func (s *Service) Run(ctx context.Context) {
	if err := s.loadVideo(ctx); err != nil {
		s.o.Logger.Warn("loudness: video measurements unavailable", "err", err)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case video := <-s.videoQueue:
			s.runVideo(ctx, video)
		case j := <-s.queue:
			if err := s.measure(ctx, j); err != nil && !errors.Is(err, context.Canceled) {
				s.o.Logger.Debug("loudness: not measured", "key", j.key, "err", err)
			}
			s.done(pendingKey{j.key, j.source})
		}
	}
}

// ObserveSource records the copy playback opened, including unmeasured copies.
func (s *Service) ObserveSource(ctx context.Context, key core.RatingKey, media *frontend.KindMedia) {
	if s == nil || s.o.DB == nil || !key.IsPluginKey() || !audioMedia(media) {
		return
	}
	if err := s.observeSource(ctx, key, mediaSource(key, media).ID()); err != nil {
		s.o.Logger.Debug("loudness: could not record source", "key", key, "err", err)
	}
}

func (s *Service) observeSource(ctx context.Context, key core.RatingKey, source string) error {
	_, err := s.o.DB.ExecContext(ctx, `INSERT INTO loudness_active_sources(rating_key, source) VALUES(?, ?)
		ON CONFLICT(rating_key) DO UPDATE SET source = excluded.source
		WHERE loudness_active_sources.source <> excluded.source`, int64(key), source)
	return err
}

func audioMedia(media *frontend.KindMedia) bool {
	return media != nil && media.Size > 0 && strings.HasPrefix(strings.ToLower(media.MIME), "audio/")
}

func mediaSource(key core.RatingKey, media *frontend.KindMedia) frontend.AudioSource {
	release := media.Release.ID
	if release == "" {
		release = "kind:" + key.String()
	}
	return frontend.AudioSource{Size: media.Size, ReleaseID: release}
}

func (s *Service) measure(ctx context.Context, j job) error {
	if s.o.DB == nil {
		return nil
	}
	if id := j.source.ID(); id != "" {
		if _, err := s.forSource(ctx, j.key, id); err == nil {
			return s.updateAlbum(ctx, j.key)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if s.o.Open == nil || s.o.FFmpeg == nil {
		return nil
	}
	media, err := s.o.Open(ctx, &core.Viewer{ID: j.viewer}, j.key, j.source)
	if err != nil {
		return err
	}
	defer media.Close()
	if !audioMedia(media) {
		return nil
	}
	id := mediaSource(j.key, media).ID()
	if expected := j.source.ID(); expected != "" {
		if id != expected {
			return core.ErrSourceChanged
		}
	} else {
		// Sessionless completions obtain the copy from the default resolver.
		if err := s.observeSource(ctx, j.key, id); err != nil {
			return err
		}
		if _, err := s.forSource(ctx, j.key, id); err == nil {
			return s.updateAlbum(ctx, j.key)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	res, err := Analyze(ctx, s.o.FFmpeg(), io.NewSectionReader(media, 0, media.Size), s.o.Timeout)
	if err != nil {
		return err
	}
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO loudness_sources(rating_key, source, lufs, peak_dbfs, start_ms, end_ms, fade_in_end_ms, fade_out_start_ms, duration_ms, measured_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(rating_key, source) DO NOTHING`,
		int64(j.key), id, res.LUFS, res.PeakDBFS, res.StartMs, res.EndMs, res.FadeInEndMs, res.FadeOutStartMs, res.DurationMs, s.o.Now().Unix()); err != nil {
		return err
	}
	s.o.Logger.Info("loudness: measured", "key", j.key, "lufs", res.LUFS, "gain_db", res.GainDB(), "peak_dbfs", res.PeakDBFS)
	return s.updateAlbum(ctx, j.key)
}

type measurement struct {
	Result
	source string
}

const measurementColumns = "m.source, m.lufs, m.peak_dbfs, m.start_ms, m.end_ms, m.fade_in_end_ms, m.fade_out_start_ms, m.duration_ms"

func (m *measurement) scanArgs() []any {
	return []any{&m.source, &m.LUFS, &m.PeakDBFS, &m.StartMs, &m.EndMs, &m.FadeInEndMs, &m.FadeOutStartMs, &m.DurationMs}
}

func (s *Service) forSource(ctx context.Context, key core.RatingKey, source string) (measurement, error) {
	var m measurement
	err := s.o.DB.QueryRowContext(ctx, `SELECT `+measurementColumns+` FROM loudness_sources m
		WHERE m.rating_key = ? AND m.source = ?`, int64(key), source).Scan(m.scanArgs()...)
	return m, err
}

func (s *Service) activeMeasurements(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]measurement, error) {
	out := make(map[core.RatingKey]measurement, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = int64(k)
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT a.rating_key, `+measurementColumns+`
		FROM loudness_active_sources a JOIN loudness_sources m ON m.rating_key = a.rating_key AND m.source = a.source
		WHERE a.rating_key IN (`+strings.Repeat("?,", len(args)-1)+`?)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var m measurement
		if err := rows.Scan(append([]any{&key}, m.scanArgs()...)...); err != nil {
			return nil, err
		}
		out[core.RatingKey(key)] = m
	}
	return out, rows.Err()
}

type albumMeasurements struct {
	parent core.RatingKey
	tracks map[core.RatingKey]measurement
	set    string
}

func (s *Service) albumMeasurements(ctx context.Context, key core.RatingKey) (albumMeasurements, error) {
	if s.o.AlbumOf == nil {
		return albumMeasurements{}, nil
	}
	parent, keys, ok := s.o.AlbumOf(ctx, key)
	if !ok || parent == 0 || len(keys) == 0 {
		return albumMeasurements{}, nil
	}
	tracks, err := s.activeMeasurements(ctx, keys)
	if err != nil || len(tracks) != len(keys) {
		return albumMeasurements{}, err
	}
	h := sha256.New()
	for _, k := range slices.Sorted(slices.Values(keys)) {
		// A measurement is immutable for this key and source.
		fmt.Fprintf(h, "%d %q\n", k, tracks[k].source)
	}
	return albumMeasurements{parent: parent, tracks: tracks, set: fmt.Sprintf("%x", h.Sum(nil))}, nil
}

// updateAlbum stores the album's loudness once every active copy is measured.
func (s *Service) updateAlbum(ctx context.Context, key core.RatingKey) error {
	a, err := s.albumMeasurements(ctx, key)
	if err != nil || a.set == "" {
		return err
	}
	var one int
	err = s.o.DB.QueryRowContext(ctx, `SELECT 1 FROM loudness_albums WHERE parent_key = ? AND measurement_set = ?`, int64(a.parent), a.set).Scan(&one)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	lufs := make([]float64, 0, len(a.tracks))
	durs := make([]int64, 0, len(a.tracks))
	peak := math.Inf(-1)
	for _, k := range slices.Sorted(maps.Keys(a.tracks)) {
		r := a.tracks[k]
		lufs = append(lufs, r.LUFS)
		durs = append(durs, r.DurationMs)
		peak = math.Max(peak, r.PeakDBFS)
	}
	album := AlbumLUFS(lufs, durs)
	if math.IsInf(album, 0) {
		return nil
	}
	_, err = s.o.DB.ExecContext(ctx, `INSERT INTO loudness_albums(parent_key, lufs, peak_dbfs, tracks, measured_at, measurement_set) VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(parent_key) DO UPDATE SET lufs = excluded.lufs, peak_dbfs = excluded.peak_dbfs, tracks = excluded.tracks,
			measured_at = excluded.measured_at, measurement_set = excluded.measurement_set`,
		int64(a.parent), album, peak, len(a.tracks), s.o.Now().Unix(), a.set)
	return err
}

// PageLoudness reads active measurements by key. It checks each represented
// album once, using its bounded membership list.
func (s *Service) PageLoudness(ctx context.Context, refs []frontend.LoudnessRef) map[core.RatingKey]core.Loudness {
	out := map[core.RatingKey]core.Loudness{}
	if s == nil || s.o.DB == nil || len(refs) == 0 {
		return out
	}
	keys := make([]core.RatingKey, 0, len(refs))
	for _, r := range refs {
		if r.Key.IsPluginKey() {
			keys = append(keys, r.Key)
		}
	}
	active, err := s.activeMeasurements(ctx, keys)
	if err != nil {
		return out
	}
	type albumGain struct {
		tracks     map[core.RatingKey]measurement
		gain, peak float64
	}
	albums := map[core.RatingKey]albumGain{}
	for _, r := range refs {
		m, ok := active[r.Key]
		if !ok {
			continue
		}
		l := toLoudness(m.Result)
		if r.Parent != 0 {
			a, checked := albums[r.Parent]
			if !checked {
				current, err := s.albumMeasurements(ctx, r.Key)
				if err == nil && current.parent == r.Parent && current.set != "" {
					var lufs, dbfs float64
					if err := s.o.DB.QueryRowContext(ctx, `SELECT lufs, peak_dbfs FROM loudness_albums
						WHERE parent_key = ? AND measurement_set = ?`, int64(r.Parent), current.set).Scan(&lufs, &dbfs); err == nil {
						a = albumGain{current.tracks, round1(ReferenceLUFS - lufs), Result{PeakDBFS: dbfs}.PeakLinear()}
					}
				}
				albums[r.Parent] = a
			}
			if track, ok := a.tracks[r.Key]; ok && track.source == m.source {
				l.AlbumGainDB, l.AlbumPeak = &a.gain, &a.peak
			}
		}
		out[r.Key] = l
	}
	return out
}

// ForSource answers the measurement of the exact source playback opened.
func (s *Service) ForSource(ctx context.Context, key core.RatingKey, source string) (core.Loudness, bool) {
	if s == nil || s.o.DB == nil || source == "" {
		return core.Loudness{}, false
	}
	m, err := s.forSource(ctx, key, source)
	if err != nil {
		return core.Loudness{}, false
	}
	return toLoudness(m.Result), true
}

func toLoudness(r Result) core.Loudness {
	return core.Loudness{
		TrackGainDB: r.GainDB(),
		TrackPeak:   r.PeakLinear(),
		LUFS:        r.LUFS,
		Source:      core.LoudnessMeasured,
		Trim: &core.LoudnessTrim{
			StartMs: r.StartMs, EndMs: r.EndMs,
			FadeInEndMs: r.FadeInEndMs, FadeOutStartMs: r.FadeOutStartMs,
		},
	}
}
