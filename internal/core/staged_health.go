package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// StagedHealth opts one pre-play Usenet health check into a staged verdict
// for overlapping source preparation with verification. The checker STATs and BODY-probes
// a first stage of its usual sample (the opening articles, a stratified share
// of the spread, the BODY probes and the last article) and answers healthy
// when all of it is present; the rest of the same sample is checked in the
// background afterwards. Together the two stages verify exactly the articles
// an unstaged check does: only the order and the point Play may start
// change. A first stage that finds a missing article answers exactly as an
// unstaged check does.
type StagedHealth struct {
	// Quick marks a re-check of a release that passed a full check before
	// and whose trust expired: the first stage is smaller (the opening
	// articles, the last article, a small stratified share and one BODY
	// probe); the background stage still checks everything else.
	Quick bool

	// RequireBeforePlayback lets opening overlap the full sample while keeping
	// the owner’s requirement to finish checking before playback starts.
	RequireBeforePlayback bool
	// Done receives the background stage's outcome, once, from the
	// checker's goroutine. It is not called when the first stage did not
	// pass (the check's own return value is the verdict then).
	Done func(StagedHealthResult)

	// Opened joins a successful open to this check. It returns whether
	// the open belongs to the checked descriptor and was handled.
	Opened func(context.Context, Release, []byte, *ReleaseEvidence) bool

	started  atomic.Bool
	finished chan struct{}
	wanted   chan struct{} // closed when a viewer waits for the verdict
	want     sync.Once
	cancel   context.CancelFunc
	err      error
}

// MarkStarted records that the checker answered after the first stage and
// started the background stage (Done will be called). The checker may still
// run the whole sample before answering (for example while STAT replies are
// untrusted), and then never marks it.
func (s *StagedHealth) MarkStarted() {
	s.MarkStartedWithCancel(nil)
}

// MarkStartedWithCancel lets the selector retire a background check whose
// release lost the race.
func (s *StagedHealth) MarkStartedWithCancel(cancel context.CancelFunc) {
	if s != nil {
		s.cancel = cancel
		s.finished = make(chan struct{})
		s.wanted = make(chan struct{})
		s.started.Store(true)
	}
}

// Cancel retires a background stage when its release is no longer needed.
func (s *StagedHealth) Cancel() {
	if s.Started() && s.cancel != nil {
		s.cancel()
	}
}

// Started reports whether MarkStarted was called.
func (s *StagedHealth) Started() bool { return s != nil && s.started.Load() }

// StagedHealthResult is the outcome of a staged check's background stage.
type StagedHealthResult struct {
	// Err is nil when every remaining sample was present. It wraps
	// ErrArticleMissing when one was confirmed missing (the release is
	// damaged, exactly as an unstaged check would have said); any other
	// error is transient (network, shutdown) and proves nothing.
	Err error
	// Evidence holds the provider facts of the background stage, for the
	// release-health report.
	Evidence *ReleaseEvidence
}

// Damaged reports whether the background stage confirmed a missing article.
func (r StagedHealthResult) Damaged() bool { return errors.Is(r.Err, ErrArticleMissing) }

type stagedHealthKey struct{}

// WithStagedHealth asks the health check run on ctx for a staged verdict.
func WithStagedHealth(ctx context.Context, staged *StagedHealth) context.Context {
	if staged == nil {
		return ctx
	}
	return context.WithValue(ctx, stagedHealthKey{}, staged)
}

// StagedHealthFrom returns the staged-verdict request on ctx, or nil.
func StagedHealthFrom(ctx context.Context) *StagedHealth {
	s, _ := ctx.Value(stagedHealthKey{}).(*StagedHealth)
	return s
}

type stagedHealthAllowedKey struct{}

// AllowStagedHealth marks a Play whose session may replace its release
// (an automatic choice or replaceable version slot): only such a Play
// can let a staged verdict start it, because a damaged release found by the
// background stage must be replaceable.
func AllowStagedHealth(ctx context.Context) context.Context {
	return context.WithValue(ctx, stagedHealthAllowedKey{}, true)
}

// StagedHealthAllowed reports whether AllowStagedHealth marked ctx.
func StagedHealthAllowed(ctx context.Context) bool {
	v, _ := ctx.Value(stagedHealthAllowedKey{}).(bool)
	return v
}

// Finish publishes the remaining sample's verdict after recording its outcome.
func (s *StagedHealth) Finish(result StagedHealthResult) {
	if s.Done != nil {
		s.Done(result)
		s.Done = nil
	}
	s.err = result.Err
	close(s.finished)
}

// Await waits for the verdict of this specific payload check.
func (s *StagedHealth) Await(ctx context.Context) error {
	if !s.Started() {
		return nil
	}
	select {
	case <-s.finished:
		return s.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AwaitForViewer is Await for a playback that cannot start before the
// verdict. The rest of the check then stops being background work.
func (s *StagedHealth) AwaitForViewer(ctx context.Context) error {
	if s.Started() {
		s.want.Do(func() { close(s.wanted) })
	}
	return s.Await(ctx)
}

// Wanted is closed once a viewer waits for the verdict of a started check.
func (s *StagedHealth) Wanted() <-chan struct{} { return s.wanted }

// Verdict returns a completed verdict without waiting.
func (s *StagedHealth) Verdict() (error, bool) {
	select {
	case <-s.finished:
		return s.err, true
	default:
		return nil, false
	}
}
