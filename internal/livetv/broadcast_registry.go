package livetv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A registry is node-local. Personal channels include viewerID in their key;
// ordinary channels use zero, so all viewers share the same input clock.
type broadcastKey struct {
	channelID  string
	viewerID   int64
	recoveryID string
}
type broadcastRegistry struct {
	mu             sync.Mutex
	outputs        map[broadcastKey]*broadcast
	retiring       map[*broadcast]broadcastKey
	closed         bool
	yielding       atomic.Int32
	onAcquire      func()
	reclaimViewers func(string) bool
}
type broadcastLease struct {
	mu                sync.Mutex
	closed            bool
	height            int
	audioEffects      core.AudioEffects // fixed across rendition fallback
	registry          *broadcastRegistry
	broadcast         *broadcast
	rendition         string
	once              sync.Once
	attached          *broadcastRendition
	joined            bool
	reusedRendition   bool
	discardWhenUnused bool
	limit             int   // the viewer's bitrate limit on a shared picture; 0 for none
	from              int64 // first segment within it, once fromSet
	fromSet           bool
	startBefore       int64 // media before this existed when the limit was set
}

func (r *broadcastRegistry) hasActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.outputs) > 0
}

func (r *broadcastRegistry) hasViewers(channelID string) bool {
	if channelID == "" {
		return false
	}
	r.mu.Lock()
	var matches []*broadcast
	for key, b := range r.outputs {
		if key.channelID == channelID && b != nil {
			matches = append(matches, b)
		}
	}
	r.mu.Unlock()
	for _, b := range matches {
		b.mu.Lock()
		active := !b.closed && b.viewers > 0
		b.mu.Unlock()
		if active {
			return true
		}
	}
	return false
}

func (r *broadcastRegistry) watchedChannelIDs() map[string]bool {
	r.mu.Lock()
	type entry struct {
		channelID string
		b         *broadcast
	}
	entries := make([]entry, 0, len(r.outputs))
	for key, b := range r.outputs {
		if key.channelID != "" && b != nil {
			entries = append(entries, entry{channelID: key.channelID, b: b})
		}
	}
	r.mu.Unlock()
	out := map[string]bool{}
	for _, ent := range entries {
		ent.b.mu.Lock()
		active := !ent.b.closed && ent.b.viewers > 0
		ent.b.mu.Unlock()
		if active {
			out[ent.channelID] = true
		}
	}
	return out
}

func (r *broadcastRegistry) acquire(ctx context.Context, key broadcastKey, id string, decision core.Decision, create func() (*broadcast, error), caps ...core.ClientCaps) (*broadcastLease, error) {
	lease, err := r.acquireOutput(ctx, key, id, decision, create, caps...)
	if errors.Is(err, errBroadcastRetired) && ctx.Err() == nil {
		lease, err = r.acquireOutput(ctx, key, id, decision, create, caps...)
	}
	if errors.Is(err, errBroadcastRetired) {
		err = core.ErrNotFound
	}
	return lease, err
}

var errBroadcastRetired = errors.New("broadcast retired during attachment")

