package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const broadcastPrewarm = 20 * time.Second
const programmePrewarm = 3 * time.Minute
const broadcastStall = 1500 * time.Millisecond

// broadcastStallReport is a pipeline delay worth naming in the log: a
// quarter of the client's margin at 2 s segments.
const broadcastStallReport = 250 * time.Millisecond

// A live output at least liveWaitLead ahead of the wall clock waits up to
// liveWaitMax for a late picture before holding, absorbing the wait from
// b.lead so entering a hold never triggers catch-up ticks faster than 1.0x.
const (
	liveWaitLead = time.Second
	liveWaitMax  = 40 * time.Millisecond
)

// gcSummary is the Go runtime's recent collection cost, to tell a process
// pause from an encoder stall.
func gcSummary() string {
	var stats debug.GCStats
	debug.ReadGCStats(&stats)
	last := time.Duration(0)
	if len(stats.Pause) > 0 {
		last = stats.Pause[0]
	}
	return fmt.Sprintf("num=%d lastPause=%s totalPause=%s", stats.NumGC, last, stats.PauseTotal)
}

// Resolving/seek/probe may take several round trips before the first picture.
// Startup waits on the screen; the 1.5 s deadline applies after input is flowing.
const broadcastStartup = 45 * time.Second

// A cold programme gets a bounded source-and-picture admission window.
// Its title holds while alternate releases and substitutes are prepared.
const broadcastColdProgrammeWait = 20 * time.Second
const broadcastIdle = 5 * time.Second
const broadcastDVR = 30 * time.Minute

// broadcastPlan is immutable. Open performs blocking resolution away from the
// frame clock. Its release closes the playback/provider reservation exactly once.
type broadcastPlan struct {
	mediaKey               core.RatingKey
	sourceOffset           time.Duration
	interstitial, fallback bool
	liveMoment             bool
	element                string
	policy                 *broadcastPolicyTag
	fill                   bool
	programme              bool
	id                     string
	start, end             time.Time
	open                   func(context.Context) (transcode.Decoder, func(), error)
	failed                 func(error) time.Time
}
type broadcastPlanner interface {
	plans(time.Time) (broadcastPlan, *broadcastPlan)
}
type broadcastRendition struct {
	origin     time.Time
	originErr  error
	originDone chan struct{}
	height     int
	id         string
	encoder    transcode.ContinuousEncoder
	queue      *broadcastFrameQueue
	cancel     context.CancelFunc
	viewers    int
	// started is set on the first tick queued to this rendition; see
	// tickCycle for why that tick must be in phase with tick zero.
	started bool
}
type broadcastMomentInput struct {
	fallback bool
	end      time.Time
}
type broadcastInput struct {
	policy                  *broadcastPolicyTag
	logger                  *slog.Logger
	openedAt, outputOrigin  time.Time
	wallStart               time.Time
	parkedDuration          atomic.Int64
	fpsNum, fpsDen          int
	overlays                *programmeOverlays
	started                 time.Time
	lastFrameAt             time.Time
	stalledNoted            bool
	plan                    broadcastPlan
	decoder                 transcode.Decoder
	release                 func()
	ctx                     context.Context
	cancel                  context.CancelFunc
	frames                  chan transcode.RawFrame
	errs                    chan error
	activate                chan struct{}
	activateOnce, closeOnce sync.Once
}

func (i *broadcastInput) close() {
	if i == nil {
		return
	}
	i.closeOnce.Do(func() {
		i.cancel()
		i.decoder.Close()
		if i.release != nil {
			i.release()
		}
	})
}
func (i *broadcastInput) run(plan broadcastPlan) {
	// The airing plan may be replaced on the frame clock while this reader runs.
	// Decoder diagnostics use the immutable plan captured before launch.
	defer close(i.frames)
	frameNo := int64(0)
	ready := false
	for {
		frame, err := i.decoder.Next(i.ctx)
		if err != nil {
			select {
			case i.errs <- err:
			default:
			}
			return
		}
		if !i.wallStart.IsZero() {
			now := time.Now()
			frameDur := time.Second * time.Duration(i.fpsDen) / time.Duration(i.fpsNum)
			at := i.wallStart.Add(time.Duration(i.parkedDuration.Load())).Add(time.Duration(frameNo) * frameDur)
			frameNo++
			// Admit the first picture even when opening/decoding took longer
			// than one frame. Otherwise a reader below real time discards every
			// picture forever, so playout never starts its running stall timer.
			if ready && at.Add(frameDur).Before(now) {
				continue
			}
		}
		if !ready {
			ready = true
			if i.logger != nil {
				i.logger.Debug("broadcast decoder ready", "input", plan.id, "programme", plan.programme, "prepareLatency", time.Since(i.openedAt), "sinceOutputStart", time.Since(i.outputOrigin))
			}
		}
		select {
		case i.frames <- frame:
		case <-i.ctx.Done():
			return
		}
		select {
		case <-i.activate:
		case <-i.ctx.Done():
			return
		}
	}
}
func (i *broadcastInput) activateNow() {
	if i != nil {
		i.activateOnce.Do(func() { close(i.activate) })
	}
}

type broadcastPrepared struct {
	input *broadcastInput
	err   error
	plan  broadcastPlan
}
type broadcast struct {
	startupUntil         time.Time
	startupTarget, lead  time.Duration
	bursting, burstReady bool
	waitingProgramme     bool
	introShownAt         time.Time
	introInput           *broadcastInput
	continuation         *broadcastInput
	continuationPlan     broadcastPlan
	continuationFrame    transcode.RawFrame
	continuationUntil    time.Time
	lastPodPlan          broadcastPlan
	lastPodFrame         transcode.RawFrame
	introFallback        bool
	introFade            *broadcastInput
	introFadeFrame       transcode.RawFrame
	introFadeStart       time.Time
	logger               *slog.Logger
	intro                broadcastPlan
	introUntil           time.Time
	dvr                  time.Duration
	dvrCache             *transcode.LiveDVRCache
	dvrLiveWindow        time.Duration
	black                []byte
	viewers              int
	attaching            int
	hadViewer            bool
	startMu              sync.Mutex
	ctx                  context.Context
	cancel               context.CancelFunc
	format               transcode.RawFormat
	planner              broadcastPlanner
	runner               transcode.ContinuousRunner
	origin               time.Time
	lastSeq              int64
	haveSeq              bool
	mu                   sync.Mutex
	renditions           map[string]*broadcastRendition
	lastViewer           time.Time
	providerBacked       bool
	closed               bool
	wg                   sync.WaitGroup
	prepared             chan broadcastPrepared
	current, next        *broadcastInput
	replacing            *broadcastInput
	later                map[string]*broadcastInput
	future               map[string]broadcastPlan
	opening              map[string]bool
	openingAt            map[string]time.Time
	retry                map[string]time.Time
	lastFrame            transcode.RawFrame
	freshAt              time.Time
	fade                 pcmFade
	fallback             *broadcastInput
	momentCard           *broadcastInput
	momentCardPlan       broadcastPlan
	momentCardFrame      []byte
	momentCardPending    transcode.RawFrame
	introPending         transcode.RawFrame
	screenPlan           broadcastPlan
	retryRequests        chan struct{}
	mode                 string
	plannedID            string
	momentInputs         map[string]broadcastMomentInput
	tick                 int64
	// yieldIdle asks the registry to close outputs nobody is watching when
	// this output hits the stream limit (see broadcastRegistry.yieldIdle).
	yieldIdle func(except *broadcast) bool
	// created is when the output was made; a cold provider tune may hold its
	// first tick up to coldWait for the first real picture.
	created  time.Time
	coldWait time.Duration
	// burstNoWait marks a live input: its startup burst only runs over
	// pictures already decoded and ends at the first tick without one.
	burstNoWait  bool
	burstPicture time.Time // wall time of the last fresh picture
	// segment is the published segment duration (the target duration).
	segment       time.Duration
	clockWarned   time.Time
	liveWaitSince time.Time
	// steadyBitrate is a provider output's full-quality bitrate ceiling,
	// shared by every viewer that joins it.
	steadyBitrate int
	// airedProgramme latches at the first programme picture. Before it, a
	// cold programme holds the opening look until coldHoldUntil rather
	// than falling to the screen (whose styled card is the off-air scene).
	airedProgramme bool
	coldHoldUntil  time.Time
	coldHoldFrame  []byte
	holdMode       string
	holdSince      time.Time
	pacer          *reservePacer
	// healthAt is when the frame clock last logged a live health line.
	healthAt   time.Time
	stallSince time.Time
	refillAt   time.Time
	// lastFresh is whether the last published tick carried a new picture.
	lastFresh bool
}

