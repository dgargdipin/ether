package stream

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// A staged health check (core.StagedHealth) splits the usual sample in two.
// The first stage holds what Play cannot start without and what catches a
// takedown: the baseline opening articles (healthHeadMinSlots), every BODY
// probe, the last article and a stratified share of the spread (every
// stagedSpreadStride-th sample). The background stage checks the rest of the
// very same sample (including the remaining scaled head window, spread
// samples, and multi-volume endpoints), so a release verifies exactly the
// articles an unstaged check would.
const (
	stagedSpreadStride = 6
	// A quick re-check (trust expired after a full pass) checks every
	// quickSpreadStride-th spread sample and one BODY probe before Play.
	quickSpreadStride = 12
	// stagedHealthTimeout bounds the background stage. It is longer than
	// any pre-play bound: a stage nobody waits for runs at prefetch priority.
	stagedHealthTimeout = 2 * time.Minute
)

// splitHealthProbes splits a health sample into the stage checked before
// Play and the stage checked in the background. Every probe lands in
// exactly one of them, in its original order.
func splitHealthProbes(plan []healthProbe, files []*postedFile, spreadLen int, quick bool) (first, rest []healthProbe) {
	head := map[slotRef]bool{}
	for _, ref := range withHead(nil, files, healthHeadMinSlots) {
		head[ref] = true
	}
	var last slotRef
	for i := len(files) - 1; i >= 0; i-- {
		if n := files[i].numSlots(); n > 0 {
			last = slotRef{files[i], n - 1}
			break
		}
	}
	stride := stagedSpreadStride
	if quick {
		stride = quickSpreadStride
	}
	bodies := 0
	for i, p := range plan {
		early := head[p.ref] || (last.pf != nil && p.ref == last)
		switch {
		case p.body:
			// Takedowns hide behind STAT 223: BODY probes go first. A quick
			// re-check keeps one of them before Play.
			early = early || !quick || bodies == 0
			bodies++
		case i < spreadLen:
			early = early || i%stride == 0
		}
		if early {
			first = append(first, p)
		} else {
			rest = append(rest, p)
		}
	}
	return first, rest
}

// stagedStart is what a passed first stage hands to the background stage.
type stagedStart struct {
	releaseID string
	rel       *release
	name      string
	rest      []healthProbe
	postedAt  time.Time // newest NZB post date, for retention routing
	staged    *core.StagedHealth
	fo        fetchOpts
	trace     HealthTrace // the first stage's trace
	verdict   time.Duration
}

// startStagedHealth starts the background stage of a staged
// check whose first stage passed. It returns false when the engine is
// closing (the check then reports ErrClosed, like any check would).
func (e *Engine) startStagedHealth(parent context.Context, st stagedStart) bool {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return false
	}
	st.rel.refs++ // held until the background stage ends
	e.wg.Add(1)
	e.mu.Unlock()

	deadline := time.Now().Add(stagedHealthTimeout)
	if st.staged.RequireBeforePlayback {
		// Preserve the foreground health budget when opening and the rest of the
		// sample run concurrently.
		if foreground, ok := parent.Deadline(); ok && foreground.Before(deadline) {
			deadline = foreground
		}
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(parent), deadline)
	st.staged.MarkStartedWithCancel(cancel)
	stop := context.AfterFunc(e.ctx, cancel)
	ctx, evidence := core.WithReleaseEvidence(ctx)
	go func() {
		defer e.wg.Done()
		defer e.release(st.rel)
		defer stop()
		defer cancel()
		started := time.Now()
		out := e.checkRest(ctx, st)
		elapsed := time.Since(started)
		var err error
		switch {
		case out.missing > 0:
			evidence.ConfirmMissing(out.absentID)
			err = fmt.Errorf("stream: %d of %d sampled articles of %s missing (background stage: %s): %w", out.missing, out.total, st.name, out.reason, core.ErrArticleMissing)
		case out.err != nil:
			err = out.err
		default:
			err = ctx.Err()
		}
		damaged := out.missing > 0
		trace := st.trace
		trace.Stage2Samples = out.total
		if debuggate.Enabled(ctx, e.log) {
			e.log.Debug("release health completed", "release_ref", logredact.Fingerprint(st.releaseID), "healthy", err == nil, "outcome", logredact.ErrorKind(err),
				"total", st.verdict, "parse", trace.Parse, "plan", trace.Plan, "par2", trace.Par2,
				"sample", trace.STAT, "body", trace.Body, "samples", trace.Samples+out.total,
				"bodyProbes", trace.BodyProbes+out.bodyProbes, "bodyOK", trace.BodyOK+out.bodyOK,
				"stage1_ms", trace.Stage1.Milliseconds(), "stage1_samples", trace.Stage1Samples,
				"stage2_ms", elapsed.Milliseconds(), "stage2_samples", out.total,
				"background", true, "quick_recheck", trace.Quick)
		}
		if damaged {
			// Play may already be reading this release: say so, so the
			// playback log's failover line can be matched to it.
			e.log.Warn("release health stage 2 found damage", "release_ref", logredact.Fingerprint(st.releaseID),
				"reason", logredact.String(out.reason), "stage2_ms", elapsed.Milliseconds(), "stage2_samples", out.total,
				"quick_recheck", trace.Quick)
		}
		st.staged.Finish(core.StagedHealthResult{Err: err, Evidence: evidence})
	}()
	return true
}

// checkRest checks the rest of the sample. Work a viewer waits for never
// queues behind background work: when playback needs the verdict it runs at
// the viewer's priority from the start, and when a playback begins to wait
// later, a second run at that priority joins the background one. The first
// conclusive answer counts.
func (e *Engine) checkRest(ctx context.Context, st stagedStart) sampleOutcome {
	run := func(ctx context.Context) sampleOutcome {
		return e.checkProbes(ctx, st.postedAt, st.rest, func(ref slotRef) bool { return e.repairHealthSample(ctx, st.rel, ref, st.fo) })
	}
	if st.staged.RequireBeforePlayback {
		return run(ctx)
	}
	start := func(ctx context.Context) (<-chan sampleOutcome, context.CancelFunc) {
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan sampleOutcome, 1)
		go func() { done <- run(ctx) }()
		return done, cancel
	}
	background, stopBackground := start(core.WithBackgroundBudget(ctx, nil))
	defer stopBackground()
	select {
	case out := <-background:
		return out
	case <-st.staged.Wanted():
	}
	viewer, stopViewer := start(ctx)
	defer stopViewer()
	select {
	case out := <-viewer:
		stopBackground()
		<-background
		return out
	case out := <-background:
		if out.err != nil {
			return <-viewer
		}
		stopViewer()
		<-viewer
		return out
	}
}
