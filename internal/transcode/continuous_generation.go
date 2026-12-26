package transcode

import (
	"bytes"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A generation is one encoder run's stretch of an output: the segments made
// under one init section, picture format and media clock. An output starts a
// new one whenever its encoder is replaced, for example when a graphics
// processor fails or the picture changes size. Segment numbers and wall-clock
// times continue across generations.

var continuousGenerations atomic.Uint64

type continuousGeneration struct {
	id       uint64
	firstSeq int64
	first    bool // the output's opening run
	init     []byte
	format   GenerationFormat
}

func newContinuousGeneration(firstSeq int64) continuousGeneration {
	return continuousGeneration{id: continuousGenerations.Add(1), firstSeq: firstSeq, first: true}
}

// GenerationFormat describes one generation's media.
type GenerationFormat struct {
	Codecs                   string
	Width, Height, Bandwidth int
	// MediaStart is the fMP4 presentation time of the first segment, which
	// began at Start. A later run's fragments do not continue the clock of
	// the run before it.
	MediaStart time.Duration
	Start      time.Time
}

// GenerationIndex is a SegmentIndex whose media outlives its encoder and can be
// addressed by the exact run that made it.
type GenerationIndex interface {
	SegmentIndex
	// Generation reports a run's format while any of its media is listed.
	Generation(id uint64) (GenerationFormat, bool)
	ServeGenerationInit(w http.ResponseWriter, r *http.Request, id uint64)
	GenerationTracks(id uint64) ([]DASHTrack, error)
	ServeGenerationTrackInit(w http.ResponseWriter, r *http.Request, id uint64, track int)
	// Retain keeps listed media readable after the encoder ends, until
	// release. It holds no encoder slot. ok is false once the media is gone.
	Retain() (release func(), ok bool)
}

var _ GenerationIndex = (*continuousSegmentIndex)(nil)

// beginGeneration marks where a new encoder run's segments begin. The previous
// run has ended or publishes only segments before firstSeq.
func (s *continuousSegmentIndex) beginGeneration(firstSeq int64) {
	if s.enc != nil && s.enc.store != nil {
		// Every run writes the same names. Take the previous run's init first,
		// then drop whatever it left unlisted: a segment exists only as one
		// run's complete pair under that run's init.
		s.refresh()
		s.enc.store.remove(InitSegmentName)
		s.enc.store.discardFrom(max(firstSeq, s.nextSeq()))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The pictures the stopped run took for these segments are gone, and so is
	// what they were rated. The new run records its own.
	for seq := range s.policyTags {
		if seq >= firstSeq {
			delete(s.policyTags, seq)
		}
	}
	s.policySeq = firstSeq
	next := newContinuousGeneration(firstSeq)
	if n := len(s.generations); n > 0 {
		if s.generations[n-1].firstSeq >= s.next {
			// The last run ended before it published anything.
			next.first = s.generations[n-1].first
			s.generations = s.generations[:n-1]
		} else {
			next.first = false
		}
	}
	s.generations = append(s.generations, next)
	s.initRaw = nil
}

// noteInitLocked records the newest init section on the run that wrote it.
func (s *continuousSegmentIndex) noteInitLocked() {
	if n := len(s.generations); n > 0 {
		g := &s.generations[n-1]
		g.init = s.initRaw
		g.format.Codecs, g.format.Width, g.format.Height = s.codecs, s.width, s.height
	}
}

func (s *continuousSegmentIndex) generationLocked(id uint64) *continuousGeneration {
	for i := range s.generations {
		if s.generations[i].id == id {
			return &s.generations[i]
		}
	}
	return nil
}

// publishingGenerationLocked is the run that made segment s.next. A replacement
// run's media stays unlisted until its own init section has arrived.
func (s *continuousSegmentIndex) publishingGenerationLocked() (id uint64, ready bool) {
	if len(s.generations) == 0 {
		return 0, true
	}
	i := len(s.generations) - 1
	for i > 0 && s.generations[i].firstSeq > s.next {
		i--
	}
	g := &s.generations[i]
	if len(g.init) == 0 && !g.first {
		return 0, false
	}
	if g.format.Start.IsZero() {
		g.format.Start = s.segment(s.next).Start
		if i == len(s.generations)-1 {
			g.format.Width, g.format.Height, g.format.Bandwidth = s.width, s.height, s.bandwidth
		}
		if !g.first {
			g.format.MediaStart = s.mediaStart(g.init, s.mp4(s.next))
		}
	}
	return g.id, true
}

// mediaStart reads the first video presentation time of a fragment.
func (s *continuousSegmentIndex) mediaStart(init []byte, name string) time.Duration {
	tracks, err := ParseDASHInit(init)
	if err != nil {
		return 0
	}
	media, ok := s.enc.store.read(name)
	if !ok {
		return 0
	}
	for _, track := range tracks {
		if track.Kind != "video" || track.Timescale == 0 {
			continue
		}
		if start, _, ok := FMP4TrackSpan(media, track.ID, track.DefaultDuration, track.EditShift); ok {
			scale := int64(track.Timescale)
			return time.Duration(start/scale)*time.Second + time.Duration(start%scale)*time.Second/time.Duration(scale)
		}
	}
	return 0
}

func (s *continuousSegmentIndex) generationOf(seq int64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.segments) - 1; i >= 0; i-- {
		if s.segments[i].Seq == seq {
			return s.segments[i].Generation
		}
	}
	return 0
}

func (s *continuousSegmentIndex) generationInit(id uint64) (init []byte, bandwidth int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.generationLocked(id)
	if g == nil || len(g.init) == 0 {
		return nil, 0, false
	}
	bandwidth = g.format.Bandwidth
	if bandwidth <= 0 {
		bandwidth = s.bandwidth
	}
	return g.init, bandwidth, true
}

func (s *continuousSegmentIndex) hasInit(id uint64) bool {
	_, _, ok := s.generationInit(id)
	return ok
}

// newestInitLocked is the most recent run whose init section has arrived.
func (s *continuousSegmentIndex) newestInitLocked() (init []byte, bandwidth int) {
	for i := len(s.generations) - 1; i >= 0; i-- {
		if g := &s.generations[i]; len(g.init) > 0 {
			if g.format.Bandwidth > 0 {
				return g.init, g.format.Bandwidth
			}
			return g.init, s.bandwidth
		}
	}
	return s.initRaw, s.bandwidth
}

// Generation implements GenerationIndex.
func (s *continuousSegmentIndex) Generation(id uint64) (GenerationFormat, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.generationLocked(id)
	if g == nil || g.format.Start.IsZero() {
		return GenerationFormat{}, false
	}
	return g.format, true
}

// ServeGenerationInit implements GenerationIndex.
func (s *continuousSegmentIndex) ServeGenerationInit(w http.ResponseWriter, r *http.Request, id uint64) {
	init, _, _ := s.generationInit(id)
	serveContinuousInit(w, r, init, "video/mp4")
}

// GenerationTracks implements GenerationIndex.
func (s *continuousSegmentIndex) GenerationTracks(id uint64) ([]DASHTrack, error) {
	init, bandwidth, _ := s.generationInit(id)
	return s.dashTracks(init, bandwidth)
}

// ServeGenerationTrackInit implements GenerationIndex.
func (s *continuousSegmentIndex) ServeGenerationTrackInit(w http.ResponseWriter, r *http.Request, id uint64, track int) {
	s.serveDASHGeneration(w, r, id, track, 0, true)
}

// Live reports that the encoder can still publish.
func (s *continuousSegmentIndex) Live() bool { return s.enc.ctx.Err() == nil }

// Retain implements GenerationIndex.
func (s *continuousSegmentIndex) Retain() (release func(), ok bool) {
	if s.enc == nil || s.enc.store == nil {
		return nil, false
	}
	return s.enc.store.retain()
}

func serveContinuousInit(w http.ResponseWriter, r *http.Request, init []byte, contentType string) {
	if len(init) == 0 {
		http.NotFound(w, r)
		return
	}
	core.SetMediaPaced(w, false)
	w.Header().Set("Content-Type", contentType)
	armSegmentDeadline(w)
	http.ServeContent(w, r, InitSegmentName, time.Time{}, bytes.NewReader(init))
}