func (r *broadcastRegistry) acquireOutput(ctx context.Context, key broadcastKey, id string, decision core.Decision, create func() (*broadcast, error), caps ...core.ClientCaps) (*broadcastLease, error) {
	// Provider admission and stream-limit handling yield idle outputs only
	// when capacity is needed. A new rendition alone must not evict warm TV.
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, core.ErrNotFound
	}
	if r.outputs == nil {
		r.outputs = map[broadcastKey]*broadcast{}
	}
	b := r.outputs[key]
	if b != nil {
		b.mu.Lock()
		closed := b.closed || (b.ctx != nil && b.ctx.Err() != nil)
		b.mu.Unlock()
		if closed {
			delete(r.outputs, key)
			b = nil
		}
	}
	running := b != nil
	onAcquire := r.onAcquire
	if b == nil {
		var err error
		b, err = create()
		if err != nil {
			r.mu.Unlock()
			return nil, err
		}
		b.yieldIdle = r.yieldIdle
		r.outputs[key] = b
		b.start()
	}
	b.mu.Lock()
	b.attaching++
	b.mu.Unlock()
	r.mu.Unlock()
	if onAcquire != nil {
		onAcquire()
	}
	rendition, reused, err := b.attachRendition(ctx, id, decision, caps...)
	if errors.Is(err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil {
		reclaimed := r.reclaimViewers != nil && r.reclaimViewers("")
		if r.yieldIdleForCapacity(ctx, b) || reclaimed {
			rendition, reused, err = b.attachRendition(ctx, id, decision, caps...)
		}
		if errors.Is(err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil && len(caps) > 0 {
			rendition, err = b.attachReduced(ctx, decision, caps[0], err)
		}
	}
	b.mu.Lock()
	if b.attaching > 0 {
		b.attaching--
	}
	b.mu.Unlock()
	if err != nil {
		if !running || b.providerBacked {
			r.discardCold(b)
		}
		if running && errors.Is(err, core.ErrNotFound) {
			return nil, errBroadcastRetired
		}
		return nil, err
	}
	b.logger.Debug("broadcast viewer attached", "running", running, "rendition", rendition.id, "requested", id)
	lease := &broadcastLease{
		registry: r, broadcast: b, rendition: rendition.id, height: decision.MaxHeight, audioEffects: decision.AppliedAudioEffects(),
		attached: rendition, joined: running, reusedRendition: reused, discardWhenUnused: key.recoveryID != "",
	}
	if b.shared() && len(caps) > 0 {
		lease.height, lease.limit = rendition.own.height, caps[0].MaxBitrateKbps
	}
	lease.startBefore = nextSegment(rendition)
	lease.fromSet = lease.limit <= 0 || lease.limit >= rendition.own.kbps
	return lease, nil
}

// awaitLimit waits until a shared picture has media within the viewer's bitrate
// limit, so they are never started on what it was before.
func (l *broadcastLease) awaitLimit(ctx context.Context) error {
	for {
		// Looked up first: a segment that arrives during the check ends the wait.
		index := l.attached.encoder.Segments()
		after := int64(-1)
		if latest, ok := index.Latest(); ok {
			after = latest.Seq
		}
		_, ready, change, err := l.firstAllowed()
		if ready || err != nil {
			return err
		}
		// Whichever comes first: the change, or the next segment.
		wait, cancel := context.WithCancel(ctx)
		if change != nil {
			go func() {
				select {
				case <-change.done:
					cancel()
				case <-wait.Done():
				}
			}()
		}
		_, err = index.Wait(wait, after)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && change == nil {
			return err
		}
	}
}

// firstAllowed is the first segment within the viewer's bitrate limit. A lowered
// encoder's media is, from its first segment. Before that, so is whatever turned
// out that small: an encoder's bitrate is a ceiling, and most media is under it.
func (l *broadcastLease) firstAllowed() (from int64, ready bool, change *stepChange, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fromSet {
		return l.from, true, nil, nil
	}
	b, r := l.broadcast, l.attached
	b.mu.Lock()
	change = r.change
	refused := change == nil && l.limit > 0 && r.now.kbps > l.limit
	gone := b.closed || b.renditions[r.id] != r
	b.mu.Unlock()
	if gone {
		return 0, false, nil, errBroadcastRetired // it ended for another reason; join again
	}
	allowed := l.allowanceLocked()
	segments := r.encoder.Segments().Window(time.Time{}, deliveryEnd)
	found := -1
	for i := len(segments) - 1; i >= 0; i-- {
		if !allowed(segments[i]) {
			break
		}
		found = i
	}
	if found < 0 {
		if len(segments) > 0 && refused {
			return 0, false, nil, fmt.Errorf("channel bitrate could not be lowered: %w", transcode.ErrTooManyTranscodes)
		}
		return 0, false, change, nil
	}
	l.from, l.fromSet = segments[found].Seq, true
	return l.from, true, nil, nil
}

// startExcess is how far above a viewer's limit the media they start on may be.
// It is there at once, and on a line that only just carries the limit it takes no
// longer to fetch than the lowered media takes to be made.
const startExcess = 2

func nextSegment(r *broadcastRendition) int64 {
	if latest, ok := r.encoder.Segments().Latest(); ok {
		return latest.Seq + 1
	}
	return 0
}

// allowanceLocked reports which segments the viewer may be sent. Until a lowered
// encoder's own media arrives, that is what measures within their limit, and what
// was already there and is not far above it.
func (l *broadcastLease) allowanceLocked() func(transcode.Segment) bool {
	b, r := l.broadcast, l.attached
	if r == nil || l.limit <= 0 || !b.shared() {
		return func(transcode.Segment) bool { return true }
	}
	b.mu.Lock()
	limit, own, now, seq, startBefore := l.limit, r.own.kbps, r.now.kbps, r.stepSeq, l.startBefore
	b.mu.Unlock()
	return func(segment transcode.Segment) bool {
		if own <= limit || now <= limit && segment.Seq >= seq {
			return true
		}
		most := limit
		if segment.Seq < startBefore {
			most *= startExcess
		}
		return segment.Bytes > 0 && segment.Duration > 0 && float64(segment.Bytes)*8/1000 <= float64(most)*segment.Duration.Seconds()
	}
}

// keyOf is the key a running output is registered under.
func (r *broadcastRegistry) keyOf(b *broadcast) (broadcastKey, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, output := range r.outputs {
		if output == b {
			return key, true
		}
	}
	return broadcastKey{}, false
}

func (l *broadcastLease) output() (transcode.SegmentIndex, error) {
	return l.renditionOutput(true)
}

func (l *broadcastLease) renditionOutput(allowFallback bool) (transcode.SegmentIndex, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, core.ErrNotFound
	}
	b := l.broadcast
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ctx != nil && b.ctx.Err() != nil {
		return nil, core.ErrNotFound
	}
	if r := b.renditions[l.rendition]; r != nil && (l.attached == nil || l.attached == r) {
		return r.encoder.Segments(), nil
	}
	if !allowFallback {
		return nil, core.ErrNotAvailable
	}
	var fallback *broadcastRendition
	for _, r := range b.renditions {
		if r.audioEffects != l.audioEffects || (l.height > 0 && r.height > l.height) {
			continue
		}
		if b.shared() {
			// Only the same size, within the limit. Anything else joins again.
			if h, _ := r.headingLocked(); r.height != l.height || l.limit > 0 && h.kbps > l.limit || r.change != nil && r.now.kbps > h.kbps {
				continue
			}
		}
		if fallback == nil || r.height < fallback.height || r.height == fallback.height && r.kbps > fallback.kbps {
			fallback = r
		}
	}
	if fallback == nil {
		return nil, core.ErrNotAvailable
	}
	b.watchLocked(fallback, l.limit)
	l.rendition = fallback.id
	l.attached = fallback
	l.startBefore = 0
	return fallback.encoder.Segments(), nil
}
func (l *broadcastLease) close() {
	if l != nil {
		l.once.Do(func() {
			l.mu.Lock()
			l.closed = true
			l.broadcast.releaseRendition(l.rendition, l.attached, l.limit)
			l.mu.Unlock()
			if l.registry != nil && (l.broadcast.providerBacked || l.discardWhenUnused) {
				l.registry.discardCold(l.broadcast)
			}
		})
	}
}
func (r *broadcastRegistry) close() {
	r.mu.Lock()
	r.closed = true
	outputs := r.outputs
	r.outputs = nil
	r.mu.Unlock()
	for _, b := range outputs {
		b.close()
	}
}
func (r *broadcastRegistry) expire(now time.Time) {
	r.mu.Lock()
	var idle []*broadcast
	for key, b := range r.outputs {
		if b.idle(now) {
			delete(r.outputs, key)
			idle = append(idle, b)
		}
	}
	r.mu.Unlock()
	for _, b := range idle {
		b.close()
	}
}

