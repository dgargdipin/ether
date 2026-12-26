package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Check implements core.HealthChecker. It parses the NZB, inspects the
// archive headers of the main video (rejecting compressed, solid and
// unsupported encryption and releases without a playable file) and STATs a
// spread sample of the main video's articles in parallel: the first, the
// last and evenly spaced ones across every volume.
//
// healthy=false comes with an error saying why: one wrapping
// core.ErrArticleMissing (sampled articles are gone or the NZB is
// incomplete), one of the package's rejection errors (see IsRejection), or a
// transient error (network, context).
//
// When the release carries a small PAR2 index it is read alongside, and the
// first article of the main video (or first archive volume) is checked
// against the recorded length, first-16 KiB MD5 and covered slice
// checksums; a mismatch is reported as unhealthy with an error wrapping
// ErrPar2Mismatch (a rejection). A missing or unusable PAR2 is ignored.
//
// The index built here is kept, so an Open of the same NZB right after a
// successful Check does not repeat the header fetches.
func (e *Engine) Check(ctx context.Context, nzbData []byte) (healthy bool, err error) {
	return e.CheckRelease(ctx, "", nzbData)
}

// CheckRelease is Check for a known release ID: the PAR2 index and the
// archive heads it reads are kept in the segment cache under that ID, so
// the Open that follows a passed check finds them there as well as in the
// hot buffer. Implements core.ReleaseHealthChecker.
type healthWorkKey struct{}