func newBroadcast(ctx context.Context, runner transcode.ContinuousRunner, planner broadcastPlanner, format transcode.RawFormat) (*broadcast, error) {
	if err := validateRawFormat(format); err != nil {
		return nil, err
	}
	if runner == nil || planner == nil {
		return nil, fmt.Errorf("broadcast requires runners and a planner")
	}
	ctx, cancel := context.WithCancel(ctx)
	b := &broadcast{ctx: ctx, cancel: cancel, runner: runner, planner: planner, format: format, origin: time.Now(), black: blackFrame(format, 0).Video, dvr: broadcastDVR, renditions: map[string]*broadcastRendition{}, opening: map[string]bool{}, openingAt: map[string]time.Time{}, retry: map[string]time.Time{}, prepared: make(chan broadcastPrepared, 4), retryRequests: make(chan struct{}, 1), lastViewer: time.Now(), pacer: newReservePacer(format)}
	b.created = b.origin
	b.segment = segmentDuration
	if source, ok := planner.(interface{ segmentDuration() time.Duration }); ok {
		b.segment = source.segmentDuration()
	}
	b.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if source, ok := planner.(interface{ coldWait() time.Duration }); ok {
		b.coldWait = source.coldWait()
		b.burstNoWait = true
	}
	if source, ok := planner.(interface{ bindRetry(func()) }); ok {
		source.bindRetry(b.requestRetry)
	}
	b.later = map[string]*broadcastInput{}
	b.future = map[string]broadcastPlan{}
	if source, ok := planner.(interface{ startupLead() time.Duration }); ok {
		b.startupTarget = source.startupLead()
	}
	if source, ok := planner.(interface{ broadcastLogger() *slog.Logger }); ok {
		b.logger = source.broadcastLogger()
	}
	if lifecycle, ok := planner.(interface{ startPlanner(context.Context) }); ok {
		lifecycle.startPlanner(ctx)
	}
	if planner, ok := planner.(interface {
		introPlan(time.Time) (broadcastPlan, time.Duration)
	}); ok {
		intro, d := planner.introPlan(b.origin)
		if intro.id != "" {
			intro.id = "cold-" + intro.id
		}
		b.intro = intro
		b.introUntil = b.origin.Add(d)
	}
	return b, nil
}

// Decoder shutdown waits for ffmpeg and playback reservations. It must never
// block the frame clock at a scheduled cut. close still joins these workers.
func (b *broadcast) closeInput(input *broadcastInput) {
	if input == nil {
		return
	}
	input.cancel()
	b.wg.Add(1)
	go func() { defer b.wg.Done(); input.close() }()
}

func (b *broadcast) start() {
	if b.startupTarget > 0 {
		b.startupUntil = time.Now().Add(20 * time.Second)
	}
	b.wg.Add(1)
	go func() { defer b.wg.Done(); b.run() }()
}
func (b *broadcast) close() {
	b.startMu.Lock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.startMu.Unlock()
		b.wg.Wait()
		return
	}
	b.closed = true
	b.cancel()
	b.mu.Unlock()
	b.startMu.Unlock()
	b.wg.Wait()
}
func (b *broadcast) hasIdleRenditionLocked() bool {
	for _, r := range b.renditions {
		if r.viewers <= 0 {
			return true
		}
	}
	return false
}

func (b *broadcast) dropIdleRenditions() bool {
	if !b.startMu.TryLock() {
		return false
	}
	defer b.startMu.Unlock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	var idle []*broadcastRendition
	for id, r := range b.renditions {
		if r.viewers <= 0 {
			b.noteRenditionSeqLocked(r)
			delete(b.renditions, id)
			r.cancel()
			idle = append(idle, r)
		}
	}
	b.mu.Unlock()
	for _, r := range idle {
		_ = r.encoder.Close()
	}
	return len(idle) > 0
}

func (b *broadcast) noteRenditionSeqLocked(r *broadcastRendition) {
	if r == nil || r.encoder == nil {
		return
	}
	if latest, ok := r.encoder.Segments().Latest(); ok && (!b.haveSeq || latest.Seq > b.lastSeq) {
		b.lastSeq = latest.Seq
		b.haveSeq = true
	}
}

func (b *broadcast) nextStartSeqLocked() int64 {
	have := b.haveSeq
	maxSeq := b.lastSeq
	for _, r := range b.renditions {
		if latest, ok := r.encoder.Segments().Latest(); ok && (!have || latest.Seq > maxSeq) {
			maxSeq = latest.Seq
			have = true
		}
	}
	if !have {
		return 0
	}
	// Start joining renditions in steady state (>= max startup ladder length 5)
	// so every new segment has full target duration and continues monotonically.
	return max(maxSeq+1, 5)
}

func (b *broadcast) openingHoldBudget() time.Duration {
	return max(5*time.Second, b.segment*3/4)
}

func (b *broadcast) awaitRenditionOrigin(ctx context.Context, id string) {
	b.mu.Lock()
	r := b.renditions[id]
	var done <-chan struct{}
	if r != nil {
		done = r.originDone
	}
	b.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-b.ctx.Done():
	}
}

func (b *broadcast) addRendition(ctx context.Context, id string, decision core.Decision, caps ...core.ClientCaps) (transcode.SegmentIndex, error) {
	r, _, err := b.attachRendition(ctx, id, decision, caps...)
	if err != nil {
		return nil, err
	}
	return r.encoder.Segments(), nil
}

