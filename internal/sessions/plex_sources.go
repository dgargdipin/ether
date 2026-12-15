package sessions

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// PartSources is the trusted source-lifetime boundary used after the adapter's
// authentication, title policy and issued-part checks. It does not publish a
// second broker session for a HEAD, download or anonymous continuation.
type PartSources struct {
	Playback core.Playback
	Log      *slog.Logger
	// KindSource, when set, supplies plugin kind items so a plugin key served
	// through a Plex part URL opens through the shared KindPlayback pipeline
	// (spec §15.1) instead of the catalogue Prepare path.
	KindSource func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error)
	// IsKindKey reports whether a RatingKey opens through KindPlayback.
	// When nil, defaults to core.RatingKey.IsPluginKey.
	IsKindKey func(core.RatingKey) bool
}

func (s PartSources) isKindKey(key core.RatingKey) bool {
	if s.IsKindKey != nil {
		return s.IsKindKey(key)
	}
	return key.IsPluginKey()
}

func (s PartSources) AwaitKindSource(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (context.Context, error) {
	if s.KindSource == nil {
		return ctx, nil
	}
	in, err := s.KindSource(ctx, viewer, key)
	if err != nil {
		return ctx, err
	}
	if in == nil || in.Title == nil || in.Title.Key != key {
		return ctx, core.ErrNotFound
	}
	if in.AwaitSource == nil {
		return ctx, nil
	}
	return in.AwaitSource(ctx)
}

// prepareKind opens a plugin kind key through the shared KindPlayback pipeline.
// A non-empty release names a specific /resolve source (a Play Version pick);
// empty or the Auto slot opens the default winner.
func (s PartSources) prepareKind(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	kp, ok := s.Playback.(core.KindPlayback)
	if !ok || s.KindSource == nil {
		return nil, core.ErrNotAvailable
	}
	in, err := s.KindSource(ctx, viewer, key)
	if err != nil || in == nil {
		return nil, core.ErrNotFound
	}
	if in.Title == nil || in.Title.Key != key {
		return nil, core.ErrNotFound
	}
	if release != "" && release != core.KindAutoVersionID {
		in.PreferSourceID = release
	}
	in.Exact = exact
	ps, err := kp.PrepareKind(ctx, viewer, *in, caps)
	if !exact {
		return ps, err
	}
	if err != nil {
		return nil, exactVersionOpenError(err)
	}
	return s.bindExactSource(ctx, ps, release)
}

// Prepare bounds acquisition while leaving shared source flights and normal
// admission/supersession with Playback. A successful wait is followed by normal
// admission; an error never falls through to a second acquisition attempt.
//
// exact opens release itself or fails: a restart of a playback that already
// chose a release must not land on another one (core.ExactVariantPlayback).
// Without exact, a release that cannot open falls back to the normal choice.
func (s PartSources) Prepare(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool, wait time.Duration) (*core.PlaySession, error) {
	if s.Playback == nil {
		return nil, core.ErrNotAvailable
	}
	// A non-catalogue kind key opens through the shared KindPlayback pipeline, never
	// the catalogue Prepare path (spec §15.1). A release names one /resolve
	// source; empty (or the Auto slot) opens the default winner.
	if s.isKindKey(key) && s.KindSource != nil {
		return s.prepareKind(ctx, viewer, key, caps, release, exact)
	}
	if exact && release == "" {
		return nil, core.ErrNotAvailable
	}
	exactPlayback, canExact := s.Playback.(core.ExactVariantPlayback)
	if exact && !canExact {
		return nil, core.ErrVersionUnavailable
	}
	if p, ok := s.Playback.(core.PlaybackPrepareWithin); ok {
		ps, err := p.PrepareWithin(ctx, wait, viewer, key, caps, release, exact)
		if err != nil {
			if exact {
				err = exactVersionOpenError(err)
			}
			return nil, err
		}
		if core.PrerollPreparation(ctx) {
			return ps, nil
		}
	}
	if exact {
		ps, err := exactPlayback.PrepareExactVariant(ctx, viewer, key, caps, release)
		if err != nil {
			return nil, exactVersionOpenError(err)
		}
		return s.bindExactSource(ctx, ps, release)
	}
	if release != "" {
		if p, ok := s.Playback.(core.VariantPlayback); ok {
			return p.PrepareVariant(ctx, viewer, key, caps, release)
		}
		if s.Log != nil {
			s.Log.Info("variant pick ignored: playback manager has no variant support", "key", key, "release", release)
		}
	}
	return s.Playback.Prepare(ctx, viewer, key, caps)
}

func (s PartSources) bindExactSource(ctx context.Context, ps *core.PlaySession, release string) (*core.PlaySession, error) {
	if ps == nil || !ps.Resolution.AcceptsVersion(release) {
		return nil, core.ErrVersionUnavailable
	}
	if binder, ok := s.Playback.(core.SourceBinder); ok {
		binding := core.SourceBindingRemembered
		if core.ExplicitPlay(ctx) {
			binding = core.SourceBindingExplicit
		}
		binder.BindSource(ps.ID, binding)
	}
	return ps, nil
}

// Part retains an existing source where possible, including the unique
// anonymous part continuation. A variant mismatch records the previous source
// so admission can recognize a fallback to that same live session.
func (s PartSources) Part(viewer int64, client string, key core.RatingKey, release string) PartSource {
	ps, ok := s.Playback.SessionFor(viewer, client, key)
	if s.isKindKey(key) {
		// A non-catalogue kind session is not in the catalogue SessionFor index.
		if kp, isKind := s.Playback.(core.KindPlayback); isKind {
			if kps, found := kp.SessionForKind(viewer, client, key); found && kps != nil {
				ps, ok = kps, true
			}
		}
	}
	anonymous := false
	if client == "" {
		if p, supported := s.Playback.(interface {
			PlexSessionForPart(int64, core.RatingKey, string) (*core.PlaySession, bool)
		}); supported {
			ps, ok = p.PlexSessionForPart(viewer, key, release)
			anonymous = ok && ps != nil
		}
	}
	result := PartSource{Session: ps, Matches: ok, AnonymousContinuation: anonymous}
	if ok && ps != nil {
		result.PreviousID = ps.ID
		if release != "" && release != core.KindAutoVersionID && !ps.Resolution.AcceptsVersion(release) {
			result.Matches = false
		}
	}
	return result
}

// ServePart preserves the Plex range grammar and request cancellation. The
// admitted source ID is retained; delivery must not open or supersede a session.
func (s PartSources) ServePart(w http.ResponseWriter, r *http.Request, sourceID string) {
	s.Playback.ServeRange(w, r, sourceID)
}

type PartSource = frontend.PartSource