func (e *Engine) CheckRelease(ctx context.Context, releaseID string, nzbData []byte) (healthy bool, err error) {
	var healthFile string
	var healthSize int64
	if rec, ok := e.cache.(core.CacheProvenanceRecorder); ok && releaseID != "" {
		defer func() {
			rec.RecordProvenance(core.CacheProvenance{ReleaseID: releaseID, File: healthFile, Size: healthSize, Origin: "Usenet", Cause: core.CacheCauseQualityCheck})
		}()
	}
	var repairDeadline time.Time
	if e.repairOptions().Enabled {
		repairDeadline = time.Now().Add(15 * time.Second)
	}
	ctx = context.WithValue(ctx, healthWorkKey{}, true)
	fo := fetchOpts{cacheID: releaseID}
	// A Play waiting on this check may warm its open and probe once the
	// plan is built (core.WithPlanReady); it hears the verdict here.
	checkStarted := time.Now()
	var planVerdict func(bool, time.Duration)
	defer func() {
		if planVerdict == nil {
			return
		}
		if healthy && err == nil {
			planVerdict(true, time.Since(checkStarted))
			return
		}
		// Preserve early-warmed open/probe across a health-check timeout so a
		// lastResort promotion can reuse it instead of re-opening from scratch;
		// selectInitialSource's defer closes any unused warm handle on return.
		if !errors.Is(err, context.DeadlineExceeded) {
			planVerdict(false, time.Since(checkStarted))
		}
	}()
	defer func() {
		if err != nil && IsRejection(err) {
			err = fmt.Errorf("%w: %w", core.ErrReleaseRejected, err)
		}
	}()
	trace := HealthTrace{}
	started := time.Now()
	// A staged verdict (core.StagedHealth) is only supported for a concrete release.
	staged := core.StagedHealthFrom(ctx)
	if releaseID == "" {
		staged = nil
	}
	backgroundLog := false // the background stage logs the completed line
	defer func() {
		e.healthMu.Lock()
		e.healthTrace = trace
		e.healthMu.Unlock()
		total := time.Since(started)
		if !backgroundLog && debuggate.Enabled(ctx, e.log) {
			e.log.Debug("release health completed", "release_ref", logredact.Fingerprint(releaseID), "healthy", healthy, "outcome", logredact.ErrorKind(err),
				"total", total, "parse", trace.Parse, "plan", trace.Plan, "par2", trace.Par2,
				"sample", trace.STAT, "body", trace.Body, "samples", trace.Samples,
				"bodyProbes", trace.BodyProbes, "bodyOK", trace.BodyOK,
				"statWall", trace.StatWall, "statConns", trace.StatConns, "statDepth", trace.StatDepth,
				"statResent", trace.StatResent, "statResentWon", trace.StatResentWon, "statResentWait", trace.StatResentWait,
				"retentionDemoted", trace.RetentionDemoted,
				"stage1_ms", trace.Stage1.Milliseconds(), "stage1_samples", trace.Stage1Samples,
				"stage2_samples", trace.Stage2Samples,
				"background", trace.Background, "quick_recheck", trace.Quick)
		}
		if !backgroundLog && (total >= time.Second || errors.Is(err, context.DeadlineExceeded)) {
			e.log.Info("release health slow",
				"release_ref", logredact.Fingerprint(releaseID),
				"healthy", healthy,
				"outcome", logredact.ErrorKind(err),
				"total_ms", total.Milliseconds(),
				"parse_ms", trace.Parse.Milliseconds(),
				"plan_ms", trace.Plan.Milliseconds(),
				"par2_ms", trace.Par2.Milliseconds(),
				"stat_ms", trace.STAT.Milliseconds(),
				"body_ms", trace.Body.Milliseconds(),
				"samples", trace.Samples,
				"body_probes", trace.BodyProbes,
				"stat_conns", trace.StatConns,
				"stage1_ms", trace.Stage1.Milliseconds(),
				"stage2_samples", trace.Stage2Samples)
		}
	}()
	if err := e.ctx.Err(); err != nil {
		return false, ErrClosed
	}
	parseStart := time.Now()
	rel, err := e.acquire(nzbData, releaseID)
	trace.Parse = time.Since(parseStart)
	if err != nil {
		return false, err
	}
	defer e.release(rel)

	b := &builder{e: e, rel: rel, prio: healthPriority(ctx)}
	cands := b.candidates(rel.files)
	if gap := b.listedRARGap(cands); gap != nil {
		return false, gap
	}

	needsIdentification := b.shouldProbe(cands)
	extendedPlan := false
	if needsIdentification && len(b.unknownFilesExcept(nil, 2)) == 2 && !rel.hasReusablePlan() {
		var cancel context.CancelFunc
		ctx, cancel = core.ObfuscatedHealthContext(ctx)
		if cancel != nil {
			extendedPlan = true
			defer cancel()
		}
	}
	if !repairDeadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, repairDeadline)
		defer cancel()
	}
	if !needsIdentification && len(cands) > 0 {
		// All possible layouts already have gaps in their listed volumes.
		// No header, PAR2 or article download can replace a missing NZB file.
		gap := b.archiveGap(cands[0])
		if gap != nil {
			allIncomplete := true
			for _, c := range cands[1:] {
				if b.archiveGap(c) == nil {
					allIncomplete = false
					break
				}
			}
			if allIncomplete && len(b.unknownFilesExcept(nil, 1)) == 0 {
				return false, gap
			}
		}
	}

	// STAT the likely main candidate while its headers are inspected.
	type statResult struct {
		files    []*postedFile
		out      sampleOutcome
		duration time.Duration
		// staged: out covers the first stage only; rest is the background
		// stage of the same sample.
		staged bool
		rest   []healthProbe
	}
	// sample checks files' health sample, or its first stage when staged.
	// STAT-untrusted mode (BODY probes widened across the spread) is never
	// staged: its BODY probes are the real check.
	sample := func(ctx context.Context, files []*postedFile) statResult {
		started := time.Now()
		repair := func(ref slotRef) bool { return e.repairHealthSample(ctx, rel, ref, fo) }
		if staged == nil {
			out := e.statSample(ctx, files, repair)
			return statResult{files: files, out: out, duration: time.Since(started)}
		}
		probes, spreadLen, statUntrusted := e.healthProbes(files, 0)
		res := statResult{files: files}
		if !statUntrusted && !e.statUntrusted() {
			probes, res.rest = splitHealthProbes(probes, files, spreadLen, staged.Quick)
			res.staged = len(res.rest) > 0
		}
		res.out = e.checkProbes(ctx, newestPost(files), probes, repair)
		res.duration = time.Since(started)
		return res
	}
	tentativeCh := make(chan statResult, 1)
	var statCh <-chan statResult = tentativeCh
	sctx, cancelStats := context.WithCancel(ctx)
	defer cancelStats()
	tentativeCtx, cancelTentative := context.WithCancel(sctx)
	defer cancelTentative()
	var sampleOnce sync.Once
	var tentativeFiles []*postedFile
	startSample := func(files []*postedFile) {
		sampleOnce.Do(func() {
			tentativeFiles = files
			go func() { tentativeCh <- sample(tentativeCtx, files) }()
		})
	}
	earlySample := len(cands) > 0 && !needsIdentification && b.archiveGap(cands[0]) == nil
	if earlySample {
		startSample(cands[0].files)
	}
	record := func(res statResult) {
		trace.STAT, trace.Samples = res.duration, res.out.total
		trace.Body, trace.BodyProbes, trace.BodyOK = res.out.bodyDuration, res.out.bodyProbes, res.out.bodyOK
		trace.FailFast, trace.FailReason = res.out.failFast, res.out.reason
		st := res.out.stat
		trace.StatConns, trace.StatDepth = st.Conns, st.Depth
		trace.StatResent, trace.StatResentWon, trace.StatResentWait = st.Resent, st.ResentWon, st.ResentWait
		trace.StatWall, trace.RetentionDemoted = st.Wall, st.RetentionDemoted
		trace.Stage1, trace.Stage1Samples = res.duration, res.out.total
		trace.Stage2Samples, trace.Background = 0, false
		trace.Quick = res.staged && staged.Quick
		if res.staged {
			trace.Stage2Samples = len(res.rest)
		}
	}

	// Tag planning and PAR2 fetches with the release's stream key so parallel
	// articles (e.g. archive heads or multi-article PAR2 indexes) benefit from
	// overtaken straggler hedging, matching Engine.openRelease.
	planCtx := core.WithStreamKey(sctx, rel)
	if !core.IsBackgroundCheck(ctx) {
		planCtx = core.WithStartupArticle(planCtx)
	}

	// Read the PAR2 index (if small) alongside, so the first volume can be
	// checked against it as soon as the plan is ready.
	par2Done := make(chan struct{})
	if idx := rel.par2IndexFile(); idx != nil {
		go func() {
			defer close(par2Done)
			rel.loadPar2(planCtx, healthPriority(planCtx), fo, idx)
		}()
	} else {
		close(par2Done)
	}

	type planned struct {
		p       *plan
		err     error
		elapsed time.Duration
	}
	planCh := make(chan planned, 1)
	go func() {
		started := time.Now()
		p, err := rel.ensurePlanWithCandidate(planCtx, healthPriority(planCtx), releaseID, startSample)
		// Identification can reject before announcing any candidate. Always
		// settle the sample channel so cancellation cleanup can join it.
		startSample(nil)
		planCh <- planned{p, err, time.Since(started)}
	}()
	type par2Result struct {
		err     error
		elapsed time.Duration
	}
	par2VerifyCh := make(chan par2Result, 1)
	var openingDone <-chan struct{}
	var ready planned
	var res statResult
	gotStats, gotPlan, gotPar2 := false, false, false
	par2VerifyStarted := false
	defer func() {
		cancelStats()
		if openingDone != nil {
			<-openingDone
		}
		if !gotStats {
			reason := trace.FailReason
			res = <-statCh
			record(res)
			if reason != "" {
				trace.FailReason = reason
			}
		}
		if !gotPlan {
			ready = <-planCh
			trace.Plan = ready.elapsed
		}
		if par2VerifyStarted && !gotPar2 {
			trace.Par2 = (<-par2VerifyCh).elapsed
		}
		<-par2Done
		sampledSelectedFiles := ready.p != nil && sameFiles(res.files, ready.p.vols)
		sampledEarlyFiles := ready.p == nil && earlySample && sameFiles(res.files, tentativeFiles)
		if staged == nil && res.out.allObservedAbsent &&
			(sampledSelectedFiles || sampledEarlyFiles) &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, core.ErrArticleMissing)) {
			core.ReleaseEvidenceFrom(ctx).ConfirmMissing(res.out.confirmedAbsentID)
			err = core.ErrSampledArticlesAbsent
		}
	}()
	par2Fail := func(err error) {
		if errors.Is(err, ErrPar2Mismatch) {
			trace.FailReason = par2Reason(err)
		}
	}
	for !gotStats || !gotPlan || !gotPar2 {
		select {
		case <-ctx.Done():
			cancelStats()
			if !gotPlan {
				ready = <-planCh
				gotPlan = true
				trace.Plan = ready.elapsed
				if IsRejection(ready.err) {
					return false, ready.err
				}
				if errors.Is(ready.err, core.ErrSourceLayoutUnknown) {
					// The plan may have seen cancelStats before the reason.
					return false, fmt.Errorf("%w: %w", core.ErrSourceLayoutUnknown, ctx.Err())
				}
			}
			if needsIdentification && ready.p == nil {
				return false, fmt.Errorf("%w: %w", core.ErrSourceLayoutUnknown, ctx.Err())
			}
			if extendedPlan && ready.p != nil {
				// Preserve a conclusive negative if it arrived alongside the
				// deadline. Only evidence for the selected layout applies.
				if !gotStats {
					res = <-statCh
					gotStats = true
					record(res)
				}
				if sameFiles(res.files, ready.p.vols) {
					if res.out.missing > 0 {
						core.ReleaseEvidenceFrom(ctx).ConfirmMissing(res.out.absentID)
						return false, fmt.Errorf("stream: sampled BODY or STAT unavailable: %w", core.ErrArticleMissing)
					}
					if errors.Is(res.out.err, core.ErrSourceUnavailable) ||
						(res.out.err != nil && !errors.Is(res.out.err, context.Canceled) && !errors.Is(res.out.err, context.DeadlineExceeded)) {
						return false, res.out.err
					}
				}
				_, par2Err := ready.p.par2Verdict()
				if par2VerifyStarted && !gotPar2 {
					pr := <-par2VerifyCh
					gotPar2 = true
					trace.Par2 = pr.elapsed
					if pr.err != nil {
						par2Err = pr.err
					}
				}
				if IsRejection(par2Err) {
					par2Fail(par2Err)
					return false, par2Err
				}
			}
			return false, ctx.Err()
		case res = <-statCh:
			gotStats = true
			record(res)
			// Newly identified obfuscated candidates may still fall through
			// to another archive if the first contains no video. Its sample
			// must not reject the eventual candidate before planning settles.
			// Likewise, a transient STAT error must not cancel planning before
			// an archive header check can report a permanent rejection.
			if (earlySample && res.out.missing > 0) || (gotPlan && sameFiles(res.files, ready.p.vols) && (res.out.err != nil || res.out.missing > 0)) {
				cancelStats()
				if res.out.err != nil {
					return false, res.out.err
				}
				core.ReleaseEvidenceFrom(ctx).ConfirmMissing(res.out.absentID)
				return false, fmt.Errorf("stream: sampled BODY or STAT unavailable: %w", core.ErrArticleMissing)
			}
		case ready = <-planCh:
			gotPlan = true
			trace.Plan = ready.elapsed
			if ready.err != nil {
				par2Fail(ready.err)
				return false, ready.err
			}
			if gotStats && sameFiles(res.files, ready.p.vols) && (res.out.err != nil || res.out.missing > 0) {
				cancelStats()
				if res.out.err != nil {
					return false, res.out.err
				}
				core.ReleaseEvidenceFrom(ctx).ConfirmMissing(res.out.absentID)
				return false, fmt.Errorf("stream: sampled BODY or STAT unavailable: %w", core.ErrArticleMissing)
			}
			// Fire PlanReady immediately so early_warm (OpenForProbe + NativeProbe
			// + MKV Cues + opening prefetch) overlaps with PAR2 download/verify
			// as well as STAT/BODY sampling. If verifyPar2 later rejects the
			// release, the deferred planVerdict cancels early_warm immediately.
			if hook := core.PlanReady(ctx); hook != nil && planVerdict == nil && releaseID != "" &&
				!core.IsBackgroundCheck(ctx) && ready.p.kind != kindArchiveRaw && ctx.Err() == nil {
				planVerdict = hook(releaseID, nzbData, time.Since(checkStarted))
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if !sameFiles(tentativeFiles, ready.p.vols) {
				// The final plan chose a different file. Retire the tentative
				// sample and start the real one alongside PAR2 and opening reads.
				cancelTentative()
				finalCh := make(chan statResult, 1)
				drainTentative := !gotStats
				statCh, gotStats = finalCh, false
				go func(files []*postedFile) {
					if drainTentative {
						<-tentativeCh
					}
					finalCh <- sample(sctx, files)
				}(ready.p.vols)
			}
			// Warm the actual media offset, which can differ from the
			// first NZB article for archived and multipart releases. Store
			// decoded segments through the same cache the playback open reads.
			if staged != nil && ready.p.size > 0 && ready.p.kind != kindArchiveRaw {
				done := make(chan struct{})
				openingDone = done
				go func(p *plan) {
					defer close(done)
					started := time.Now()
					var first [1]byte
					openingFetch := fo
					// A vault-backed open can use a different in-memory
					// release key, but shares this release's disk slots.
					openingFetch.drain = true
					n, err := readPlan(planCtx, e, rel, p, first[:], 0, healthPriority(planCtx), openingFetch)
					e.log.DebugContext(planCtx, "Usenet health opening read", "release_ref", logredact.Fingerprint(releaseID),
						"bytes", n, "elapsed_ms", time.Since(started).Milliseconds(), "outcome", logredact.ErrorKind(err))
				}(ready.p)
			}
			// Beside the STAT/BODY probes and early warm-up still running:
			// verify the first volume's head (fetched by the plan) against PAR2.
			if done, perr := ready.p.par2Verdict(); done {
				gotPar2 = true
				if perr != nil {
					par2Fail(perr)
					return false, perr
				}
			} else if rel.par2IndexFile() == nil && rel.par2Ready() == nil {
				gotPar2 = true
			} else {
				par2VerifyStarted = true
				go func(p *plan) {
					started := time.Now()
					perr := rel.verifyPar2(planCtx, p, healthPriority(planCtx), fo, true)
					par2VerifyCh <- par2Result{err: perr, elapsed: time.Since(started)}
				}(ready.p)
			}
		case pr := <-par2VerifyCh:
			gotPar2 = true
			trace.Par2 = pr.elapsed
			if pr.err != nil {
				par2Fail(pr.err)
				return false, pr.err
			}
		}
	}
	p := ready.p
	healthFile, healthSize = p.name, p.size
	record(res)
	if res.out.err != nil {
		return false, res.out.err
	}
	if res.out.missing > 0 {
		core.ReleaseEvidenceFrom(ctx).ConfirmMissing(res.out.absentID)
		return false, fmt.Errorf("stream: %d of %d sampled articles of %s missing: %w", res.out.missing, res.out.total, p.name, core.ErrArticleMissing)
	}
	awaitOpening := func() {
		if openingDone != nil {
			<-openingDone
			openingDone = nil
		}
	}
	if !res.staged {
		awaitOpening()
		return true, nil
	}
	// The first stage passed: Play may start while the rest of the same
	// sample is checked in the background.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	trace.Background = true
	if !e.startStagedHealth(ctx, stagedStart{
		releaseID: releaseID, rel: rel, name: p.name, rest: res.rest, postedAt: newestPost(res.files), staged: staged, fo: fo,
		trace: trace, verdict: time.Since(started),
	}) {
		trace.Background = false
		return false, ErrClosed
	}
	backgroundLog = true
	awaitOpening()
	return true, nil
}