func (b *broadcast) attachRendition(ctx context.Context, id string, decision core.Decision, caps ...core.ClientCaps) (*broadcastRendition, bool, error) {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	var clientCaps core.ClientCaps
	if len(caps) > 0 {
		clientCaps = caps[0]
	}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil, false, core.ErrNotFound
	}
	if r := b.renditions[id]; r != nil {
		wasIdle := r.viewers <= 0
		r.viewers++
		b.viewers++
		b.hadViewer = true
		b.lastViewer = time.Now()
		enc := r.encoder
		b.mu.Unlock()
		if wasIdle {
			if sg, ok := enc.(interface{ SetSlotGroup(string) }); ok {
				sg.SetSlotGroup(clientCaps.MultiviewGroup)
			}
		}
		return r, true, nil
	}
	startSeq := b.nextStartSeqLocked()
	var idle []*broadcastRendition
	for rid, r := range b.renditions {
		if r.viewers <= 0 {
			b.noteRenditionSeqLocked(r)
			delete(b.renditions, rid)
			r.cancel()
			idle = append(idle, r)
		}
	}
	b.mu.Unlock()
	for _, r := range idle {
		_ = r.encoder.Close()
	}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil, false, core.ErrNotFound
	}
	if len(b.renditions) >= 3 {
		b.mu.Unlock()
		return nil, false, fmt.Errorf("channel rendition limit reached: %w", transcode.ErrTooManyTranscodes)
	}
	if next := b.nextStartSeqLocked(); next > startSeq {
		startSeq = next
	}
	b.mu.Unlock()
	lifetime, cancel := context.WithCancel(b.ctx)
	stop := context.AfterFunc(ctx, cancel)
	encoder, err := b.runner.StartEncoder(lifetime, transcode.EncoderRequest{SessionID: id, Source: b.format, Decision: decision, ClientCaps: clientCaps, SegmentDuration: b.segment, DVRWindow: b.dvr, DVRCache: b.dvrCache, DVRLiveWindow: b.dvrLiveWindow, LiveSource: b.burstNoWait, StartSeq: startSeq})
	stop()
	if err != nil {
		cancel()
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, false, err
	}
	if ctx.Err() != nil || b.ctx.Err() != nil {
		cancel()
		encoder.Close()
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, context.Canceled
	}
	r := &broadcastRendition{originDone: make(chan struct{}), height: decision.MaxHeight, id: id, encoder: encoder, queue: newBroadcastFrameQueue((b.format.FPSNum + b.format.FPSDen - 1) / b.format.FPSDen), cancel: cancel, viewers: 1}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		cancel()
		encoder.Close()
		return nil, false, core.ErrNotFound
	}
	b.renditions[id] = r
	b.viewers++
	b.hadViewer = true
	b.lastViewer = time.Now()
	b.wg.Add(2)
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		defer encoder.Close()
		write := encoder.Write
		if shared, ok := encoder.(interface {
			WriteShared(context.Context, transcode.RawFrame) error
		}); ok {
			write = shared.WriteShared
		}
		for {
			frame, ok := r.queue.pop(lifetime)
			if !ok {
				return
			}
			began := time.Now()
			if err := write(lifetime, frame); err != nil {
				b.logger.Warn("broadcast rendition write stopped", "rendition", id, "reason", err)
				b.dropRendition(id, r)
				return
			}
			// A live client allows one segment of lateness: name the stage
			// whenever the encoder itself stops taking pictures.
			if blocked := time.Since(began); blocked >= broadcastStallReport {
				details := ""
				if source, ok := encoder.(interface{ Diagnostics() string }); ok {
					details = source.Diagnostics()
				}
				b.logger.Warn("broadcast encoder stopped accepting pictures", "rendition", id, "blocked", blocked, "schedLate", transcode.SchedulerLate(blocked+time.Second), "encoder", details, "gc", gcSummary())
			}
		}
	}()
	go func() {
		defer b.wg.Done()
		index := encoder.Segments()
		var first transcode.Segment
		var err error
		if segments := index.Since(-1, 1); len(segments) > 0 {
			first = segments[0]
		} else {
			first, err = index.Wait(lifetime, -1)
		}
		if err == nil && first.Seq != startSeq && first.Seq != 0 {
			err = fmt.Errorf("continuous encoder did not expose its first segment")
		}
		b.mu.Lock()
		r.origin = first.Start
		r.originErr = err
		if err == nil {
			if !b.haveSeq || first.Seq > b.lastSeq {
				b.lastSeq = first.Seq
				b.haveSeq = true
			}
		}
		close(r.originDone)
		b.mu.Unlock()
		if err != nil {
			return
		}
		last := first
		for _, count := range []int64{1, 3, 6} {
			for last.Seq-first.Seq < count-1 {
				last, err = index.Wait(lifetime, last.Seq)
				if err != nil {
					return
				}
			}
			b.logger.Debug("broadcast startup media published", "rendition", id, "segments", last.Seq-first.Seq+1,
				"elapsed", time.Since(b.created), "mediaDuration", last.Start.Add(last.Duration).Sub(first.Start),
				"publishedLead", time.Until(last.Start.Add(last.Duration)))
		}
	}()
	return r, false, nil
}
func (b *broadcast) dropRendition(id string, r *broadcastRendition) {
	b.mu.Lock()
	if b.renditions[id] == r {
		b.noteRenditionSeqLocked(r)
		delete(b.renditions, id)
		r.cancel()
		b.lastViewer = time.Now()
	}
	b.mu.Unlock()
}
func (b *broadcast) releaseRendition(id string, attached *broadcastRendition) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.viewers > 0 {
		b.viewers--
	}
	b.lastViewer = time.Now()
	if r := b.renditions[id]; r != nil && (attached == nil || attached == r) {
		r.viewers--
		b.lastViewer = time.Now()
		if r.viewers <= 0 && len(b.renditions) > 1 {
			b.noteRenditionSeqLocked(r)
			delete(b.renditions, id)
			r.cancel()
		}
	}
}
func (b *broadcast) idle(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.viewers == 0 && b.attaching == 0 && now.Sub(b.lastViewer) >= broadcastIdle
}
func (b *broadcast) open(plan broadcastPlan, now time.Time) {
	if b.current != nil && !b.current.stalledNoted && !b.current.lastFrameAt.IsZero() && resumesBroadcastInput(b.current.plan, plan) {
		return
	}
	if plan.id == b.intro.id && (b.introFallback || b.introInput != nil) {
		return
	}
	if b.momentInputs[plan.id].fallback {
		return
	}
	if plan.id == "" || plan.open == nil || b.opening[plan.id] || now.Before(b.retry[plan.id]) {
		return
	}
	b.opening[plan.id] = true
	b.openingAt[plan.id] = time.Now()
	age := time.Duration(0)
	if !plan.start.IsZero() {
		age = now.Sub(plan.start)
	}
	b.logger.Debug("broadcast decoder prepare started", "input", plan.id, "offsetAge", age)
	// The run loop slides origin during a cold start; the preparer reads a copy.
	origin := b.origin
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		began := time.Now()
		d, release, err := plan.open(b.ctx)
		result := broadcastPrepared{plan: plan, err: err}
		defer func() {
			if b.ctx.Err() != nil && result.input != nil {
				result.input.close()
			}
		}()
		if err == nil {
			if d == nil {
				err = fmt.Errorf("decoder opener returned no decoder")
				result.err = err
			} else {
				result.input = newBroadcastInput(b.ctx, plan, d, release, b.format)
				result.input.logger = b.logger
				result.input.openedAt = began
				result.input.outputOrigin = origin
			}
		}
		if err != nil {
			if d != nil {
				d.Close()
			}
			if release != nil {
				release()
			}
		}
		select {
		case b.prepared <- result:
		case <-b.ctx.Done():
			if result.input != nil {
				result.input.close()
			}
		}
	}()
}
func (b *broadcast) accept(now time.Time, current broadcastPlan, next *broadcastPlan) {
	for {
		select {
		case result := <-b.prepared:
			delete(b.opening, result.plan.id)
			delete(b.openingAt, result.plan.id)
			if result.err != nil {
				if result.plan.id == current.id && b.current != nil && !b.current.stalledNoted && !b.current.lastFrameAt.IsZero() && b.burstNoWait && current.programme && current.mediaKey == 0 {
					continue
				}
				b.noteFailure(result.plan, result.err, now)
				if result.plan.id == b.intro.id {
					b.introUntil = now
				}
				continue
			}
			input := result.input
			if input.matchesProgramme(current) {
				input.plan = current
				result.plan = current
			} else if next != nil && input.matchesProgramme(*next) {
				input.plan = *next
				result.plan = *next
			}
			if b.momentInputs[result.plan.id].fallback {
				b.closeInput(input)
				continue
			}
			if result.plan.id == b.continuationPlan.id {
				b.closeInput(b.continuation)
				b.continuation = input
				input.activateNow()
			} else if result.plan.id == b.intro.id {
				if b.introFallback {
					b.closeInput(input)
					continue
				}
				b.closeInput(b.introInput)
				b.introInput = input
				input.started = now
				input.activateNow()
			} else if result.plan.id == current.id {
				if b.current != nil && b.current.stalledNoted {
					b.closeInput(b.replacing)
					b.replacing = input
					input.started = now
					input.activateNow()
				} else if b.current != nil && !b.current.lastFrameAt.IsZero() && b.burstNoWait && current.programme && current.mediaKey == 0 {
					// Primary live input recovered while replacement was opening:
					// keep the running input and discard the replacement.
					b.closeInput(input)
					if pl, ok := b.planner.(interface{ abortReplacement() }); ok {
						pl.abortReplacement()
					}
					continue
				} else {
					b.closeInput(b.replacing)
					b.replacing = nil
					b.closeInput(b.current)
					b.current = input
					input.started = now
					input.activateNow()
					if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
						pl.commitReplacement()
					}
				}
			} else if result.plan.id == b.momentCardPlan.id {
				b.closeInput(b.momentCard)
				b.momentCard = input
				input.activateNow()
				input.started = now
			} else if result.plan.id == b.screenPlan.id {
				b.closeInput(b.fallback)
				b.fallback = input
				input.activateNow()
				input.started = now
			} else if next != nil && result.plan.id == next.id {
				b.closeInput(b.next)
				b.next = input
			} else if _, ok := b.future[result.plan.id]; ok {
				b.closeInput(b.later[result.plan.id])
				b.later[result.plan.id] = input
			} else {
				b.closeInput(input)
				continue
			}
			b.wg.Add(1)
			plan := input.plan
			go func() { defer b.wg.Done(); input.run(plan) }()
		default:
			return
		}
	}
}
func (b *broadcast) noteFailure(p broadcastPlan, err error, now time.Time) {
	details := ""
	if b.current != nil && b.current.plan.id == p.id {
		d := b.current.decoder
		if wrapped, ok := d.(*overlayDecoder); ok {
			d = wrapped.Decoder
		}
		if source, ok := d.(interface{ Diagnostics() string }); ok {
			details = source.Diagnostics()
		}
	}
	b.logger.Debug("broadcast input abandoned", "input", p.id, "reason", err, "context", context.Cause(b.ctx), "decoder", details)
	retry := now.Add(15 * time.Second)
	if p.start.After(now) {
		// A prewarm cache miss is not a failed airing. Keep preparing until
		// the boundary; rendering may still be running in the background.
		retry = now.Add(time.Second)
	} else if p.failed != nil {
		retry = p.failed(err)
	}
	// Channels left in their idle grace still hold stream slots. A viewer who
	// switches channels must not wait out that grace on a limited server.
	if errors.Is(err, core.ErrStreamLimit) && b.yieldIdle != nil && b.yieldIdle(b) {
		if soon := now.Add(time.Second); soon.Before(retry) {
			retry = soon
		}
	}
	b.retry[p.id] = retry
}
func (b *broadcast) run() {
	defer func() {
		b.logger.Debug("broadcast stopped", "reason", context.Cause(b.ctx))
		b.cancel()
		if lifecycle, ok := b.planner.(interface{ closePlanner() }); ok {
			lifecycle.closePlanner()
		}
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()
		b.closeInput(b.current)
		b.closeInput(b.replacing)
		b.closeInput(b.next)
		for _, input := range b.later {
			b.closeInput(input)
		}
		b.closeInput(b.fallback)
		b.closeInput(b.momentCard)
		b.closeInput(b.introInput)
		b.closeInput(b.continuation)
		b.closeInput(b.introFade)
		b.mu.Lock()
		for _, r := range b.renditions {
			r.cancel()
		}
		b.mu.Unlock()
		for {
			select {
			case result := <-b.prepared:
				if result.input != nil {
					result.input.close()
				}
			default:
				return
			}
		}
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-timer.C:
		}
		now := time.Now()
		if b.idle(now) {
			return
		}
		scheduled := b.origin.Add(time.Duration(b.tick) * time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum))
		// A live input's burst spends its provider backlog, the server
		// reserve: it stops at its target lead, not at a published edge
		// that trails the encoder. File inputs allow two encoder segments of
		// headroom, but stop bursting at that bound even if publication lags.
		headroom := b.startupTarget + 2*b.segment
		if b.burstNoWait {
			headroom = b.startupTarget
		}
		b.bursting = !b.startupUntil.IsZero() && now.Before(b.startupUntil) && !b.startupOutputReady(now) && scheduled.Sub(now) < headroom
		if !b.startupUntil.IsZero() && !b.bursting {
			b.lead = max(0, min(headroom, scheduled.Sub(now)))
			b.startupUntil = time.Time{}
			b.logger.Info("broadcast startup burst finished", "lead", b.lead, "elapsed", now.Sub(b.origin))
		}
		// Feed a bounded amount ahead of the encoder. Startup must not turn a
		// healthy fast encoder into a video-degradation event through queue growth.
		// Due ticks still enter the continuous PCM queue: pacing those behind a
		// slow encoder would prevent the queue's picture degradation from helping.
		if b.bursting && scheduled.After(now) && (scheduled.After(now.Add(headroom)) || b.startupQueueFull()) {
			timer.Reset(2 * time.Millisecond)
			continue
		}
		if !b.step(scheduled) {
			wait := 2 * time.Millisecond
			if b.waitingProgramme {
				wait = 20 * time.Millisecond
			}
			timer.Reset(wait)
			continue
		}
		if b.burstNoWait && !b.bursting && now.Sub(b.healthAt) >= liveHealthEvery {
			b.logHealth("periodic", now, scheduled)
		}
		if late := time.Since(scheduled.Add(-b.lead)); !b.bursting && late >= broadcastStallReport && time.Since(b.clockWarned) > 10*time.Second {
			b.clockWarned = time.Now()
			b.logger.Warn("broadcast frame clock late", "late", late, "schedLate", transcode.SchedulerLate(late+time.Second), "tick", b.tick, "gc", gcSummary())
		}
		b.tick++
		if b.growLead() {
			// Five percent faster ticks: the client buffers further ahead,
			// spending reserve the provider input already holds.
			b.lead += time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum) / 20
		}
		next := b.origin.Add(time.Duration(b.tick) * time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum)).Add(-b.lead)
		delay := time.Until(next)
		if b.bursting {
			delay = 0
			if !b.burstReady {
				delay = time.Until(next.Add(-time.Second))
			}
		}
		if delay < 0 {
			delay = 0
		}
		timer.Reset(delay)
	}
}

