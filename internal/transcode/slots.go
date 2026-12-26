package transcode

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SlotPriority separates interactive viewing from remote offload and cancellable render jobs.
type SlotPriority uint8

const (
	SlotViewer SlotPriority = iota
	SlotRemote
	SlotBackground
	// SlotLivePrep is a single reserved lane for imminent channel masters.
	// It cannot be preempted by a viewer or consume the viewer encoder budget.
	SlotLivePrep
	// An unclaimed adjacent rendition gives way to a viewer, but retains
	// its capacity charge until its process has drained.
	slotAdjacentRung
)

type transcodeSlot struct {
	priority       SlotPriority
	cancel         context.CancelFunc
	onPreempt      func()
	released       bool
	multiviewGroup string
}

// maxMultiviewGroupEncoders bounds concurrent encoders within a single
// multiview group (4 active tiles plus up to 4 concurrent handovers/replans).
const maxMultiviewGroupEncoders = 8

// OnSlotChange registers an optional lightweight callback invoked (outside m.mu)
// when local or remote encoding slot usage changes.
func (m *Manager) OnSlotChange(fn func()) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	m.onSlotChange = append(m.onSlotChange, fn)
	m.mu.Unlock()
}

func (m *Manager) dispatchSlotChangeLocked() {
	if len(m.onSlotChange) == 0 {
		return
	}
	hooks := slices.Clone(m.onSlotChange)
	go invokeSlotChangeHooks(hooks)
}

func invokeSlotChangeHooks(hooks []func()) {
	for _, fn := range hooks {
		fn()
	}
}