func sameFiles(a, b []*postedFile) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// healthSample picks n slots spread over the concatenated parts of files:
// always the first and the last, the rest evenly spaced.
func healthSample(files []*postedFile, n int) []slotRef {
	var total int
	for _, pf := range files {
		total += pf.numSlots()
	}
	if total == 0 {
		return nil
	}
	if n < 2 {
		n = 2
	}
	at := func(g int) slotRef {
		for _, pf := range files {
			if g < pf.numSlots() {
				return slotRef{pf, g}
			}
			g -= pf.numSlots()
		}
		last := files[len(files)-1]
		return slotRef{last, last.numSlots() - 1}
	}
	if total <= n {
		out := make([]slotRef, 0, total)
		for g := 0; g < total; g++ {
			out = append(out, at(g))
		}
		return out
	}
	out := make([]slotRef, 0, n)
	prev := -1
	for j := 0; j < n; j++ {
		g := int((int64(j)*int64(total-1) + int64(n-1)/2) / int64(n-1))
		if g == prev {
			continue
		}
		prev = g
		out = append(out, at(g))
	}
	return out
}

// healthHeadMinSlots is the baseline leading-article window for small
// releases (matching the original 12-article / ~9 MB head check). Larger
// releases scale up to healthHeadMaxSlots (~96 MB at typical 750 KB articles).
const (
	healthHeadMinSlots     = 12
	healthHeadMaxSlots     = 128
	healthHeadStep         = 128
	healthHeadScaleStart   = 3072
	healthSpreadStep       = 256
	healthMaxSpreadSamples = 256
	// healthMaxVolumeFiles caps per-volume endpoint STATs (2 per volume, at
	// most 128 STATs) so 500-volume RAR releases cannot add unbounded STAT
	// traffic on top of the spread and head samples. Archives up to this size
	// sample every volume's first and last article; larger archives stratify
	// evenly across volumes while always covering the first and last volume.
	healthMaxVolumeFiles = 64
)