// podExtensionUntil bounds how long a pod holds for its programme: the
// startup grace normally, the full cold wait for an output's first programme.
func (b *broadcast) podExtensionUntil(now time.Time) time.Time {
	if !b.airedProgramme && !b.coldHoldUntil.IsZero() {
		return b.coldHoldUntil
	}
	return now.Add(broadcastStartup)
}

func (b *broadcast) standbyContinuationPlan() (broadcastPlan, bool) {
	if source, ok := b.planner.(interface{ standbyPlan() (broadcastPlan, bool) }); ok {
		if standby, ok := source.standbyPlan(); ok {
			standby.id = "pod-fill-" + standby.id
			standby.failed = nil
			return standby, true
		}
	}
	return broadcastPlan{}, false
}

func (b *broadcast) step(now time.Time) bool {
	b.waitingProgramme = false
	b.burstReady = false
	fresh := false
	previousPCM := b.lastFrame.PCM
	current, next := b.planner.plans(now)
	if b.plannedID != current.id {
		if current.programme {
			b.coldHoldUntil = now.Add(broadcastColdProgrammeWait)
			if b.airedProgramme {
				b.coldHoldFrame = nil
			}
		}
		if current.programme && b.lastPodPlan.id != "" && b.plannedID != "" {
			b.closeInput(b.continuation)
			b.continuation = nil
			if standby, ok := b.standbyContinuationPlan(); ok {
				b.continuationPlan = standby
			} else {
				b.continuationPlan = b.lastPodPlan
				b.continuationPlan.id = "pod-fill-" + b.lastPodPlan.id
				b.continuationPlan.failed = nil
			}
			b.continuationUntil = b.podExtensionUntil(now)
			b.continuationFrame = b.lastPodFrame
			b.lastPodPlan = broadcastPlan{}
			b.lastPodFrame = transcode.RawFrame{}
		}
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		b.plannedID = current.id
		b.freshAt = time.Time{}
	}
	clear(b.future)
	if planner, ok := b.planner.(interface {
		prewarmPlans(time.Time) []broadcastPlan
	}); ok {
		for _, plan := range planner.prewarmPlans(now) {
			b.future[plan.id] = plan
		}
	}
	if planner, ok := b.planner.(interface{ screen(time.Time) broadcastPlan }); ok {
		b.screenPlan = planner.screen(now)
	}
	if planner, ok := b.planner.(interface{ momentScreenAt(time.Time) broadcastPlan }); ok {
		b.momentCardPlan = planner.momentScreenAt(now)
	}
	introActive := b.intro.id != "" && now.Before(b.introUntil)
	if introActive && !b.introFallback && b.introInput == nil {
		b.open(b.intro, now)
	}

	select {
	case <-b.retryRequests:
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		if b.current != nil {
			b.closeInput(b.current)
			b.current = nil
		}
		if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
			pl.commitReplacement()
		}
		delete(b.retry, current.id)
	default:
	}
	if b.fallback != nil && b.fallback.plan.id != b.screenPlan.id {
		b.closeInput(b.fallback)
		b.fallback = nil
	}
	if b.momentCard != nil && b.momentCard.plan.id != b.momentCardPlan.id {
		b.closeInput(b.momentCard)
		b.momentCard = nil
		b.momentCardFrame = nil
		b.momentCardPending = transcode.RawFrame{}
	}
	if b.current.matchesProgramme(current) {
		b.current.plan = current
	}
	if next != nil && b.next.matchesProgramme(*next) {
		b.next.plan = *next
	}
	b.accept(now, current, next)
	if b.replacing != nil && b.replacing.plan.id != current.id {
		b.closeInput(b.replacing)
		b.replacing = nil
	}
	if b.replacing != nil {
		if len(b.replacing.frames) > 0 && (b.current == nil || len(b.current.frames) == 0) {
			b.closeInput(b.current)
			b.current = b.replacing
			b.replacing = nil
			if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
				pl.commitReplacement()
			}
		} else {
			select {
			case err := <-b.replacing.errs:
				b.noteFailure(current, err, now)
				b.closeInput(b.replacing)
				b.replacing = nil
			default:
				if b.replacing.lastFrameAt.IsZero() && now.Sub(b.replacing.started) >= broadcastStartup {
					b.noteFailure(current, fmt.Errorf("decoder stalled"), now)
					b.closeInput(b.replacing)
					b.replacing = nil
				}
			}
		}
	}
	// Keep one bounded screen input prewarmed while programmes play. A stall
	// then cuts to its first frame once the picture hold expires, without
	// raster/decoder initialization on the frame clock or an intervening black frame.
	if b.fallback == nil {
		b.open(b.screenPlan, now)
	}
	if b.momentCard == nil && (b.intro.id == "" || b.airedProgramme) {
		b.open(b.momentCardPlan, now)
	}
	if b.current != nil && b.current.plan.id != current.id {
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		retained := false
		for id, plan := range b.future {
			if !b.current.lastFrameAt.IsZero() && resumesBroadcastInput(b.current.plan, plan) && (b.current.policy == nil || b.current.policy.programme.Item.Key == plan.mediaKey) {
				b.closeInput(b.later[id])
				if b.next != nil && b.next.plan.id == id {
					b.closeInput(b.next)
					b.next = nil
				}
				b.current.parkedDuration.Add(int64(plan.start.Sub(b.current.plan.end)))
				b.current.plan = plan
				b.current.policy = plan.policy
				b.later[id] = b.current
				b.logger.Debug("broadcast programme parked for pod", "resume", id, "boundary", plan.start)
				retained = true
				break
			}
		}
		if !retained && b.current.plan.interstitial && current.programme && !b.current.lastFrameAt.IsZero() {
			b.closeInput(b.continuation)
			b.continuation = nil
			if standby, ok := b.standbyContinuationPlan(); ok {
				b.continuationPlan = standby
			} else {
				b.continuation = b.current
				b.continuationPlan = b.current.plan
				b.continuationPlan.id = "pod-fill-" + b.current.plan.id
				b.continuationPlan.failed = nil
				retained = true
			}
			b.continuationUntil = b.podExtensionUntil(now)
			b.continuationFrame = b.lastFrame
		}
		if !retained {
			b.closeInput(b.current)
		}
		b.current = nil
		b.freshAt = time.Time{}
	}
	if b.next != nil && b.next.plan.id == current.id {
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		b.current = b.next
		b.next = nil
		b.current.started = now
		b.current.activateNow()
	}
	if input := b.later[current.id]; input != nil {
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		b.closeInput(b.current)
		b.current = input
		delete(b.later, current.id)
		input.started = now
		input.activateNow()
	}
	if next != nil && b.next == nil {
		if input := b.later[next.id]; input != nil {
			b.next = input
			delete(b.later, next.id)
		}
	}
	for id, input := range b.later {
		if _, ok := b.future[id]; !ok {
			b.closeInput(input)
			delete(b.later, id)
		}
	}
	if b.next != nil && (next == nil || b.next.plan.id != next.id) {
		b.closeInput(b.next)
		b.next = nil
	}
	if b.current == nil || (b.current.stalledNoted && b.replacing == nil) {
		b.open(current, now)
	}
	if next != nil && next.start.Sub(now) <= broadcastLead(*next) && b.next == nil {
		b.open(*next, now)
	}
	for id, plan := range b.future {
		if (b.next == nil || b.next.plan.id != id) && b.later[id] == nil && !resumesBroadcastInput(current, plan) {
			b.open(plan, now)
		}
	}
	// Keep publishing the looping title until a programme picture is ready at
	// a segment cut. Waiting here used to stop the already-playing playlist.
	titleOpening := b.intro.element == "tonight" || b.intro.element == "upnext"
	if titleOpening && !b.airedProgramme && current.programme && !now.Before(b.introUntil) {
		boundary := (b.tick*int64(b.format.FPSDen)*int64(time.Second))%int64(b.segment*time.Duration(b.format.FPSNum)) == 0
		if (!b.intro.fill && !boundary) || b.current == nil || len(b.current.frames) == 0 {
			// Pace title extensions at the live clock; only speculative ticks
			// wait, never ticks needed to finish a published segment.
			if now.After(time.Now()) {
				return false
			}
			b.introUntil = now.Add(time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum))
			introActive = true
			// Saved exclusive titles keep following the airing clock. Tune fill
			// retains the prepared picture so it can splice immediately.
			if !b.intro.fill && b.current != nil {
				select {
				case <-b.current.frames:
				default:
				}
			}
		}
	}
	if !now.Before(b.introUntil) && b.introInput != nil {
		b.finishIntro(now)
	}
	if introActive && titleOpening && !b.intro.fill && b.introInput != nil && now.After(time.Now()) {
		if source, ok := b.introInput.decoder.(interface{ startupBurstReady() bool }); ok && !source.startupBurstReady() {
			return false
		}
	}
	// Graphics preparation never owns the clock. A missing first frame uses
	// the plate at this boundary; even the startup burst must advance through
	// a whole pod without waiting for its masters.
	frameDuration := time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum)
	// Non-live interstitials retain a single input decision. Live moments
	// keep their decoder: its plate can become animation at a segment cut.
	if next != nil && !next.start.After(now.Add(frameDuration)) {
		b.latchMomentInput(*next, now)
	}
	if !introActive {
		b.latchMomentInput(current, now)
	}
	// A cold title must not be spent sixteen seconds ahead of the wall clock
	// while its master is still rendering. Published output keeps flowing;
	// only speculative startup lead waits for animation preparation.
	if !b.airedProgramme && current.programme && b.momentCard != nil && now.After(time.Now()) {
		if source, ok := b.momentCard.decoder.(interface{ startupBurstReady() bool }); ok && !source.startupBurstReady() {
			return false
		}
	}
	if current.liveMoment && b.current != nil && now.After(time.Now()) {
		if source, ok := b.current.decoder.(interface{ startupBurstReady() bool }); ok && !source.startupBurstReady() {
			return false
		}
	}
	momentFallback := b.momentInputs[current.id].fallback
	samples := tickSamples(b.format, b.tick)
	frame := transcode.RawFrame{}
	mode := "screen"
	pulledSourceFrame := false
	momentBoundary := !current.liveMoment || b.current == nil || !b.current.lastFrameAt.IsZero() ||
		(b.tick*int64(b.format.FPSDen)*int64(time.Second))%int64(b.segment*time.Duration(b.format.FPSNum)) == 0
	if b.current != nil && momentBoundary && !momentFallback && (!introActive || b.intro.fill) {
		paceSrc, canPace := b.planner.(reservePaceSource)
		usePacer := canPace && b.pacer != nil && !b.bursting && !introActive && current.programme && current.mediaKey == 0 && !b.current.lastFrameAt.IsZero()
		if !usePacer {
			b.pacer.reset(b.current)
			if canPace && b.pacer != nil {
				b.pacer.syncRate(paceSrc, 1.0)
			}
			select {
			case f, ok := <-b.current.frames:
				if ok && validRawFrame(b.format, f) {
					b.burstReady = true
					frame = f
					if b.current.policy != nil {
						frame.PolicyTags = []any{b.current.policy}
					}
					if introActive && b.intro.fill {
						if titleOpening || b.introFallback || (!b.introShownAt.IsZero() && now.Sub(b.introShownAt) >= time.Second) {
							b.finishIntro(now)
							introActive = false
						}
					}
					if introActive {
						frame = transcode.RawFrame{}
						break
					}
					pulledSourceFrame = true
					if source, ok := b.current.decoder.(interface{ Aired(transcode.RawFrame) }); ok {
						source.Aired(frame)
					}
					if b.current.lastFrameAt.IsZero() && current.programme {
						b.logger.Debug("broadcast programme first aired", "input", current.id, "prepareLatency", time.Since(b.current.openedAt), "sinceOutputStart", time.Since(b.created), "mediaTime", now.Sub(b.origin))
						if handoff, ok := b.planner.(interface {
							noteHandoff(core.RatingKey, time.Duration, time.Time)
						}); ok {
							handoff.noteHandoff(current.mediaKey, current.sourceOffset, now)
						}
					}
					if current.programme {
						b.airedProgramme = true
					}
					if current.interstitial && current.element != "offair" {
						b.lastPodPlan = current
						b.lastPodFrame = frame
					}
					b.freshAt = now
					b.current.lastFrameAt = now
					fresh = true
					mode = current.id
				}
			default:
			}
		} else {
			depth, target, paceOK := paceSrc.reserveTarget()
			tempo := b.pacer.desiredTempo(depth, target, paceOK)
			b.pacer.syncRate(paceSrc, tempo)
			pullOne := func() (transcode.RawFrame, bool) {
				select {
				case f, ok := <-b.current.frames:
					if !ok || !validRawFrame(b.format, f) {
						return transcode.RawFrame{}, false
					}
					if b.current.policy != nil {
						f.PolicyTags = []any{b.current.policy}
					}
					if source, ok := b.current.decoder.(interface{ Aired(transcode.RawFrame) }); ok {
						source.Aired(f)
					}
					return f, true
				default:
					return transcode.RawFrame{}, false
				}
			}
			if f, pulledNew, got := b.pacer.next(b.current, samples, tempo, pullOne); got {
				b.burstReady = true
				frame = f
				pulledSourceFrame = pulledNew
				b.airedProgramme = true
				b.freshAt = now
				b.current.lastFrameAt = now
				fresh = true
				mode = current.id
			}
		}
		// A paced provider input releases media against a clock of its own.
		// Whenever that clock lags real playout the decoder runs dry while the
		// reserve sits in the tap: reopen the pace whenever the decoded buffer
		// runs low, so the decoder never starves while the ring has media.
		if b.current != nil && !b.current.lastFrameAt.IsZero() && len(b.current.frames) < b.format.FPSNum/max(1, 2*b.format.FPSDen) && now.Sub(b.refillAt) >= 250*time.Millisecond {
			if source, ok := b.planner.(interface{ refillInput() }); ok {
				b.refillAt = now
				source.refillInput()
			}
		}
		if fresh && b.current != nil && b.current.stalledNoted {
			b.logHealth("resume", now, time.Time{})
			b.stallSince = time.Time{}
			b.current.stalledNoted = false
			delete(b.retry, current.id)
			if b.replacing != nil {
				b.closeInput(b.replacing)
				b.replacing = nil
			}
			if pl, ok := b.planner.(interface{ abortReplacement() }); ok {
				pl.abortReplacement()
			}
		}
		if frame.Video == nil {
			select {
			case err := <-b.current.errs:
				if !b.current.stalledNoted {
					if errors.Is(err, io.EOF) && current.interstitial && !current.end.After(now.Add(broadcastStall)) {
						// A finite clip that runs out within the stall bridge of its
						// rounded slot ended normally: its last picture holds to the
						// boundary rather than latching the live fallback.
						b.retry[current.id] = current.end
					} else {
						b.noteFailure(current, err, now)
						if current.interstitial {
							if b.momentInputs == nil {
								b.momentInputs = map[string]broadcastMomentInput{}
							}
							b.momentInputs[current.id] = broadcastMomentInput{fallback: true, end: current.end}
							momentFallback = true
						}
					}
				}
				b.closeInput(b.current)
				b.current = nil
				if b.replacing != nil {
					b.current = b.replacing
					b.replacing = nil
				}
				if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
					pl.commitReplacement()
				}
			default:
			}
		}
	}
	// A cold provider tune holds the output start, never a published tick,
	// for its first real picture: the viewer starts on the channel rather
	// than on the reconnecting screen. The probe already read those bytes.
	if frame.Video == nil && b.tick == 0 && b.coldWait > 0 && !introActive && time.Since(b.created) < b.coldWait {
		b.origin = time.Now()
		return false
	}
	// Scheduled off-air owns the opening picture just like a scheduled title.
	// Its decoder opens asynchronously: hold tick 0 briefly for that first
	// frame, then fall through to the fallback screen rather than cancelling
	// an active broadcast.
	if frame.Video == nil && b.tick == 0 && !introActive && current.element == offAirSlate && !current.end.IsZero() && time.Since(b.created) < b.openingHoldBudget() {
		return false
	}
	// A live input cannot be read ahead of its provider. Its startup burst
	// ends at the first tick without a decoded picture instead of waiting for
	// one (publication must not pause) or running a screen ahead of the clock.
	if b.burstNoWait && b.bursting && !fresh && now.After(time.Now()) {
		// A backlog decodes faster than real time but not instantly: keep
		// bursting while pictures keep arriving, end it once they pause.
		if time.Since(b.burstPicture) < 150*time.Millisecond {
			return false
		}
		b.startupUntil = time.Now()
		return false
	}
	if fresh {
		b.burstPicture = time.Now()
	}
	startupWait := broadcastStartup
	if !b.airedProgramme && current.programme {
		startupWait = broadcastColdProgrammeWait
	}
	startupExpired := b.current != nil && b.current.lastFrameAt.IsZero() && now.Sub(b.current.started) >= startupWait
	stalled := b.current != nil && !b.current.lastFrameAt.IsZero() && now.Sub(b.current.lastFrameAt) >= broadcastStall
	// An input whose own transport is reconnecting stays open behind the
	// held picture or screen: its media resumes on the same timeline without a reopen.
	if stalled && !startupExpired && b.keepStalled(now.Sub(b.current.lastFrameAt)) {
		stalled = false
	}
	if frame.Video == nil && !introActive && b.current != nil && (startupExpired || stalled) {
		if stalled && !startupExpired && b.burstNoWait && current.programme && current.mediaKey == 0 {
			if !b.current.stalledNoted {
				b.current.stalledNoted = true
				b.stallSince = b.current.lastFrameAt
				b.logHealth("stall", now, time.Time{})
				b.noteFailure(current, fmt.Errorf("decoder stalled"), now)
			}
		} else {
			b.noteFailure(current, fmt.Errorf("decoder stalled"), now)
			b.closeInput(b.current)
			b.current = nil
			if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
				pl.commitReplacement()
			}
		}
	}
	// Ahead-of-clock production may wait for its input. A due tick must keep
	// the live fallback flowing even when resolution has not produced a frame;
	// otherwise a missing source can prevent an opening segment from finishing.
	// A cold decoder with no first picture must not halt the startup cushion
	// after the ident ends: keep encoding the ready live fallback while it warms.
	// An exhausted file's final picture still bridges its rounded slot duration.
	coldWaiting := b.current != nil && b.current.lastFrameAt.IsZero() && !b.current.openedAt.IsZero() && time.Since(b.current.openedAt) >= 250*time.Millisecond
	if b.bursting && now.After(time.Now()) && frame.Video == nil && !introActive && b.current != nil && !coldWaiting && !momentFallback {
		return false
	}
	// A live output well ahead of the wall clock waits briefly for a picture
	// that is merely late (decode jitter) rather than holding a tick, absorbing
	// the wait into b.lead so subsequent ticks never fire faster than real time.
	if fresh || b.current == nil {
		if !b.liveWaitSince.IsZero() {
			waited := time.Since(b.liveWaitSince)
			if absorb := min(waited, max(0, b.lead-liveWaitLead)); absorb > 0 {
				b.lead -= absorb
			}
			b.liveWaitSince = time.Time{}
		}
	} else if frame.Video == nil && b.burstNoWait && !b.bursting && !introActive && b.holdSince.IsZero() && !b.current.lastFrameAt.IsZero() && b.lead > liveWaitLead {
		allow := min(liveWaitMax, b.lead-liveWaitLead)
		if b.liveWaitSince.IsZero() {
			b.liveWaitSince = time.Now()
		}
		waited := time.Since(b.liveWaitSince)
		if waited < allow {
			return false
		}
		if absorb := min(waited, max(0, b.lead-liveWaitLead)); absorb > 0 {
			b.lead -= absorb
		}
		b.liveWaitSince = time.Time{}
	}
	if frame.Video == nil && !introActive && !b.freshAt.IsZero() && (now.Sub(b.freshAt) < b.holdStalled() || current.programme && current.mediaKey != 0) {
		frame = transcode.RawFrame{Video: b.lastFrame.Video, PolicyTags: b.lastFrame.PolicyTags}
		mode = "hold"
	}
	if fresh || !current.programme || !now.Before(b.continuationUntil) {
		b.closeInput(b.continuation)
		b.continuation = nil
		b.continuationPlan = broadcastPlan{}
		b.continuationFrame = transcode.RawFrame{}
	} else if frame.Video == nil && b.continuationPlan.id != "" {
		if b.continuation != nil {
			select {
			case f, ok := <-b.continuation.frames:
				if ok && validRawFrame(b.format, f) {
					b.continuationFrame = f
					frame = f
				} else {
					b.closeInput(b.continuation)
					b.continuation = nil
				}
			default:
			}
		}
		if b.continuation == nil {
			b.open(b.continuationPlan, now)
		}
		if frame.Video == nil {
			frame = transcode.RawFrame{Video: b.continuationFrame.Video}
		}
		mode = "pod-extension"
	}
	if frame.Video == nil && introActive && !b.introFallback && b.introInput != nil {
		boundary := (b.tick*int64(b.format.FPSDen)*int64(time.Second))%int64(b.segment*time.Duration(b.format.FPSNum)) == 0
		if b.introPending.Video != nil {
			if boundary {
				frame = b.introPending
				b.introPending = transcode.RawFrame{}
			}
		} else {
			select {
			case f, ok := <-b.introInput.frames:
				if ok && validRawFrame(b.format, f) {
					if f.GraphicsTransition && !boundary {
						b.introPending = f
					} else {
						frame = f
					}
				}
			default:
			}
		}
		if frame.Video == nil && b.tick > 0 {
			frame = transcode.RawFrame{Video: b.lastFrame.Video}
		}
		if frame.Video != nil {
			mode = "intro"
			if b.introShownAt.IsZero() {
				b.introShownAt = now
			}
		}
	}

	// A cold tune-in never reaches the screen before its first programme:
	// the styled screen card is the look's off-air scene. Hold the opening
	// look (the live ident plate, or the last opening picture) until the
	// programme airs or the cold bound expires. A scheduled off-air
	// element is not a programme, so it still airs as itself. Providers
	// without an opening title use their prewarmed signal screen instead.
	if frame.Video == nil && !introActive && current.programme && (b.momentCardPlan.id != "" || b.coldHoldFrame != nil) && now.Before(b.coldHoldUntil) {
		if b.momentCard != nil {
			boundary := (b.tick*int64(b.format.FPSDen)*int64(time.Second))%int64(b.segment*time.Duration(b.format.FPSNum)) == 0
			if b.momentCardPending.Video != nil {
				if boundary {
					frame = b.momentCardPending
					b.momentCardPending = transcode.RawFrame{}
					b.momentCardFrame = frame.Video
				}
			} else {
				select {
				case f, ok := <-b.momentCard.frames:
					if ok && validRawFrame(b.format, f) {
						if f.GraphicsTransition && !boundary {
							b.momentCardPending = f
						} else {
							frame = f
							b.momentCardFrame = f.Video
						}
					}
				default:
				}
			}
		}
		if frame.Video == nil && b.coldHoldFrame != nil {
			frame = transcode.RawFrame{Video: b.coldHoldFrame}
		}
		if frame.Video == nil && b.momentCardFrame != nil {
			frame = transcode.RawFrame{Video: b.momentCardFrame}
		}
		if frame.Video == nil && b.tick == 0 && time.Since(b.created) < b.openingHoldBudget() {
			// Wait for the prepared opening title while inside the bounded
			// opening hold; fall through to the signal screen if it never arrives
			// rather than cancelling the broadcast out from under active viewers.
			return false
		}
		if frame.Video != nil {
			mode = "cold-hold"
			b.burstReady = true
		}
	}
	if (momentFallback || (current.liveMoment && frame.Video == nil)) && !introActive && b.momentCardPlan.id != "" {
		// A cold tune may land inside a missing moment. Wait for its own
		// prewarmed plate before the first picture instead of briefly airing
		// a faster generic source-error screen.
		frame = transcode.RawFrame{Video: b.momentCardFrame}
		if b.momentCard != nil {
			select {
			case f, ok := <-b.momentCard.frames:
				if ok && validRawFrame(b.format, f) {
					frame = f
					b.momentCardFrame = f.Video
				}
			default:
			}
		}
		if frame.Video == nil {
			if b.tick == 0 && time.Since(b.created) < b.openingHoldBudget() {
				return false
			}
			frame.Video = b.black
		}
		b.burstReady = true
	}
	if frame.Video == nil {
		// Give an already cached welcome a bounded chance to decode its first
		// picture. If it misses the hold window, fall through to the signal
		// screen rather than cancelling the broadcast.
		if b.tick == 0 && introActive && !b.introFallback && time.Since(b.created) < b.openingHoldBudget() {
			return false
		}
		if b.fallback == nil {
			b.open(b.screenPlan, now)
		} else {
			select {
			case f, ok := <-b.fallback.frames:
				if ok && validRawFrame(b.format, f) {
					frame = f
					if introActive {
						b.introFallback = true
						b.closeInput(b.introInput)
						b.introInput = nil
					}
				}
			default:
			}
			select {
			case err := <-b.fallback.errs:
				b.noteFailure(b.screenPlan, err, now)
				b.closeInput(b.fallback)
				b.fallback = nil
			default:
			}
		}
		if b.bursting && now.After(time.Now()) && frame.Video == nil {
			return false
		}
		if frame.Video == nil {
			if b.tick == 0 && time.Since(b.origin) < time.Second {
				return false
			}
			frame = transcode.RawFrame{Video: b.lastFrame.Video, PolicyTags: b.lastFrame.PolicyTags}
			if frame.Video == nil {
				frame = transcode.RawFrame{Video: b.black}
			}
		}
	}
	if momentFallback && !introActive {
		mode = "fallback/" + current.id
	}
	isHoldMode := mode == "hold" || mode == "pod-extension" || mode == "cold-hold" || (mode == "screen" && current.programme)
	if isHoldMode {
		if b.holdSince.IsZero() {
			b.holdSince = now
			b.holdMode = mode
		}
		// Keep WSOLA lookahead intact while holding the same live input so
		// zero buffered frames are discarded across a hold; reset only when
		// leaving the held picture (for example, to screen) or when current is nil.
		if mode != "hold" || b.current == nil {
			b.pacer.reset(b.current)
		}
		// A hold never schedules frames to be dropped afterwards: dropping
		// several decoded frames per output tick to "rejoin" played as a
		// visible fast-forward with broken audio. The channel simply resumes
		// from its next frame, a little further behind the provider.
	} else if !b.holdSince.IsZero() {
		if dur := now.Sub(b.holdSince); dur > 0 {
			if holder, ok := b.planner.(interface{ noteHold(string, time.Duration) }); ok {
				holder.noteHold(b.holdMode, dur)
			}
		}
		b.holdSince = time.Time{}
		b.holdMode = ""
	}
	// PCM follows the output tick, including fractional frame rates. Never let a
	// malformed decoder chunk shift every subsequent audio timestamp.
	pcm := make([]byte, samples*b.format.Channels*2)
	copy(pcm, frame.PCM)
	frame.PCM = pcm
	cut := mode != b.mode
	if cut {
		element := current.element
		if mode == "pod-extension" {
			element = b.continuationPlan.element
		} else if mode == "intro" {
			element = b.intro.element
			if element == "" {
				element = "ident"
			}
		} else if mode == "screen" {
			element = b.screenPlan.element
			if element == "" {
				element = "screen"
			}
		} else if mode == "cold-hold" {
			element = "ident"
		} else if mode == "hold" {
			element = "hold"
		} else if element == "" && current.programme {
			element = "programme"
		}
		transition := "cut"
		if b.introFade != nil {
			transition = "crossfade"
		}
		b.logger.Debug("broadcast output switched", "element", element, "fallback", momentFallback, "transition", transition, "from", b.mode, "input", mode, "tick", b.tick, "scheduledAt", now, "clockLag", time.Since(now))
		if b.introFade == nil {
			b.fade.start(previousPCM, b.format)
		}
		b.mode = mode
	}
	b.fade.apply(frame.PCM, b.format.Channels)
	// Next transfers an exclusively owned video buffer. Composite a fresh frame
	// once in place, then publish it immutably to all renditions. A stalled input
	// or stretched cadence tick reuses that completed picture without re-blending.
	if pulledSourceFrame && b.current != nil && b.current.overlays != nil {
		b.current.overlays.blend(frame.Video, b.format, now, current.start, current.end)
	}
	frame.PolicyTags = mergeBroadcastTags(frame.PolicyTags, []any{current.policy})
	b.blendIntro(now, &frame, fresh)
	// Start rendering the first screen immediately while resolution is pending,
	// while a quick decoder gets its first picture. If that cold preparation
	// takes longer, the ready live screen must fill the playable cushion too;
	// otherwise the ident can leave an already-playing client at a bare edge.
	b.burstReady = b.burstReady || (introActive && (!b.intro.fill || titleOpening)) || (mode == "screen" && frame.Video != nil && time.Since(b.origin) >= 250*time.Millisecond)
	frame.OutputTime = now
	if !b.airedProgramme && mode != "screen" && frame.Video != nil {
		b.coldHoldFrame = frame.Video
	}
	b.lastFrame = frame
	cycle := tickCycle(b.format)
	b.mu.Lock()
	for id, r := range b.renditions {
		if !r.started {
			// A new encoder counts its own ticks from zero and expects tick k
			// to carry tickSamples(k) of PCM. At 30000/1001 or 60000/1001 that
			// size varies within a cycle, so a rendition joining a running
			// output starts on a tick in phase with tick zero.
			if b.tick%cycle != 0 {
				continue
			}
			r.started = true
		}
		slow := false
		// Priming speed is not sustainable throughput. Startup already bounds
		// speculative queue depth; due ticks still degrade at real backlog.
		if encoder, ok := r.encoder.(interface{ RealtimeSpeed() float64 }); ok && !b.bursting {
			speed := encoder.RealtimeSpeed()
			slow = speed > 0 && speed < 0.98
		}
		// A provider output well ahead of the wall clock can let a stalled
		// encoder fall behind for most of that lead before its client runs
		// dry: degrading pictures for a short hiccup is the visible choice.
		if b.burstNoWait {
			r.queue.setTolerance(int(max(0, b.lead-2*time.Second) * time.Duration(b.format.FPSNum) / time.Duration(b.format.FPSDen) / time.Second))
		}
		changed, repeating, pending := r.queue.push(frame, cut, slow)
		if changed {
			b.logger.Info("broadcast encoder video cadence changed", "rendition", id, "repeating", repeating, "pendingTicks", pending, "tick", b.tick)
		}
		if b.tick%300 == 0 || (b.bursting && b.tick%30 == 0) {
			progress := ""
			if source, ok := r.encoder.(interface{ Diagnostics() string }); ok {
				progress = source.Diagnostics()
			}
			b.logger.Debug("broadcast encoder progress", "rendition", id, "inputTick", b.tick, "pendingTicks", pending, "repeating", repeating, "encoder", progress)
		}
	}
	b.mu.Unlock()
	b.lastFresh = fresh
	return true
}