// AcquireRemoteSlot reserves a single-budget transcode slot for a remote
// offload encode. It is non-blocking, yields to waiting local viewers, preempts
// background work if needed, and invokes onPreempt asynchronously if a local
// viewer later preempts the remote slot.
func (m *Manager) AcquireRemoteSlot(ctx context.Context, onPreempt func()) (release func(), err error) {
	if m == nil {
		return nil, errors.New("transcode: manager closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("transcode: manager closed")
	}
	if m.slotViewers.Len() > 0 {
		err := m.encoderCapacityErrorLocked()
		m.mu.Unlock()
		return nil, err
	}
	for m.transcodeFullLocked("", "") && m.preemptBackgroundLocked() {
	}
	if m.transcodeFullLocked("", "") {
		err := m.encoderCapacityErrorLocked()
		m.mu.Unlock()
		return nil, err
	}
	_, cancel := context.WithCancel(ctx)
	holder := &transcodeSlot{priority: SlotRemote, cancel: cancel, onPreempt: onPreempt}
	m.slotHolders = append(m.slotHolders, holder)
	m.downloadEncodes++
	m.dispatchSlotChangeLocked()
	m.mu.Unlock()
	releaseCalibration := vaapiCalibration.beginEncode()
	var once sync.Once
	release = func() {
		once.Do(func() {
			m.mu.Lock()
			m.releaseSlotLocked(holder)
			m.mu.Unlock()
			releaseCalibration()
			m.closeRetiredHardwareIfIdle()
		})
	}
	return release, nil
}

// AcquireTranscodeSlot reserves the shared encoder budget. Run the job under
// jobCtx, and always release after its process has stopped. Viewers preempt the
// newest background holder and then the newest remote holder; preemption
// cancels jobCtx and reclaims its charge immediately. Background callers wait
// behind every queued viewer.
func (m *Manager) AcquireTranscodeSlot(ctx context.Context, p SlotPriority) (context.Context, func(), error) {
	return m.acquirePrioritySlot(ctx, p, true)
}

func (m *Manager) acquirePrioritySlot(ctx context.Context, p SlotPriority, wait bool) (jobCtx context.Context, release func(), err error) {
	jobCtx, _, release, err = m.acquirePrioritySlotForGroup(ctx, p, wait, "")
	return jobCtx, release, err
}

func (m *Manager) acquirePrioritySlotForGroup(ctx context.Context, p SlotPriority, wait bool, multiviewGroup string) (jobCtx context.Context, holder *transcodeSlot, release func(), err error) {
	if p != SlotViewer && p != SlotBackground && p != SlotLivePrep && p != slotAdjacentRung {
		return nil, nil, nil, errors.New("transcode: invalid slot priority")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acquireSlotLocked(ctx, p, wait, multiviewGroup)
}

// acquireSpareSlot takes a viewer slot only if another one stays free. The check
// and the claim are one step, so two callers can't share the last spare one.
func (m *Manager) acquireSpareSlot(ctx context.Context, multiviewGroup string) (context.Context, *transcodeSlot, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit := m.encoderLimitLocked(); limit > 0 && limit-m.encodingLocked("") < 2 {
		return nil, nil, nil, m.encoderCapacityErrorLocked()
	}
	return m.acquireSlotLocked(ctx, SlotViewer, false, multiviewGroup)
}

func (m *Manager) acquireSlotLocked(ctx context.Context, p SlotPriority, wait bool, multiviewGroup string) (jobCtx context.Context, holder *transcodeSlot, release func(), err error) {
	if p == SlotViewer {
		if err := m.waitViewerSlotLocked(ctx, nil, multiviewGroup, wait, false); err != nil {
			return nil, nil, nil, err
		}
	} else if err := m.waitBackgroundSlotLocked(ctx, p, wait); err != nil {
		return nil, nil, nil, err
	}
	jobCtx = ctx
	var cancel context.CancelFunc
	if p != SlotViewer {
		jobCtx, cancel = context.WithCancel(ctx)
	}
	holder = &transcodeSlot{priority: p, cancel: cancel, multiviewGroup: multiviewGroup}
	m.slotHolders = append(m.slotHolders, holder)
	if p == SlotLivePrep {
		m.livePrepEncodes++
	} else {
		m.downloadEncodes++
		m.dispatchSlotChangeLocked()
	}
	releaseCalibration := vaapiCalibration.beginEncode()
	var once sync.Once
	release = func() {
		once.Do(func() {
			m.mu.Lock()
			m.releaseSlotLocked(holder)
			m.mu.Unlock()
			releaseCalibration()
			m.closeRetiredHardwareIfIdle()
		})
	}
	return jobCtx, holder, release, nil
}

func (m *Manager) waitBackgroundSlotLocked(ctx context.Context, p SlotPriority, wait bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.closed {
			return errors.New("transcode: manager closed")
		}
		switch p {
		case SlotLivePrep:
			if m.livePrepEncodes == 0 {
				return nil
			}
		case SlotBackground, slotAdjacentRung:
			if m.slotViewers.Len() == 0 && !m.transcodeFullLocked("", "") {
				return nil
			}
		}
		if !wait {
			return ErrTooManyTranscodes
		}
		m.waitSlotChangeLocked(ctx, nil)
	}
}

// waitSlotChangeLocked returns with m.mu held. Ramps and rung transitions
// can release capacity independently of the session and permit registries.
func (m *Manager) waitSlotChangeLocked(ctx context.Context, retired <-chan struct{}) {
	if m.slotChanged == nil {
		m.slotChanged = make(chan struct{})
	}
	changed := m.slotChanged
	m.mu.Unlock()
	timer := time.NewTimer(25 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-m.stop:
	case <-retired:
	case <-changed:
	case <-timer.C:
	}
	m.mu.Lock()
}

// Only the first viewer can claim a slot or preempt a background/remote holder.
// Keep m.mu held on success so the caller can immediately charge the budget.
func (m *Manager) waitViewerSlotLocked(ctx context.Context, retired <-chan struct{}, group string, wait, reclaimLive bool) error {
	turn := m.slotViewers.PushBack(struct{}{})
	defer func() {
		m.slotViewers.Remove(turn)
		m.notifySlotsLocked()
	}()
	reclaimed := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.closed {
			return errors.New("transcode: manager closed")
		}
		select {
		case <-retired:
			return context.Canceled
		default:
		}
		if m.slotViewers.Front() == turn {
			if m.viewerSlotAvailableLocked(group, "") {
				return nil
			}
			if !reclaimed {
				reclaimed = true
				m.reclaimAbandonedLocked(ctx, group, "", reclaimLive)
				continue
			}
		}
		if !wait {
			return m.encoderCapacityErrorLocked()
		}
		if m.slotViewers.Front() == turn {
			m.concedeChannelSlotLocked()
		}
		m.waitSlotChangeLocked(ctx, retired)
	}
}