// scaledHeadSlots scales the leading head window with total article count so
// small releases keep their fast 12-article startup cost while large releases
// cover up to healthHeadMaxSlots leading articles.
func scaledHeadSlots(totalSlots int) int {
	scaled := healthHeadMinSlots + max(0, totalSlots-healthHeadScaleStart)/healthHeadStep
	return min(scaled, healthHeadMaxSlots)
}

// scaledSpreadSamples scales the spread sample count with total article count
// so large 4K remuxes do not leave multi-gigabyte blind spots between samples.
// The configured base (default 12) is preserved as the minimum; the result is
// capped at healthMaxSpreadSamples to keep pipelined STAT traffic bounded.
func scaledSpreadSamples(base, totalSlots int) int {
	if base <= 0 {
		base = 12
	}
	scaled := totalSlots / healthSpreadStep
	if scaled > healthMaxSpreadSamples {
		scaled = healthMaxSpreadSamples
	}
	if scaled > base {
		return scaled
	}
	return base
}

// withHead adds the first k slots of files to a sample, without repeats.
func withHead(refs []slotRef, files []*postedFile, k int) []slotRef {
	return withHeadBounded(refs, files, k, 0)
}

func withHeadBounded(refs []slotRef, files []*postedFile, k, maxSamples int) []slotRef {
	if maxSamples > 0 && len(refs) >= maxSamples {
		return refs
	}
	seen := map[slotRef]bool{}
	for _, r := range refs {
		seen[r] = true
	}
	for _, pf := range files {
		for i := 0; i < pf.numSlots() && k > 0; i++ {
			k--
			ref := slotRef{pf, i}
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
				if maxSamples > 0 && len(refs) >= maxSamples {
					return refs
				}
			}
		}
		if k == 0 {
			break
		}
	}
	return refs
}