func (r *broadcastRegistry) invalidate(channelID string, all bool) {
	r.mu.Lock()
	var stale []*broadcast
	for key, b := range r.outputs {
		if all || key.channelID == channelID {
			delete(r.outputs, key)
			stale = append(stale, b)
		}
	}
	r.mu.Unlock()
	for _, b := range stale {
		b.close()
	}
}

// timelineOrigin is the timestamp of the first finished segment, retained for
// the rendition's lifetime even after that segment leaves the DVR window.
// Seq*Duration cannot recover this with variable opening GOPs.
func (l *broadcastLease) timelineOrigin(ctx context.Context) (time.Time, error) {
	l.mu.Lock()
	id := l.rendition
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return time.Time{}, core.ErrNotFound
	}
	b := l.broadcast
	b.mu.Lock()
	r := b.renditions[id]
	if r == nil {
		b.mu.Unlock()
		return time.Time{}, core.ErrNotAvailable
	}
	done := r.originDone
	b.mu.Unlock()
	if done == nil {
		return time.Time{}, core.ErrNotAvailable
	}
	select {
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	case <-done:
	}
	b.mu.Lock()
	origin, err := r.origin, r.originErr
	b.mu.Unlock()
	return origin, err
}

// yieldIdle closes every output nobody is watching except the caller, so the
// stream slots they hold during their idle grace go to a channel someone is
// tuning. It reports whether slots are being freed, including closes still in
// flight from an earlier call, so the caller retries soon rather than in 15 s.
func (r *broadcastRegistry) yieldIdle(except *broadcast) bool {
	now := time.Now()
	r.mu.Lock()
	var idle []*broadcast
	for key, b := range r.outputs {
		b.mu.Lock()
		// Claim the idle output under the same lock used to attach viewers.
		if b != except && b.viewers == 0 && b.attaching == 0 && b.hadViewer && !b.closed && now.Sub(b.created) >= 2*time.Second {
			b.closed = true
			b.cancel()
			delete(r.outputs, key)
			if r.retiring == nil {
				r.retiring = map[*broadcast]broadcastKey{}
			}
			r.retiring[b] = key
			idle = append(idle, b)
		}
		b.mu.Unlock()
	}
	r.mu.Unlock()
	for _, b := range idle {
		r.yielding.Add(1)
		b.logger.Debug("broadcast yielded its stream to a tuned channel")
		// close waits for the output's goroutines; never block the caller's
		// frame clock on it.
		go func() {
			defer r.yielding.Add(-1)
			b.close()
			r.mu.Lock()
			delete(r.retiring, b)
			r.mu.Unlock()
		}()
	}
	return len(idle) > 0 || r.yielding.Load() > 0
}