func newBroadcastInput(parent context.Context, plan broadcastPlan, d transcode.Decoder, release func(), format transcode.RawFormat) *broadcastInput {
	ctx, cancel := context.WithCancel(parent)
	capacity := 8
	if plan.programme {
		capacity = max(capacity, 3*format.FPSNum/format.FPSDen)
	}
	input := &broadcastInput{ctx: ctx, cancel: cancel, decoder: d, release: release, plan: plan, frames: make(chan transcode.RawFrame, capacity), errs: make(chan error, 1), activate: make(chan struct{})}
	if decoder, ok := d.(*overlayDecoder); ok {
		input.policy = decoder.policy
		input.overlays = decoder.overlays
		input.wallStart = decoder.wallStart
		input.fpsNum = decoder.format.FPSNum
		input.fpsDen = decoder.format.FPSDen
	}
	return input
}

func (b *broadcast) holdStalled() time.Duration {
	if source, ok := b.planner.(interface{ holdStalled() time.Duration }); ok {
		if d := source.holdStalled(); d > 0 {
			return d
		}
	}
	return broadcastStall
}

func (b *broadcast) keepStalled(stalledFor time.Duration) bool {
	source, ok := b.planner.(interface{ keepStalled(time.Duration) bool })
	return ok && source.keepStalled(stalledFor)
}