// withVolumeSamples keeps small volumes from disappearing between the global
// spread samples. Two pipelined STATs per volume bound the extra traffic;
// the existing BODY probes still validate the global sample against takedowns.
func withVolumeSamples(refs []slotRef, files []*postedFile) []slotRef {
	return withVolumeSamplesBounded(refs, files, 0)
}

func withVolumeSamplesBounded(refs []slotRef, files []*postedFile, maxSamples int) []slotRef {
	if maxSamples > 0 && len(refs) >= maxSamples {
		return refs
	}
	nonEmpty := make([]*postedFile, 0, len(files))
	for _, pf := range files {
		if pf.numSlots() > 0 {
			nonEmpty = append(nonEmpty, pf)
		}
	}
	if len(nonEmpty) == 0 {
		return refs
	}
	picked := nonEmpty
	if len(nonEmpty) > healthMaxVolumeFiles {
		picked = make([]*postedFile, 0, healthMaxVolumeFiles)
		prev := -1
		for j := 0; j < healthMaxVolumeFiles; j++ {
			idx := int((int64(j)*int64(len(nonEmpty)-1) + int64(healthMaxVolumeFiles-1)/2) / int64(healthMaxVolumeFiles-1))
			if idx == prev {
				continue
			}
			prev = idx
			picked = append(picked, nonEmpty[idx])
		}
	}
	seen := make(map[slotRef]bool, len(refs))
	for _, ref := range refs {
		seen[ref] = true
	}
	for _, pf := range picked {
		n := pf.numSlots()
		for _, slot := range []int{0, n - 1} {
			ref := slotRef{pf, slot}
			if !seen[ref] {
				refs = append(refs, ref)
				seen[ref] = true
				if maxSamples > 0 && len(refs) >= maxSamples {
					return refs
				}
			}
		}
	}
	return refs
}

type slotRef struct {
	pf   *postedFile
	slot int
}

// Optional fetcher capabilities the health check uses when present. The
// production fetcher (internal/usenet) implements all of them; plain
// core.ArticleFetcher implementations fall back to per-article Stat and a
// full Body fetch for probes.
type bodyPartChecker interface {
	CheckBodyPart(context.Context, string, []string, core.Priority, core.ArticlePart) error
}
type bodyChecker interface {
	CheckBody(context.Context, string, []string, core.Priority) error
}
type statStreamer interface {
	StatStream(context.Context, []string, func(id string, present bool) bool) error
}

// sampleOutcome is the verdict of sampling one candidate's articles.
type sampleOutcome struct {
	allObservedAbsent bool
	confirmedAbsentID string
	absentID          string
	missingFile       *postedFile
	missing           int
	checked           int
	total             int
	bodyProbes        int
	bodyOK            int
	bodyDuration      time.Duration // slowest BODY probe
	failFast          bool          // bailed on the first confirmed miss
	missingFromNZB    bool          // confirmed miss was an empty slot in the NZB XML
	reason            string        // which probe confirmed the miss
	err               error
	stat              core.StatTraceStats
}

// newestPost is the latest NZB post date of files (zero when none is
// known): a sample of several volumes is as young as its newest part.
func newestPost(files []*postedFile) time.Time {
	var t time.Time
	for _, pf := range files {
		if pf != nil && pf.file != nil && pf.file.Date.After(t) {
			t = pf.file.Date
		}
	}
	return t
}

