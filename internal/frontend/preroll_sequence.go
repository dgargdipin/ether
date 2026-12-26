package frontend

import (
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

const prerollSequenceIdle = 5 * time.Minute

type prerollDevice struct {
	viewer int64
	device string
}

type PrerollSequence struct {
	Feature     RatingKey
	Source      string
	Clips       []RatingKey
	FirstClipAt time.Time
	LastClipAt  time.Time
	expires     time.Time
}

// PrerollSequences scopes recent intro lists to the viewer and player that
// received them. A trailer's catalogue parent is often a different movie.
type PrerollSequences struct {
	mu    sync.Mutex
	items *lru.Cache[prerollDevice, PrerollSequence]
}

func (s *PrerollSequences) Remember(viewer int64, device string, feature RatingKey, clips []RatingKey, now time.Time) {
	if viewer == 0 || device == "" || feature == 0 || len(clips) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = lru.New(lru.Options[prerollDevice, PrerollSequence]{MaxEntries: 1024})
	}
	s.items.Add(prerollDevice{viewer, device}, PrerollSequence{
		Feature: feature, Clips: slices.Clone(clips), expires: now.Add(prerollSequenceIdle),
	})
}

func (s *PrerollSequences) BindSource(viewer int64, device string, feature RatingKey, id string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := prerollDevice{viewer, device}
	if s.items != nil {
		if entry, ok := s.items.Peek(key); ok && entry.Feature == feature && now.Before(entry.expires) {
			entry.Source = id
			s.items.Add(key, entry)
		}
	}
}

func (s *PrerollSequences) Feature(viewer int64, device string, feature RatingKey, now time.Time) bool {
	_, ok := s.FeatureSequence(viewer, device, feature, now)
	return ok
}

func (s *PrerollSequences) FeatureSequence(viewer int64, device string, feature RatingKey, now time.Time) (PrerollSequence, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		return PrerollSequence{}, false
	}
	entry, ok := s.items.Peek(prerollDevice{viewer, device})
	return entry, ok && now.Before(entry.expires) && entry.Feature == feature
}

func (s *PrerollSequences) Report(viewer int64, device string, clip RatingKey, now time.Time) (PrerollSequence, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := prerollDevice{viewer, device}
	if s.items != nil {
		if entry, ok := s.items.Peek(key); ok && now.Before(entry.expires) && slices.Contains(entry.Clips, clip) {
			if entry.FirstClipAt.IsZero() {
				entry.FirstClipAt = now
			}
			entry.LastClipAt = now
			entry.expires = now.Add(prerollSequenceIdle)
			s.items.Add(key, entry)
			return entry, true
		}
	}
	return PrerollSequence{}, false
}

// PrerollSourceKeeper renews an existing source's startup deadline during
// preroll and reports whether it was renewed.
type PrerollSourceKeeper interface {
	KeepPrerollAlive(string) bool
}

// PrerollSessionControl renews a source or an opened playback session without
// recording feature progress. PrerollSessionReady checks whether an issued
// media URL still has both its source and, for encoded output, its encoder.
type PrerollSessionControl interface {
	KeepPrerollAlive(SessionAccess, RatingKey, string, bool)
	PrerollSessionReady(SessionAccess, RatingKey, string) bool
}

func (s *PrerollSequences) Forget(viewer int64, device string, feature RatingKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := prerollDevice{viewer, device}
	if s.items != nil {
		if entry, ok := s.items.Peek(key); ok && entry.Feature == feature {
			s.items.Remove(key)
		}
	}
}

// PrerollPlaybackTiming excludes the time spent in a reported preroll from
// the feature's startup measurement. A zero clip time denotes a new feature
// request using a source that was already opened before the preroll.
type PrerollPlaybackTiming interface {
	NotePrerollHandoff(SessionAccess, RatingKey, string, time.Time, time.Time)
}