func (b *broadcast) requestRetry() {
	select {
	case b.retryRequests <- struct{}{}:
	default:
	}
}

func (b *broadcast) latchMomentInput(plan broadcastPlan, now time.Time) {
	if !plan.interstitial || plan.liveMoment {
		return
	}
	if _, decided := b.momentInputs[plan.id]; decided {
		return
	}
	input := b.current
	if input == nil || input.plan.id != plan.id {
		input = b.next
	}
	if input == nil || input.plan.id != plan.id {
		input = b.later[plan.id]
	}
	ready := input != nil && len(input.frames) > 0 && !plan.fallback
	if b.momentInputs == nil {
		b.momentInputs = map[string]broadcastMomentInput{}
	}
	b.momentInputs[plan.id] = broadcastMomentInput{fallback: !ready, end: plan.end}
	for id, decision := range b.momentInputs {
		if decision.end.Before(now) {
			delete(b.momentInputs, id)
		}
	}
	if !ready {
		b.closeInput(input)
		b.logger.Debug("broadcast moment live fallback selected", "input", plan.id, "element", plan.element, "boundary", plan.start, "decisionAt", now)
	}
}

func (b *broadcast) startupQueueFull() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.renditions {
		r.queue.mu.Lock()
		pending := len(r.queue.frames) - r.queue.head
		r.queue.mu.Unlock()
		fps := max(1, b.format.FPSNum/b.format.FPSDen)
		limit := max(1, fps/2)
		// A startup speed sample includes encoder priming and is not a
		// sustainable throughput measurement. Pace the burst before queue
		// pressure can reduce pictures; hosts without burst margin simply
		// retain the smaller lead at the bounded startup deadline.
		if pending >= limit {
			return true
		}
	}
	return false
}