// expectedPart is what the yEnc header of slot's article must say, so far
// as the index already knows it: the part number and total always, the
// file size and byte range once learned from a fetched header.
func (pf *postedFile) expectedPart(slot int) core.ArticlePart {
	want := core.ArticlePart{Part: slot + 1, Total: pf.numSlots()}
	pf.mu.RLock()
	defer pf.mu.RUnlock()
	if pf.known {
		want.FileSize = pf.size
	}
	if slot >= 0 && slot < len(pf.slots) && pf.slots[slot].known {
		// Slots are [begin,end) 0-based; yEnc is 1-based inclusive.
		want.Begin = pf.slots[slot].begin + 1
		want.End = pf.slots[slot].end
	}
	return want
}

// bodyProbeSlots picks which samples get a real BODY (yEnc header) probe:
// one or two mid-file segments, where DMCA takedowns hide behind STAT 223.
func bodyProbeSlots(n int) map[int]bool {
	switch {
	case n >= 4:
		return map[int]bool{n / 3: true, n * 2 / 3: true}
	case n == 3:
		return map[int]bool{1: true}
	}
	return nil
}

// statSample checks the health sample of files: BODY probes on the
// mid-file samples run concurrently with pipelined STATs of the rest, and
// the first article confirmed missing on every provider tier ends the
// check immediately — outstanding STAT and BODY work is cancelled rather
// than awaited. When STAT has been failing real downloads, BODY probes widen
// across the spread sample and include a full decoded segment fetch.
func (e *Engine) statSample(parent context.Context, files []*postedFile, repairs ...func(slotRef) bool) (out sampleOutcome) {
	return e.statSampleBounded(parent, files, 0, repairs...)
}

func (e *Engine) selectHealthSamples(files []*postedFile, maxSamples int) (refs []slotRef, spreadLen int) {
	var totalSlots int
	for _, pf := range files {
		totalSlots += pf.numSlots()
	}
	headN := scaledHeadSlots(totalSlots)
	spreadN := scaledSpreadSamples(e.opts.HealthSamples, totalSlots)
	if maxSamples > 0 {
		// Reserve probes for the baseline head window and multi-volume
		// endpoints so scaled spread samples cannot exhaust maxSamples and
		// skip early missing articles or small volumes.
		headReserve := min(healthHeadMinSlots, totalSlots)
		volReserve := 0
		if len(files) > 1 {
			volReserve = min(2*len(files), maxSamples/4)
		}
		spreadBudget := maxSamples - headReserve - volReserve
		if spreadBudget < 1 {
			spreadBudget = max(maxSamples/2, 1)
		}
		if spreadN > spreadBudget {
			spreadN = spreadBudget
		}
	}
	refs = healthSample(files, spreadN)
	if maxSamples > 0 && len(refs) > maxSamples {
		refs = refs[:maxSamples]
	}
	spreadLen = len(refs)
	if maxSamples > 0 {
		refs = withHeadBounded(refs, files, min(headN, healthHeadMinSlots), maxSamples)
		refs = withVolumeSamplesBounded(refs, files, maxSamples)
		if headN > healthHeadMinSlots {
			refs = withHeadBounded(refs, files, headN, maxSamples)
		}
	} else {
		refs = withVolumeSamples(refs, files)
		refs = withHead(refs, files, headN)
	}
	return refs, spreadLen
}

func (e *Engine) statSampleBounded(parent context.Context, files []*postedFile, maxSamples int, repairs ...func(slotRef) bool) (out sampleOutcome) {
	probes, _, _ := e.healthProbes(files, maxSamples)
	return e.checkProbes(parent, newestPost(files), probes, repairs...)
}

// healthProbe is one sampled article and how the health check verifies it.
type healthProbe struct {
	ref  slotRef
	body bool // a BODY (yEnc header) probe instead of a STAT
	full bool // a full decoded segment fetch (STAT untrusted)
}

// healthProbes is the health sample of files with the way each article is
// checked. spreadLen counts the leading spread samples (the rest are the
// head window and volume endpoints).
func (e *Engine) healthProbes(files []*postedFile, maxSamples int) (probes []healthProbe, spreadLen int, statUntrusted bool) {
	refs, spreadLen := e.selectHealthSamples(files, maxSamples)
	// BODY probes stay on the spread sample; the head is STAT-only.
	var body map[int]bool
	fullSlot := -1
	statUntrusted = e.statUntrusted()
	if statUntrusted {
		body, fullSlot = untrustedBodyProbeSlots(spreadLen)
	} else {
		body = bodyProbeSlots(spreadLen)
	}
	probes = make([]healthProbe, len(refs))
	for i, ref := range refs {
		probes[i] = healthProbe{ref: ref, body: body[i], full: i == fullSlot}
	}
	return probes, spreadLen, statUntrusted
}

