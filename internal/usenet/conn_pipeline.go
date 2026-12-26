package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/yenc"
)

// errPipelineUnanswered identifies a command stranded behind an earlier failed
// response. It has not consumed its own article retry budget.
var errPipelineUnanswered = errors.New("nntp: pipeline reply not reached")

func (c *Conn) bodyPipelineStarted(ctx context.Context, ids []string, opt *yenc.DecodeOptions, progress func(yenc.Header, []byte), started func(), depth int, next func(int) (string, func(error)), abandoned, canDrain func() bool, deliver func(int, *yenc.Part, error)) {
	type command struct {
		id, normalized string
		sent           time.Time
	}
	pending := make([]command, len(ids), max(len(ids), depth))
	fail := func(index int, err error) {
		for offset := range pending {
			replyErr := err
			if offset > 0 {
				replyErr = fmt.Errorf("%w: %w", errPipelineUnanswered, err)
			}
			deliver(index+offset, nil, replyErr)
		}
	}
	if len(ids) == 0 {
		return
	}
	if len(ids) > 16 || depth > 16 || c.inBody {
		fail(0, errors.New("nntp: invalid BODY pipeline window"))
		return
	}
	for i, id := range ids {
		normalized, err := normalizeMessageID(id)
		if err != nil {
			fail(0, err)
			return
		}
		pending[i] = command{id: id, normalized: normalized}
	}
	end, err := c.begin(ctx, c.commandTimeout)
	if err != nil {
		fail(0, err)
		return
	}
	c.bodyStarted = false
	start := time.Now()
	for i := range pending {
		pending[i].sent = start
		if err = c.writeBody(pending[i].normalized); err != nil {
			break
		}
	}
	if err == nil {
		err = c.w.Flush()
	}
	if err = end(err); err != nil {
		c.broken = true
		fail(0, err)
		return
	}
	if started != nil {
		started()
	}
	for i := 0; len(pending) > 0; i++ {
		c.bodyStarted = false
		c.firstBody, c.firstBodyMeasured = 0, false
		if !c.broken && next != nil && len(pending) < depth && ctx.Err() == nil {
			if id, result := next(len(pending)); result != nil {
				normalized, normalizeErr := normalizeMessageID(id)
				if normalizeErr != nil {
					result(normalizeErr)
				} else {
					pending = append(pending, command{id: id, normalized: normalized, sent: time.Now()})
					writeErr := c.sendBodyTail(ctx, normalized)
					result(writeErr)
					if writeErr != nil {
						c.broken = true
						fail(i, writeErr)
						return
					}
				}
			}
		}
		reply := pending[0]
		last := len(pending) == 1
		drainAllowed := func() bool {
			// When the whole window was cancelled, the replies behind
			// this one are unread too. There is no socket to salvage.
			return (last || ctx.Err() == nil) && context.Cause(ctx) != errPrefetchYield &&
				(canDrain == nil || canDrain())
		}
		end, err = c.beginInterrupt(ctx, c.commandTimeout, true, func() bool {
			return c.bodyInput.bodyActive() && drainAllowed()
		})
		if err != nil {
			c.broken = true
			fail(i, err)
			return
		}
		code, msg, err := c.readBodyStatus()
		c.lastRTT = time.Since(reply.sent)
		if err != nil {
			c.broken = true
			fail(i, end(err))
			return
		}
		if code != 222 {
			err = end(&ProtocolError{Cmd: "BODY", Code: code, Msg: msg})
			// Unknown successful responses may have a multiline payload: never infer
			// framing. 400 explicitly announces connection closure.
			if code == 400 || code < 400 {
				c.broken = true
				fail(i, err)
				return
			}
			deliver(i, nil, err)
			pending = pending[1:]
			continue
		}
		c.bodyStarted = true
		c.bodyInput.start(c.r.Buffered(), func() bool {
			return ctx.Err() != nil || abandoned != nil && abandoned()
		}, drainAllowed)
		c.inBody = true
		br := &BodyReader{c: c, end: end}
		if i == 0 && len(ids) == 1 {
			// Time to the first body byte, without consuming it; a stall
			// later in the body belongs to the transfer. Peek takes bufio's
			// read error, so it fails the body here as the decoder would.
			if _, err := c.r.Peek(1); err != nil {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				br.finish(err)
				fail(i, br.ioErr)
				return
			}
			c.firstBody, c.firstBodyMeasured = time.Since(start), true
			c.bodyInput.notifyReady()
		}
		var part *yenc.Part
		var derr error
		if progress == nil {
			part, derr = decodeBody(br, opt)
		} else {
			part, derr = decodeProgressiveBody(br, opt, msg, reply.normalized, progress)
		}
		cerr := br.Close()
		if br.ioErr != nil {
			fail(i, br.ioErr)
			return
		}
		if cerr != nil {
			fail(i, cerr)
			return
		}
		if derr != nil {
			deliver(i, part, fmt.Errorf("%w: %s: %w", ErrCorrupt, reply.id, derr))
		} else {
			deliver(i, part, nil)
		}
		pending = pending[1:]
	}
}

