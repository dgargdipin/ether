package core

import (
	"context"
	"sync/atomic"
)

type audioSearchKey struct{}

type AudioSearch struct {
	remaining  atomic.Int32
	limited    atomic.Bool
	knownWrong func(Release) bool
	preference func(Release, MediaInfo) AudioEvidence
	verified   bool
}

// WithAudioSearch makes candidate selection sequential. The extra-open budget
// starts only once a playable release has missed the audio preference.
func WithAudioSearch(ctx context.Context, knownWrong func(Release) bool) (context.Context, *AudioSearch) {
	search := &AudioSearch{knownWrong: knownWrong}
	search.remaining.Store(2)
	return context.WithValue(ctx, audioSearchKey{}, search), search
}

// AudioEvidence orders candidates that still need to satisfy preferred audio.
type AudioEvidence int

const (
	AudioProbeMismatch AudioEvidence = iota - 3
	AudioNameMismatch
	AudioDualOther
)

const (
	AudioUnknown AudioEvidence = iota
	AudioMultilingual
	AudioNamed
	AudioConfirmed
)

func (s *AudioSearch) SetPreference(preference func(Release, MediaInfo) AudioEvidence) {
	s.preference = preference
	s.verified = true
}

// SetEvidence ranks audio hints without requiring a confirmed language to
// use the usual foreground fast paths.
func (s *AudioSearch) SetEvidence(preference func(Release, MediaInfo) AudioEvidence) {
	s.preference = preference
}

func (s *AudioSearch) HasEvidence() bool {
	return s != nil && s.preference != nil
}

func (s *AudioSearch) PrefersVerifiedAudio() bool {
	return s.HasEvidence() && s.verified
}

func (s *AudioSearch) Evidence(rel Release, info MediaInfo) AudioEvidence {
	if !s.HasEvidence() {
		return AudioUnknown
	}
	return s.preference(rel, info)
}

func PlaybackAudioSearch(ctx context.Context) *AudioSearch {
	search, _ := ctx.Value(audioSearchKey{}).(*AudioSearch)
	return search
}

func (s *AudioSearch) Start() { s.limited.Store(true) }

func (s *AudioSearch) Exhausted() bool {
	return s.Remaining() == 0
}

func (s *AudioSearch) Remaining() int32 {
	if s == nil || !s.limited.Load() {
		return -1
	}
	return s.remaining.Load()
}

func (s *AudioSearch) KnownWrong(rel Release) bool {
	return s != nil && s.limited.Load() && s.RejectsProbedAudio(rel)
}

// RejectsProbedAudio checks the play's cached audio verdict before or during retries.
func (s *AudioSearch) RejectsProbedAudio(rel Release) bool {
	return s != nil && s.knownWrong != nil && s.knownWrong(rel)
}

func (s *AudioSearch) Admit() bool {
	if s == nil || !s.limited.Load() {
		return true
	}
	for left := s.remaining.Load(); left > 0; left = s.remaining.Load() {
		if s.remaining.CompareAndSwap(left, left-1) {
			return true
		}
	}
	return false
}
