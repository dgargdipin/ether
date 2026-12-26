package mediabrowser

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// playbackInfoTimings records where one PlaybackInfo request spent its time.
// It is written only by the handler goroutine; prefetch durations are copied
// in after their goroutines finished.
type playbackInfoTimings struct {
	start     time.Time
	playback  bool
	authorize time.Duration
	// handle is the version handle lookup the request waited for; a
	// lookup started alongside authorization counts only the part left
	// after authorization finished.
	handle time.Duration
	// handleOverlap marks a handle lookup started alongside authorization.
	handleOverlap bool
	plan          time.Duration
	// menuWait is how long the version list waited for the handle batch
	// and track defaults started when the plan began.
	menuWait    time.Duration
	issueBatch  time.Duration
	defaults    time.Duration
	open        time.Duration
	startStream time.Duration
	subtitle    time.Duration
	session     string
	decision    string
	format      string
	lockStart   time.Duration
	lockKnown   bool
}

func newPlaybackInfoTimings(r *http.Request) *playbackInfoTimings {
	t := &playbackInfoTimings{start: time.Now()}
	t.lockStart, t.lockKnown = frontend.DatabaseLockWait(r.Context())
	return t
}

func (t *playbackInfoTimings) addMenu(p *releaseMenuPrefetch) {
	if p == nil || !p.consumed {
		return
	}
	t.menuWait += p.waited
	t.issueBatch += p.issueTook
	t.defaults += p.defaultsTook
}

// log writes one "playbackinfo timings" line: Info for a play start, Debug
// for an informational PlaybackInfo. It names no title, token or URL.
func (i *instance) logPlaybackInfoTimings(r *http.Request, t *playbackInfoTimings) {
	if i.host.Log == nil || t == nil {
		return
	}
	level := slog.LevelDebug
	if t.playback {
		level = slog.LevelInfo
	}
	ctx := r.Context()
	if !i.host.Log.Enabled(ctx, level) {
		return
	}
	attrs := []any{
		"frontend", i.protocol,
		"playback", t.playback,
		"authorize_ms", t.authorize.Milliseconds(),
		"handle_lookup_ms", t.handle.Milliseconds(),
		"handle_overlap", t.handleOverlap,
		"plan_ms", t.plan.Milliseconds(),
		"menu_wait_ms", t.menuWait.Milliseconds(),
		"issue_batch_ms", t.issueBatch.Milliseconds(),
		"defaults_ms", t.defaults.Milliseconds(),
	}
	if t.playback {
		if t.session != "" {
			attrs = append(attrs, "session", t.session)
		}
		if t.decision != "" {
			attrs = append(attrs, "decision", t.decision)
		}
		if t.format != "" {
			attrs = append(attrs, "format", t.format)
		}
		attrs = append(attrs,
			"open_ms", t.open.Milliseconds(),
			"start_hls_ms", t.startStream.Milliseconds(),
			"subtitle_ms", t.subtitle.Milliseconds(),
		)
	}
	attrs = append(attrs, "total_ms", time.Since(t.start).Milliseconds())
	if t.lockKnown {
		if now, ok := frontend.DatabaseLockWait(ctx); ok {
			attrs = append(attrs, "lock_wait_ms", (now - t.lockStart).Milliseconds())
		}
	}
	i.host.Log.Log(ctx, level, "playbackinfo timings", attrs...)
}