// Only the next eligible viewer can preempt background or remote work.
func (m *Manager) viewerSlotAvailableLocked(group, except string) bool {
	if group == "" || m.groupEncodingCountLocked(group) < maxMultiviewGroupEncoders {
		for m.transcodeFullLocked(group, except) && m.preemptBackgroundLocked() {
		}
		for m.transcodeFullLocked(group, except) && m.preemptRemoteLocked() {
		}
	}
	return !m.transcodeFullLocked(group, except)
}

func (m *Manager) setSlotGroup(h *transcodeSlot, multiviewGroup string) {
	if m == nil || h == nil {
		return
	}
	m.mu.Lock()
	if !h.released && h.multiviewGroup != multiviewGroup {
		h.multiviewGroup = multiviewGroup
		m.notifySlotsLocked()
	}
	m.mu.Unlock()
}
func (m *Manager) notifySlotsLocked() {
	if m.slotChanged != nil {
		close(m.slotChanged)
		m.slotChanged = make(chan struct{})
	}
	m.dispatchSlotChangeLocked()
}
func (m *Manager) releaseSlotLocked(h *transcodeSlot) {
	if h.released {
		return
	}
	h.released = true
	if h.cancel != nil {
		h.cancel()
	}
	if h.priority == SlotLivePrep {
		m.livePrepEncodes--
	} else {
		m.downloadEncodes--
	}
	for i, v := range m.slotHolders {
		if v == h {
			m.slotHolders = append(m.slotHolders[:i], m.slotHolders[i+1:]...)
			break
		}
	}
	m.notifySlotsLocked()
}
func (m *Manager) preemptBackgroundLocked() bool {
	for i := len(m.slotHolders) - 1; i >= 0; i-- {
		h := m.slotHolders[i]
		if h.released {
			continue
		}
		if h.priority == SlotBackground {
			m.releaseSlotLocked(h)
			return true
		}
		if h.priority == slotAdjacentRung && h.cancel != nil {
			h.cancel()
			h.cancel = nil
		}
	}
	return false
}
func (m *Manager) preemptRemoteLocked() bool {
	for i := len(m.slotHolders) - 1; i >= 0; i-- {
		h := m.slotHolders[i]
		if h.priority == SlotRemote && !h.released {
			onPreempt := h.onPreempt
			m.releaseSlotLocked(h)
			if onPreempt != nil {
				go onPreempt()
			}
			return true
		}
	}
	return false
}

func (m *Manager) remoteEncodingCountLocked() int {
	n := 0
	for _, h := range m.slotHolders {
		if !h.released && h.priority == SlotRemote {
			n++
		}
	}
	return n
}

// RemoteEncodingCount reports active remote transcode slots held against this
// manager's shared MaxTranscodes budget.
func (m *Manager) RemoteEncodingCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remoteEncodingCountLocked()
}

// LocalEncodingCount reports active local encoding slots (excluding remote
// offload slots) held against this manager's shared MaxTranscodes budget.
func (m *Manager) LocalEncodingCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	local := m.encodingLocked("") - m.remoteEncodingCountLocked()
	if local < 0 {
		return 0
	}
	return local
}

// EncodingCount reports held encoding slots, including runs awaiting retirement.
func (m *Manager) EncodingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.encodingLocked("")
}

// VideoEncoderLimit is the effective local limit. Hardware detection checks
// encoder availability, but does not measure concurrent throughput.
func (m *Manager) VideoEncoderLimit() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.encoderLimitLocked()
}

// VideoEncoderBusy is advisory for source selection. Admission checks the
// budget again under the lock after deciding how to deliver the source.
func (m *Manager) VideoEncoderBusy(group string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.transcodeFullLocked(group, "") || m.slotViewers.Len() > 0
}