func (c *Conn) writeBody(id string) error {
	if c.onCommand != nil && (c.traceEnabled == nil || c.traceEnabled()) {
		c.onCommand("BODY " + id)
	}
	_, err := c.w.WriteString("BODY " + id + "\r\n")
	return err
}

func (c *Conn) sendBodyTail(ctx context.Context, id string) error {
	end, err := c.begin(ctx, c.commandTimeout)
	if err != nil {
		return err
	}
	if err = c.writeBody(id); err == nil {
		err = c.w.Flush()
	}
	return end(err)
}

// Only a matching BODY echo may publish a prefix. A provider that cannot
// identify the reply still takes the ordinary checked decoder path.
func decodeProgressiveBody(br *BodyReader, opt *yenc.DecodeOptions, msg, id string, progress func(yenc.Header, []byte)) (*yenc.Part, error) {
	_, msgID, _ := strings.Cut(msg, "<")
	echo, _, closed := strings.Cut(msgID, ">")
	if opt == nil || !closed || echo != id[1:len(id)-1] {
		return decodeBody(br, opt)
	}
	reported := false
	part, err := yenc.DecodeLines(yenc.ProgressLines(br, opt.MaxSize, func(h yenc.Header, data []byte) {
		reported = true
		progress(h, data)
	}), opt)
	if !reported {
		return part, err
	}
	if err != nil {
		return nil, err
	}
	if !checkedArticleCRC(part) {
		return nil, errors.New("reported article prefix has no checked CRC")
	}
	return part, nil
}

const (
	cancelledBodyDrainBytes = 1 << 20
	bodyDrainProgressWindow = 750 * time.Millisecond
	bodyDrainMaxDuration    = 2 * time.Second
	bodyDrainHeaderProbeMax = 4 << 10
)

var (
	errBodyDrainLimit   = errors.New("nntp: cancelled BODY exceeds drain limit")
	errBodyDrainSkipped = errors.New("nntp: cancelled BODY drain skipped")
)

func isBodyDrainError(err error) bool {
	return errors.Is(err, errBodyDrainLimit) || errors.Is(err, errBodyDrainSkipped)
}

// expectedDrainWireBytes estimates the NNTP yEnc wire size of an article of
// decoded length size (~1.6–3% yEnc escape + CRLF overhead plus headers). The
// actual drain remains strictly bounded by cancelledBodyDrainBytes.
func expectedDrainWireBytes(size int64) int64 {
	return size + size/16 + (16 << 10)
}

// bodyDrainReader permits further wire reads only for a recently progressing
// yEnc BODY with a bounded remainder. The actual drain has its own hard cap.
// mu is a strict leaf lock: callbacks (abandoned, canDrain, resume, onReady)
// are never invoked while holding mu.
type bodyDrainReader struct {
	io.Reader
	conn       *Conn
	onReady    func()
	needHeader atomic.Bool

	mu           sync.Mutex
	active       bool
	stopErr      error
	abandoned    func() bool
	canDrain     func() bool
	resume       func(time.Time) error
	startedAt    time.Time
	lastProgress time.Time
	drainUntil   time.Time
	readBytes    int64
	headerBytes  int64
	wireLimit    int64
	remaining    int
	header       yenc.Header
	headerKnown  bool
}

func (r *bodyDrainReader) start(buffered int, abandoned, canDrain func() bool) {
	now := time.Now()
	r.mu.Lock()
	r.active = abandoned != nil
	r.stopErr = nil
	r.abandoned, r.canDrain = abandoned, canDrain
	r.startedAt = now
	r.lastProgress = now
	r.drainUntil = time.Time{}
	r.readBytes, r.headerBytes, r.wireLimit = int64(buffered), 0, 0
	r.remaining, r.headerKnown = cancelledBodyDrainBytes, false
	r.header = yenc.Header{}
	r.mu.Unlock()
	r.needHeader.Store(abandoned != nil)
}

// bodyActive reports whether a drainable BODY has started on this
// connection: the owner goroutine called start() after accepting the 222
// reply. start() writes active under mu and bodyActive reads it under mu,
// so the interrupt goroutine in beginInterrupt can decide drain
// eligibility with a happens-before edge from the BODY start, without
// touching the owner-only Conn.bodyStarted.
func (r *bodyDrainReader) bodyActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

func (r *bodyDrainReader) clear() {
	r.needHeader.Store(false)
	r.mu.Lock()
	r.active = false
	r.abandoned, r.canDrain = nil, nil
	r.mu.Unlock()
}

func (r *bodyDrainReader) setResume(fn func(time.Time) error) {
	r.mu.Lock()
	r.resume = fn
	r.mu.Unlock()
}

func (r *bodyDrainReader) notifyReady() {
	if r.onReady != nil {
		r.onReady()
	}
}