// checkProbes checks one health sample: BODY probes run concurrently with
// pipelined STATs of the rest, and the first article confirmed missing on
// every provider tier ends the check immediately.
func (e *Engine) checkProbes(parent context.Context, postedAt time.Time, plan []healthProbe, repairs ...func(slotRef) bool) (out sampleOutcome) {
	out.total = len(plan)
	if err := parent.Err(); err != nil {
		out.err = err
		return out
	}
	if len(plan) == 0 {
		out.err = core.ErrSourceUnavailable
		return out
	}
	// The fetcher reports how the STAT sample ran (connections, depth,
	// re-sent stragglers) and asks providers whose learned retention covers
	// the post first. Read after every worker has returned.
	statTrace := new(core.StatTrace)
	defer func() { out.stat = statTrace.Stats() }()
	ctx, cancel := context.WithCancel(core.WithPostedAt(core.WithStatTrace(parent, statTrace), postedAt))
	var openingHits int
	defer func() {
		if openingHits > 0 {
			e.log.DebugContext(parent, "Usenet health reused opening STAT", "opening_stat_hits", openingHits,
				"sample_count", out.total)
		}
	}()
	var wg sync.WaitGroup

	type event struct {
		ref         slotRef
		body        bool
		statDone    bool // the STAT stream ended; err explains undecided ids
		missing     bool
		id          string
		err         error
		dur         time.Duration
		interrupted bool
	}
	events := make(chan event, len(plan)+1)
	bodySlots := make(chan struct{}, e.opts.HealthParallel)

	var statIDs []string
	statRefs := make(map[string]slotRef, len(plan))
	evidence := core.ReleaseEvidenceFrom(ctx)
	repairEnabled := len(repairs) > 0 && e.repairOptions().Enabled
	observed, absent := 0, 0
	observe := func(ev event, settled bool) {
		// An interrupted request contributes no answer. Provider failures
		// reported while the probe was live still make the sample mixed.
		if evidence == nil || ev.interrupted || ev.statDone && ev.err == nil {
			return
		}
		observed++
		ref := ev.ref
		if ref.pf == nil {
			ref = statRefs[ev.id]
		}
		if ev.missing && evidence.HasConfirmedAbsence(ev.id) && ref.pf != nil &&
			len(ref.pf.alternates(ref.slot)) == 0 && (settled || !repairEnabled) {
			absent++
			out.confirmedAbsentID = ev.id
		}
	}
	defer func() {
		cancel()
		wg.Wait()
		if evidence == nil {
			return
		}
		close(events)
		for ev := range events {
			// One unrepaired hole already meets the damage threshold.
			observe(ev, out.missing > 0 && !out.missingFromNZB)
		}
		// Use the completed check's damage threshold on the observations
		// actually made. Unanswered probes never count toward it.
		out.allObservedAbsent = observed == absent && !statTrace.Stats().Undecided &&
			core.ArticleSampleVerdict(parent, observed, observed, absent) == "sampled-damaged"
	}()
	for _, probe := range plan {
		ref := probe.ref
		id := ref.pf.msgID(ref.slot)
		body := probe.body
		full := probe.full
		switch {
		case id == "":
			events <- event{body: body, missing: true, ref: ref}
		case body:
			out.bodyProbes++
			wg.Add(1)
			go func(ref slotRef, id string, full bool) {
				defer wg.Done()
				select {
				case bodySlots <- struct{}{}:
					defer func() { <-bodySlots }()
				case <-ctx.Done():
					return
				}
				if ctx.Err() != nil {
					return
				}
				started := time.Now()
				var err error
				if full {
					err = e.probeFullSampleBody(ctx, ref, id)
				} else {
					err = e.probeSampleBody(ctx, ref, id)
				}
				events <- event{body: true, ref: ref, missing: isMissing(err), id: id, err: err, dur: time.Since(started), interrupted: err != nil && err == ctx.Err()}
			}(ref, id, full)
		default:
			if _, exists := statRefs[id]; exists {
				out.total-- // STAT observes each message ID once.
				continue
			}
			statRefs[id] = ref
			if openingSTATPresent(ctx, id) {
				openingHits++
				e.noteStatPresent(id)
				events <- event{ref: ref}
				continue
			}
			statIDs = append(statIDs, id)
		}
	}
	if streamer, ok := e.fetcher.(statStreamer); ok && len(statIDs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := streamer.StatStream(ctx, statIDs, func(id string, present bool) bool {
				if present {
					e.noteStatPresent(id)
				}
				events <- event{missing: !present, id: id}
				return ctx.Err() == nil
			})
			events <- event{statDone: true, err: err, interrupted: err != nil && err == ctx.Err()}
		}()
	} else {
		jobs := make(chan string, len(statIDs))
		for _, id := range statIDs {
			jobs <- id
		}
		close(jobs)
		for i := 0; i < min(e.opts.HealthParallel, len(statIDs)); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case id, ok := <-jobs:
						if !ok || ctx.Err() != nil {
							return
						}
						present, err := e.fetcher.Stat(ctx, id)
						if err == nil && present {
							e.noteStatPresent(id)
						}
						events <- event{missing: (!present && err == nil) || isMissing(err), id: id, err: err, interrupted: err != nil && err == ctx.Err()}
					}
				}
			}()
		}
	}

	needStat := len(statIDs)
	statReceived, decided := 0, 0
	var statErr error
	for decided < out.total {
		select {
		case <-parent.Done():
			out.err = parent.Err()
			return out
		case ev := <-events:
			if errors.Is(ev.err, core.ErrBudgetExhausted) {
				out.err = ev.err
				return out
			}
			if ev.statDone {
				// Ids never reported are undecided (a provider errored);
				// they count as decided-with-error, never as missing.
				statErr = ev.err
				observe(ev, true)
				decided += needStat - statReceived
				continue
			}
			decided++
			if ev.body {
				out.bodyDuration = max(out.bodyDuration, ev.dur)
				if ev.err == nil && !ev.missing {
					out.bodyOK++
				}
			} else if ev.id != "" {
				statReceived++
			}
			ref := ev.ref
			if ref.pf == nil && (ev.missing || repairErasure(ev.err)) {
				ref = statRefs[ev.id]
			}
			// A repost of the part (Segment.Alternates) serves it before
			// PAR2 repair is needed: the sample is present after all.
			missingPrimary := ev.missing
			if missingPrimary && ref.pf != nil && len(ref.pf.alternates(ref.slot)) > 0 {
				present, err := e.alternatePresent(ctx, ref, ev.body)
				if present {
					observed++
					out.checked++
					continue
				}
				if parent.Err() != nil {
					observe(ev, false)
					out.err = parent.Err()
					return out
				}
				if err != nil {
					ev.missing, ev.err = false, err
				}
			}
			if (missingPrimary || repairErasure(ev.err)) && repairEnabled {
				if ref.pf != nil && repairs[0](ref) {
					observed++
					out.checked++
					continue
				}
				if parent.Err() != nil {
					observe(ev, false)
					out.err = parent.Err()
					return out
				}
			}
			observe(ev, true)
			if ev.missing || ev.err == nil {
				out.checked++
			}
			if ev.missing {
				out.err = nil // a confirmed miss takes precedence over another sample's timeout
				out.missing = 1
				out.missingFile = ref.pf
				if ref.pf != nil && len(ref.pf.alternates(ref.slot)) == 0 {
					out.absentID = ev.id
				}
				out.failFast = decided < out.total
				kind := "STAT"
				if ev.body {
					kind = "BODY"
				}
				if ev.id == "" {
					out.missingFromNZB = true
					out.reason = "segment absent from NZB"
				} else if ev.err != nil {
					// Keep the underlying reply in the reason: a 451
					// takedown and a plain 430 both read as "missing"
					// for the verdict, but the NNTP code in the error
					// is the only place they remain distinguishable.
					out.reason = fmt.Sprintf("%s missing on %s: %v", kind, ev.id, ev.err)
				} else {
					out.reason = fmt.Sprintf("%s missing on %s", kind, ev.id)
				}
				return out
			}
			if ev.err != nil && parent.Err() == nil {
				out.err = ev.err
				// Another sample may still prove the release is missing.
				// Preserve this transient error, but let a confirmed miss win.
			}
		}
	}
	switch {
	case parent.Err() != nil:
		out.err = parent.Err()
	case statErr != nil:
		out.err = statErr
	case out.err == nil && core.ArticleSampleVerdict(parent, out.total, out.checked, out.missing) == "inconclusive":
		out.err = core.ErrSourceUnavailable
	}
	return out
}