// yieldIdleForCapacity synchronously reclaims idle broadcasts (ignoring the
// 2 s warmup floor) and idle renditions on active broadcasts so their
// transcode slots are freed immediately before retrying a capacity-limited tune.
func (r *broadcastRegistry) yieldIdleForCapacity(ctx context.Context, except *broadcast) bool {
	r.mu.Lock()
	var idle []*broadcast
	var active []*broadcast
	for key, b := range r.outputs {
		if b == except {
			continue
		}
		b.mu.Lock()
		if b.viewers == 0 && b.attaching == 0 && b.hadViewer && !b.closed {
			b.closed = true
			b.cancel()
			delete(r.outputs, key)
			idle = append(idle, b)
		} else if !b.closed && b.attaching == 0 && b.hasIdleRenditionLocked() {
			active = append(active, b)
		}
		b.mu.Unlock()
	}
	if len(idle) > 0 {
		r.yielding.Add(int32(len(idle)))
	}
	r.mu.Unlock()
	reclaimed := len(idle) > 0
	for _, b := range idle {
		b.logger.Debug("broadcast synchronously yielded its encoder slot for capacity")
		b.wg.Wait()
		r.yielding.Add(-1)
	}
	for _, b := range active {
		if b.dropIdleRenditions() {
			reclaimed = true
		}
	}
	if reclaimed {
		return true
	}
	if r.yielding.Load() <= 0 {
		return false
	}
	deadline := time.NewTimer(2 * time.Second)
	tick := time.NewTicker(25 * time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	for r.yielding.Load() > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return true
		case <-tick.C:
		}
	}
	return true
}

// A failed cold tune keeps no grace-period encoder running for an absent viewer.
func (r *broadcastRegistry) discardCold(b *broadcast) {
	r.mu.Lock()
	// An encoder start holds startMu and may wait for a graphics card. Someone
	// is attaching then, and every other channel needs r.mu meanwhile. If they
	// fail too, the idle check ends the channel.
	if !b.startMu.TryLock() {
		r.mu.Unlock()
		return
	}
	b.mu.Lock()
	unused := b.viewers == 0 && b.attaching == 0
	if unused {
		b.closed = true
		b.cancel()
	}
	b.mu.Unlock()
	if unused {
		for key, output := range r.outputs {
			if output == b {
				delete(r.outputs, key)
			}
		}
	}
	b.startMu.Unlock()
	r.mu.Unlock()
	if unused {
		b.wg.Wait()
	}
}