// reserveMediaRunLocked charges an adaptive or resumed encode at first media demand.
// It lets in-flight slot releases complete without blocking session retirement
// or letting the pending start outlive the request.
func (s *Session) reserveMediaRunLocked(ctx context.Context, sequence, segment int, wait bool) error {
	const mediaSlotWait = 2 * time.Second
	bounded, cancel := context.WithTimeout(ctx, mediaSlotWait)
	defer cancel()
	m := s.m
	group := s.encoder.multiviewGroup
	waited := false
	reclaimed := false
	started := time.Now()
	for {
		if err := s.startOwnershipLocked(sequence, segment); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return errStartInterrupted
		}
		if m.slotViewers.Len() == 0 && m.viewerSlotAvailableLocked(group, s.id) {
			s.encoder.encoding.Store(true)
			m.dispatchSlotChangeLocked()
			m.mu.Unlock()
			if waited {
				s.log.Debug("adaptive encoder slot acquired", "segment", segment, "wait", time.Since(started))
			}
			return nil
		}
		if !reclaimed && m.slotViewers.Len() == 0 {
			reclaimed = true
			s.mu.Unlock()
			m.reclaimAbandonedLocked(bounded, group, s.id, true)
			m.mu.Unlock()
			s.mu.Lock()
			continue
		}
		if !wait || bounded.Err() != nil {
			err := fmt.Errorf("adaptive encoder admission (limit=%d, queued viewers=%d): %w",
				m.encoderLimitLocked(), m.slotViewers.Len(), m.encoderCapacityErrorLocked())
			m.mu.Unlock()
			return err
		}
		waited = true
		s.mu.Unlock()
		m.waitSlotChangeLocked(bounded, s.encoder.cancel)
		m.mu.Unlock()
		s.mu.Lock()
	}
}

// EncoderCapacityError carries a snapshot of the local budget at rejection.
// Viewers is for owner diagnostics only.
type EncoderCapacityError struct {
	Running int
	Viewers []string
}

// VideoEncoderCapacityAdvice is shared by admission and media delivery.
const VideoEncoderCapacityAdvice = "Try again when one frees up, or choose Original if your device can play it."

// VideoEncoderCapacityText is the English refusal when resuming media delivery.
const VideoEncoderCapacityText = "All video conversion slots are in use. " + VideoEncoderCapacityAdvice

func (*EncoderCapacityError) Error() string { return ErrTooManyTranscodes.Error() }
func (*EncoderCapacityError) Unwrap() error { return ErrTooManyTranscodes }

func (m *Manager) encoderCapacityErrorLocked() error {
	e := &EncoderCapacityError{Running: m.encodingLocked("")}
	for life := range m.encoders {
		if life.viewer != "" && (life.encoding.Load() || life.runs.Load() > 0) {
			e.Viewers = append(e.Viewers, life.viewer)
		}
	}
	slices.Sort(e.Viewers)
	e.Viewers = slices.Compact(e.Viewers)
	return e
}

// admitStartEncoding uses the same viewer order as acquirePrioritySlotForGroup.
// Charge the lifetime before unlocking so a new start cannot overtake a waiter.
func (m *Manager) admitStartEncoding(ctx context.Context, req core.HLSRequest, life *encoderLifetime, encoding bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("transcode: manager closed")
	}
	videoOff := func() bool {
		return videoOffForRequest(m.cfg, req)
	}
	if !encoding {
		life.viewer = req.EncoderViewer
		life.multiviewGroup = req.MultiviewGroup
		return nil
	}
	if videoOff() {
		return ErrVideoTranscodingDisabled
	}
	if req.WaitForEncoder {
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := m.waitViewerSlotLocked(bounded, life.cancel, req.MultiviewGroup, true, true); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return m.encoderCapacityErrorLocked()
			}
			return err
		}
	} else if err := m.waitViewerSlotLocked(ctx, life.cancel, req.MultiviewGroup, false, true); err != nil {
		return err
	}
	if videoOff() {
		return ErrVideoTranscodingDisabled
	}
	life.viewer = req.EncoderViewer
	life.multiviewGroup = req.MultiviewGroup
	life.encoding.Store(true)
	m.dispatchSlotChangeLocked()
	return nil
}