// alternatePresent reports whether a repost of ref's part is available,
// checked the same way the primary was: a BODY probe (whose yEnc header
// must match the slot) or a STAT (upgraded to BODY when STAT is untrusted).
func (e *Engine) alternatePresent(ctx context.Context, ref slotRef, body bool) (bool, error) {
	verifyBody := body || e.statUntrusted()
	var undecided error
	for _, alt := range ref.pf.alternates(ref.slot) {
		var present bool
		var err error
		if verifyBody {
			err = e.probeBody(ctx, ref, alt)
			present = err == nil
		} else {
			present, err = e.fetcher.Stat(ctx, alt)
			if err == nil && present {
				e.noteStatPresent(alt)
			}
		}
		if err == nil && present {
			return true, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil && !isMissing(err) {
			undecided = err
		}
	}
	return false, undecided
}

// healthPriority leaves a pre-play check on the live lane and demotes a
// background validation or optimistic post-start check to prefetch.
func healthPriority(ctx context.Context) core.Priority {
	if core.IsBackgroundCheck(ctx) {
		return core.PriorityPrefetch
	}
	return core.PriorityLive
}

// probeSampleBody runs a primary BODY probe, tolerating obfuscated multi-part
// =ybegin headers whose part/total/size are randomised when the article still
// serves a valid yEnc header and matching =ypart range.
func (e *Engine) probeSampleBody(ctx context.Context, ref slotRef, id string) error {
	checker, ok := e.fetcher.(bodyPartChecker)
	if ok && (ref.pf.numSlots() > 1 || ref.pf.hasFixedSlots()) && ref.pf.untrustedMeta() {
		want := ref.pf.expectedPart(ref.slot)
		err := checker.CheckBodyPart(ctx, id, ref.pf.groups, healthPriority(ctx), core.ArticlePart{Begin: want.Begin, End: want.End})
		e.noteBodyOutcome(id, err, ctx)
		return err
	}
	err := e.probeBody(ctx, ref, id)
	if !ok || !errors.Is(err, core.ErrArticleCorrupt) || ref.pf.numSlots() <= 1 {
		return err
	}
	want := ref.pf.expectedPart(ref.slot)
	err = checker.CheckBodyPart(ctx, id, ref.pf.groups, healthPriority(ctx), core.ArticlePart{Begin: want.Begin, End: want.End})
	e.noteBodyOutcome(id, err, ctx)
	if err == nil {
		ref.pf.markUntrustedMeta()
	}
	return err
}

// probeBody runs one BODY probe, preferring the yEnc-header check that
// validates the part against the NZB.
func (e *Engine) probeBody(ctx context.Context, ref slotRef, id string) error {
	prio := healthPriority(ctx)
	var err error
	switch checker := e.fetcher.(type) {
	case bodyPartChecker:
		err = checker.CheckBodyPart(ctx, id, ref.pf.groups, prio, ref.pf.expectedPart(ref.slot))
	case bodyChecker:
		err = checker.CheckBody(ctx, id, ref.pf.groups, prio)
	default:
		_, err = e.fetcher.Body(ctx, id, ref.pf.groups, prio)
	}
	e.noteBodyOutcome(id, err, ctx)
	return err
}