func (r *bodyDrainReader) observeLine(line []byte) {
	if !r.needHeader.Load() {
		return
	}
	ready := false
	r.mu.Lock()
	if !r.active || r.wireLimit != 0 {
		r.needHeader.Store(false)
		r.mu.Unlock()
		return
	}
	if !r.headerKnown {
		r.headerBytes += int64(len(line))
		if bytes.HasPrefix(line, []byte("=ybegin ")) {
			h, err := yenc.ParseBegin(bytes.TrimRight(line, "\r\n"))
			if err == nil {
				r.header, r.headerKnown = h, true
			}
		}
		r.mu.Unlock()
		return
	}
	if bytes.HasPrefix(line, []byte("=ypart ")) {
		r.headerBytes += int64(len(line))
		if yenc.ParsePart(bytes.TrimRight(line, "\r\n"), &r.header) != nil {
			r.headerKnown = false
			r.mu.Unlock()
			return
		}
	} else if r.header.Part != 0 {
		r.mu.Unlock()
		return
	}
	size := r.header.PartSize()
	if size >= 0 && size <= (1<<62)-(64<<10) {
		r.wireLimit = expectedDrainWireBytes(size)
		r.needHeader.Store(false)
		ready = true
	}
	r.mu.Unlock()
	if ready {
		r.notifyReady()
	}
}

func (r *bodyDrainReader) drainWindowLocked(now time.Time, allowHeaderPending bool) (until time.Time, canDrain func() bool, err error) {
	if !r.active {
		return time.Time{}, nil, errBodyDrainSkipped
	}
	if r.stopErr != nil {
		return time.Time{}, nil, r.stopErr
	}
	headerPending := allowHeaderPending && r.wireLimit == 0 && r.readBytes <= bodyDrainHeaderProbeMax
	if !headerPending && r.wireLimit == 0 {
		return time.Time{}, nil, errBodyDrainSkipped
	}
	if now.Sub(r.lastProgress) > bodyDrainProgressWindow {
		return time.Time{}, nil, errBodyDrainSkipped
	}
	maxUntil := r.startedAt.Add(bodyDrainMaxDuration)
	if !now.Before(maxUntil) {
		return time.Time{}, nil, errBodyDrainSkipped
	}
	if r.remaining <= 0 || (!headerPending && r.wireLimit-r.readBytes > int64(r.remaining)) {
		return time.Time{}, nil, errBodyDrainLimit
	}
	until = minDeadline(maxUntil, r.lastProgress.Add(bodyDrainProgressWindow))
	if !now.Before(until) {
		return time.Time{}, nil, errBodyDrainSkipped
	}
	return until, r.canDrain, nil
}

// interruptDeadline reports the bounded deadline under which an already-blocked
// mid-body socket read may continue draining after context cancellation rather
// than being cut immediately.
func (r *bodyDrainReader) interruptDeadline(now time.Time) (time.Time, bool) {
	r.mu.Lock()
	until, canDrain, err := r.drainWindowLocked(now, false)
	r.mu.Unlock()
	if err != nil {
		return time.Time{}, false
	}
	if canDrain != nil && !canDrain() {
		return time.Time{}, false
	}
	r.mu.Lock()
	if !r.active || r.stopErr != nil {
		r.mu.Unlock()
		return time.Time{}, false
	}
	r.drainUntil = until
	r.mu.Unlock()
	return until, true
}

func (r *bodyDrainReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.stopErr != nil {
		err := r.stopErr
		r.mu.Unlock()
		return 0, err
	}
	abandoned := r.abandoned
	r.mu.Unlock()

	draining := abandoned != nil && abandoned()
	if draining {
		now := time.Now()
		r.mu.Lock()
		until, canDrain, derr := r.drainWindowLocked(now, true)
		resume := r.resume
		rem := r.remaining
		r.mu.Unlock()
		if derr == nil && canDrain != nil && !canDrain() {
			derr = errBodyDrainSkipped
		}
		if derr != nil {
			return r.stop(derr)
		}
		r.mu.Lock()
		r.drainUntil = until
		r.mu.Unlock()
		if resume != nil {
			if err := resume(until); err != nil {
				return 0, err
			}
		}
		p = p[:min(len(p), rem)]
	}
	n, err := r.Reader.Read(p)
	postAbandoned := draining || (abandoned != nil && abandoned())
	if n == 0 && err != nil && postAbandoned {
		// Cancellation or drain expiry caught an actual stalled read. A
		// decoder that probes the buffer again must not restart it.
		return r.stop(err)
	}
	if abandoned != nil && n > 0 {
		now := time.Now()
		r.mu.Lock()
		r.readBytes += int64(n)
		r.lastProgress = now
		if postAbandoned {
			r.remaining = max(0, r.remaining-n)
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *bodyDrainReader) stop(err error) (int, error) {
	// A speculative Peek can consume a bufio error. Keep the decision
	// here so a subsequent read cannot resume an abandoned reply.
	r.mu.Lock()
	r.stopErr = err
	r.mu.Unlock()
	r.conn.broken = true
	return 0, err
}

func minDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