// The startup cushion is measured at the published edge, not at the producer
// queue. Encoder priming and queued raw ticks are not playable client media.
func (b *broadcast) startupOutputReady(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.renditions) == 0 {
		return false
	}
	for _, r := range b.renditions {
		last, ok := r.encoder.Segments().Latest()
		if !ok || last.Start.Add(last.Duration).Before(now.Add(b.startupTarget)) {
			return false
		}
	}
	return true
}

// Only consecutive slices of the same media can share a decoder. Repeated
// episodes beginning at offset zero still receive a fresh input.
func resumesBroadcastInput(previous, next broadcastPlan) bool {
	return previous.programme && next.programme && previous.mediaKey != 0 && previous.mediaKey == next.mediaKey && next.sourceOffset > 0 && !next.start.Before(previous.end) && next.sourceOffset == previous.sourceOffset+previous.end.Sub(previous.start)
}

func broadcastLead(p broadcastPlan) time.Duration {
	if p.programme {
		return programmePrewarm
	}
	return broadcastPrewarm
}

// A prepared stand-in already owns this slot; a guide update must not reopen it.
func (in *broadcastInput) matchesProgramme(plan broadcastPlan) bool {
	return in != nil && in.policy != nil && plan.programme && in.plan.start.Equal(plan.start) && in.plan.end.Equal(plan.end) && in.policy.programme.Item.Key == plan.mediaKey && in.policy.programme.sourceOffset == plan.sourceOffset
}
