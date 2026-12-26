package usenet

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// Default timeouts for a single connection.
const (
	DefaultDialTimeout         = 15 * time.Second
	DefaultCommandTimeout      = 60 * time.Second
	DefaultIdleReadTimeout     = 5 * time.Second
	DefaultStatIdleReadTimeout = 15 * time.Second
	readBufferSize             = 64 << 10
)

// maxBodyLine bounds one line of a multi-line response. yEnc lines are a
// few hundred bytes; even a whole article on one line fits. A variable so
// tests can lower it.
var maxBodyLine = 16 << 20

// DialOptions describe how to reach and log in to one NNTP server.
type DialOptions struct {
	Host     string
	Port     int // 0 = 563 with TLS, 119 without
	TLS      bool
	Username string
	Password string
	// TLSConfig is the base TLS configuration (e.g. custom roots in tests).
	// ServerName defaults to Host.
	TLSConfig   *tls.Config
	tlsSessions tls.ClientSessionCache
	// Timeout bounds dial, TLS handshake, greeting and authentication.
	Timeout time.Duration
	// CommandTimeout bounds each command including reading its response.
	CommandTimeout time.Duration
	// IdleReadTimeout bounds a stalled read; progress renews it. Negative disables.
	IdleReadTimeout time.Duration
	// DialContext overrides the network dialer.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// BytesRead, when set, is incremented with every byte read off the wire.
	BytesRead *atomic.Int64
	// OnPhase receives durations for tcp, tls, greeting, and auth setup phases.
	OnPhase func(string, time.Duration)
	// OnStatus receives the raw server status line for trace diagnostics.
	OnStatus func(string)
	// OnCommand receives a protocol command before it is sent. AUTHINFO
	// credentials are redacted so trace logging cannot expose them.
	OnCommand          func(string)
	traceEnabled       func() bool
	bodyResponseWindow func() time.Duration
}

// Conn is one NNTP client connection. It is not safe for concurrent use;
// the pool hands each connection to one request at a time.
type Conn struct {
	nc                 net.Conn
	paced              *idleReadConn
	r                  *bufio.Reader
	bodyInput          bodyDrainReader
	bodyResponseWindow func() time.Duration
	lastBodyReply      time.Time
	w                  *bufio.Writer
	commandTimeout     time.Duration
	statIdleTimeout    time.Duration
	onPhase            func(string, time.Duration)
	onStatus           func(string)
	onCommand          func(string)
	traceEnabled       func() bool

	recoveryProbe uint64 // pool-owned half-open breaker lease: the probe ID, 0 when none
	prefetchYield *context.CancelCauseFunc
	// bodyStarted records that the current command or pipeline reply
	// accepted BODY (222). It is owned solely by the goroutine driving
	// this connection and is read only by that goroutine (after the BODY
	// call returns) to classify failures. The interrupt goroutine in
	// beginInterrupt must never read it: drain eligibility comes from
	// bodyInput.bodyActive, which the owner sets under bodyInput.mu in
	// start() after the 222 reply, giving the interrupting side a
	// happens-before edge from the BODY start.
	bodyStarted bool
	broken      bool
	inBody      bool
	group       string
	remoteIP    netip.Addr

	used time.Time // last time a command completed
	// idleSince is when the pool last got the connection back from a
	// request; keepalive pings do not move it.
	idleSince time.Time
	uses      int           // requests served (maintained by the pool)
	lastRTT   time.Duration // command-to-status-line latency of the last command
	// lastStatFirst is how long the last pipelined STAT batch took to its
	// first reply (lastRTT is to its last).
	lastStatFirst time.Duration
	// firstBody is how long the last unpipelined BODY took to start its
	// body data; firstBodyMeasured says whether it was measured. A coarse
	// clock (Windows ticks about once a millisecond) can measure 0.
	firstBody         time.Duration
	firstBodyMeasured bool
	wire              *atomic.Int64 // bytes read off this socket, including TLS framing
	wireConn          *countingConn
}

// aLongTimeAgo is a deadline in the past, used to interrupt blocked I/O.
var aLongTimeAgo = time.Unix(1, 0)

// shouldFallbackIPv4 reports whether a failed "tcp" dial should be retried
// explicitly over "tcp4" within the remaining dial deadline. This handles
// IPv4-only environments where dual-stack hostnames fail immediately on an
// unreachable IPv6 address. IP literals (v4 or v6) and already-expired dial
// deadlines never retry.
func shouldFallbackIPv4(dialCtx context.Context, host string, err error) bool {
	if err == nil || dialCtx.Err() != nil {
		return false
	}
	if _, parseErr := netip.ParseAddr(host); parseErr == nil {
		return false
	}
	if errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.EAFNOSUPPORT) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "no route to host") ||
		strings.Contains(msg, "address family not supported")
}

type triedIPv4Key struct{}

// triedIPv4 records the IPv4 addresses one Dial has attempted.
type triedIPv4 struct {
	mu  sync.Mutex
	set map[netip.Addr]struct{}
}

func withTriedIPv4(ctx context.Context) context.Context {
	return context.WithValue(ctx, triedIPv4Key{}, &triedIPv4{set: make(map[netip.Addr]struct{})})
}

func noteTriedIPv4(ctx context.Context, ip netip.Addr) {
	if t, ok := ctx.Value(triedIPv4Key{}).(*triedIPv4); ok && ip.Is4() {
		t.mu.Lock()
		t.set[ip] = struct{}{}
		t.mu.Unlock()
	}
}

func wasTriedIPv4(ctx context.Context, ip netip.Addr) bool {
	t, ok := ctx.Value(triedIPv4Key{}).(*triedIPv4)
	if !ok {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, tried := t.set[ip]
	return tried
}

// Dial connects, reads the greeting and authenticates if credentials are
// given. Errors wrap ErrAuthFailed, ErrServiceUnavailable, a *tls error or a
// network error so callers can tell bad credentials from an unreachable
// server.
func Dial(ctx context.Context, o DialOptions) (*Conn, error) {
	if o.Timeout <= 0 {
		o.Timeout = DefaultDialTimeout
	}
	if o.CommandTimeout <= 0 {
		o.CommandTimeout = DefaultCommandTimeout
	}
	port := o.Port
	if port == 0 {
		port = 119
		if o.TLS {
			port = 563
		}
	}
	addr := net.JoinHostPort(o.Host, strconv.Itoa(port))

	dctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	dial := o.DialContext
	if dial == nil {
		dial = egress.Dial
	}
	// The address planner behind DialContext may already have tried IPv4
	// addresses during the "tcp" dial; remember them so the fallback does
	// not dial the same address twice.
	dctx = withTriedIPv4(dctx)
	phaseStart := time.Now()
	raw, err := dial(dctx, "tcp", addr)
	if err != nil && shouldFallbackIPv4(dctx, o.Host, err) {
		if fbConn, fbErr := dial(dctx, "tcp4", addr); fbErr == nil {
			raw, err = fbConn, nil
		}
	}
	if o.OnPhase != nil {
		o.OnPhase("tcp", time.Since(phaseStart))
	}
	if err != nil {
		return nil, fmt.Errorf("nntp: dial %s: %w", addr, err)
	}
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	var remoteIP netip.Addr
	if ra := raw.RemoteAddr(); ra != nil {
		if ta, ok := ra.(*net.TCPAddr); ok {
			if ip, ok := netip.AddrFromSlice(ta.IP); ok {
				remoteIP = ip.Unmap()
			}
		} else if ap, err := netip.ParseAddrPort(ra.String()); err == nil {
			remoteIP = ap.Addr().Unmap()
		}
	}
	wire := new(atomic.Int64)
	wireConn := &countingConn{Conn: raw, n: o.BytesRead, own: wire}
	var nc net.Conn = wireConn
	if o.TLS {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if o.TLSConfig != nil {
			cfg = o.TLSConfig.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = o.Host
		}
		if o.tlsSessions != nil {
			cfg.ClientSessionCache = o.tlsSessions
		}
		tc := tls.Client(nc, cfg)
		phaseStart = time.Now()
		err := tc.HandshakeContext(dctx)
		if o.OnPhase != nil {
			o.OnPhase("tls", time.Since(phaseStart))
		}
		if err != nil {
			raw.Close()
			return nil, fmt.Errorf("nntp: tls handshake with %s: %w", addr, err)
		}
		nc = tc
	}

	commandIdle := o.IdleReadTimeout
	statIdle := o.IdleReadTimeout
	if commandIdle == 0 {
		commandIdle = DefaultIdleReadTimeout
		statIdle = DefaultStatIdleReadTimeout
	}
	// The welcome shares the dial deadline. A short idle window would
	// expire that read when the suite is busy, before any command runs.
	var paced *idleReadConn
	if commandIdle > 0 {
		paced = &idleReadConn{Conn: nc, idle: o.Timeout}
		nc = paced
	}
	now := time.Now()
	c := &Conn{
		nc:              nc,
		paced:           paced,
		w:               bufio.NewWriterSize(nc, 4096),
		commandTimeout:  o.CommandTimeout,
		statIdleTimeout: statIdle,
		onPhase:         o.OnPhase,
		onStatus:        o.OnStatus,
		onCommand:       o.OnCommand,
		traceEnabled:    o.traceEnabled,
		remoteIP:        remoteIP,

		used:     now,
		wire:     wire,
		wireConn: wireConn,
	}
	if o.IdleReadTimeout == 0 {
		c.bodyResponseWindow = o.bodyResponseWindow
		if c.bodyResponseWindow == nil {
			c.bodyResponseWindow = func() time.Duration { return DefaultIdleReadTimeout }
		}
	}
	c.bodyInput.Reader = nc
	c.bodyInput.conn = c
	c.r = bufio.NewReaderSize(&c.bodyInput, readBufferSize)
	if err := c.handshake(dctx, o.Username, o.Password); err != nil {
		c.Close()
		return nil, err
	}
	if paced != nil {
		paced.mu.Lock()
		paced.idle = commandIdle
		paced.mu.Unlock()
	}
	return c, nil
}

func (c *Conn) handshake(ctx context.Context, user, pass string) error {
	phaseStart := time.Now()
	// begin keeps the earlier context deadline. Dial set that from
	// DialOptions.Timeout, so the greeting does not use CommandTimeout.
	end, err := c.begin(ctx, time.Hour)
	if err != nil {
		return err
	}
	code, msg, err := c.readStatus()
	if err = end(err); err != nil {
		return fmt.Errorf("nntp: reading greeting: %w", err)
	}
	switch code {
	case 200:
	case 201:
	default:
		c.broken = true
		return &ProtocolError{Cmd: "greeting", Code: code, Msg: msg}
	}
	if c.onPhase != nil {
		c.onPhase("greeting", time.Since(phaseStart))
	}
	if user == "" {
		return nil
	}
	phaseStart = time.Now()
	err = c.auth(ctx, user, pass)
	if c.onPhase != nil {
		c.onPhase("auth", time.Since(phaseStart))
	}
	return err
}

func (c *Conn) auth(ctx context.Context, user, pass string) error {
	code, msg, err := c.cmdTimeout(ctx, "AUTHINFO", "AUTHINFO USER "+user, time.Hour)
	if err != nil {
		return err
	}
	switch code {
	case 281:
		return nil
	case 381:
	default:
		return &ProtocolError{Cmd: "AUTHINFO USER", Code: code, Msg: msg}
	}
	code, msg, err = c.cmdTimeout(ctx, "AUTHINFO", "AUTHINFO PASS "+pass, time.Hour)
	if err != nil {
		return err
	}
	if code != 281 {
		return &ProtocolError{Cmd: "AUTHINFO PASS", Code: code, Msg: msg}
	}
	return nil
}

// begin arms the connection deadline from timeout and ctx, and interrupts
// blocked I/O if ctx is cancelled. The returned end function must be called
// with the operation's error; it disarms the watcher, marks the connection
// broken on I/O failure and reports ctx.Err() in place of the I/O error the
// interruption caused.
func (c *Conn) begin(ctx context.Context, timeout time.Duration) (func(error) error, error) {
	return c.beginInterrupt(ctx, timeout, false, nil)
}

func (c *Conn) beginInterrupt(ctx context.Context, timeout time.Duration, bufferedReply bool, drain func() bool) (func(error) error, error) {
	if c.broken {
		return nil, ErrConnBroken
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmdDeadline := time.Now().Add(timeout)
	dl := cmdDeadline
	fromCtx := false
	// Drainable BODY commands react to ctx expiry through AfterFunc so an
	// already-progressing small article can finish draining rather than lose a
	// netpoll race against ctx.Deadline() on the raw socket.
	if d, ok := ctx.Deadline(); ok && d.Before(dl) && (drain == nil || ctx.Done() == nil) {
		dl, fromCtx = d, true
	}
	if err := c.nc.SetDeadline(dl); err != nil {
		c.broken = true
		// A peer may close after sending the final pipelined reply.
		// A read can still consume bytes already buffered on our side.
		if !bufferedReply || c.r.Buffered() == 0 || !(errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed)) {
			return nil, err
		}
	}
	finished := make(chan struct{})
	if drain != nil {
		c.bodyInput.setResume(func(until time.Time) error {
			if ctx.Err() != nil {
				<-finished
			}
			return c.nc.SetDeadline(minDeadline(cmdDeadline, until))
		})
	}
	stop := context.AfterFunc(ctx, func() {
		// Interrupt blocked reads immediately unless an active yEnc BODY is
		// within its bounded drain budget, in which case arm its drain
		// deadline so high-RTT sockets stay reusable after attempt cancel.
		interruptAt := aLongTimeAgo
		if drain != nil && drain() {
			if until, ok := c.bodyInput.interruptDeadline(time.Now()); ok {
				interruptAt = minDeadline(cmdDeadline, until)
			}
		}
		_ = c.nc.SetDeadline(interruptAt)
		close(finished)
	})
	return func(err error) error {
		c.bodyInput.setResume(nil)
		if !stop() {
			<-finished
			if err != nil || drain == nil || !drain() {
				c.broken = true
				return ctx.Err()
			}
		}
		if err != nil {
			if isNetworkError(err) || errors.Is(err, bufio.ErrBufferFull) || isBodyDrainError(err) {
				c.broken = true
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if fromCtx && ctxErr(ctx) != nil && errors.Is(err, os.ErrDeadlineExceeded) {
					// The deadline taken from ctx expired the I/O a moment
					// before ctx itself noticed.
					return context.DeadlineExceeded
				}
			}
			return err
		}
		c.used = time.Now()
		return nil
	}, nil
}

// cmd sends one command line and reads the status reply.
func (c *Conn) cmd(ctx context.Context, verb, line string) (int, string, error) {
	return c.cmdTimeout(ctx, verb, line, c.commandTimeout)
}

// cmdTimeout is cmd with an explicit deadline ceiling. Handshake passes a
// long ceiling so AUTHINFO keeps the dial context's deadline.
func (c *Conn) cmdTimeout(ctx context.Context, verb, line string, timeout time.Duration) (int, string, error) {
	if c.inBody {
		return 0, "", fmt.Errorf("nntp: %s while a body is being read", verb)
	}
	end, err := c.begin(ctx, timeout)
	if err != nil {
		return 0, "", err
	}
	code, msg, err := c.roundTrip(ctx, line, timeout)
	if err = end(err); err != nil {
		return 0, "", fmt.Errorf("nntp: %s: %w", verb, err)
	}
	if code == 400 {
		// Server is closing the connection.
		c.broken = true
	}
	return code, msg, nil
}

func (c *Conn) roundTrip(ctx context.Context, line string, responseTimeout time.Duration) (int, string, error) {
	if c.onCommand != nil && (c.traceEnabled == nil || c.traceEnabled()) {
		if strings.HasPrefix(line, "AUTHINFO USER ") {
			c.onCommand("AUTHINFO USER [redacted]")
		} else if strings.HasPrefix(line, "AUTHINFO PASS ") {
			c.onCommand("AUTHINFO PASS [redacted]")
		} else {
			c.onCommand(line)
		}
	}
	if _, err := c.w.WriteString(line); err != nil {
		return 0, "", err
	}
	if _, err := c.w.WriteString("\r\n"); err != nil {
		return 0, "", err
	}
	if err := c.w.Flush(); err != nil {
		return 0, "", err
	}
	start := time.Now()
	if responseTimeout > 0 {
		if err := c.replyDeadline(ctx, start.Add(responseTimeout)); err != nil {
			return 0, "", err
		}
	}
	readStatus := c.readStatus
	if strings.HasPrefix(line, "BODY ") {
		readStatus = c.readBodyStatus
	}
	code, msg, err := readStatus()
	c.lastRTT = time.Since(start)
	return code, msg, err
}

// Start the response deadline only after the write. Checking ctx again
// prevents the rearm from undoing a concurrent cancellation interrupt.
func (c *Conn) replyDeadline(ctx context.Context, until time.Time) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		until = minDeadline(until, deadline)
	}
	// SetDeadline also updates the absolute ceiling in idleReadConn.
	if err := c.nc.SetDeadline(until); err != nil {
		return err
	}
	return ctxErr(ctx)
}

// readBodyStatus gives the status phase an absolute response window. The
// next read goes back to the usual renewable body inactivity deadline.
func (c *Conn) readBodyStatus() (int, string, error) {
	if c.bodyResponseWindow == nil {
		return c.readStatus()
	}
	window := c.bodyResponseWindow()
	start := time.Now()
	c.paced.setResponseDeadline(start.Add(window))
	defer c.paced.setResponseDeadline(time.Time{})
	code, msg, err := c.readStatus()
	// A miss is a complete reply. A 222 proves completion only once
	// BodyReader reaches the multiline terminator.
	if err == nil && (code == 430 || code == 423 || code == 451) {
		c.lastBodyReply = time.Now()
	}
	if errors.Is(err, errBodyResponseTimeout) && !c.lastBodyReply.IsZero() &&
		start.Sub(c.lastBodyReply) <= window {
		err = fmt.Errorf("nntp: slow response after a recent BODY reply: %w", err)
	}
	return code, msg, err
}

// readStatus reads a "NNN text" reply line.
func (c *Conn) readStatus() (int, string, error) {
	line, err := c.r.ReadSlice('\n')
	if err != nil {
		if err == bufio.ErrBufferFull {
			c.broken = true
			return 0, "", fmt.Errorf("nntp: status line too long")
		}
		return 0, "", err
	}
	if c.onStatus != nil && (c.traceEnabled == nil || c.traceEnabled()) {
		c.onStatus(strings.TrimRight(string(line), "\r\n"))
	}
	s := strings.TrimRight(string(line), "\r\n")
	if len(s) < 3 {
		c.broken = true
		return 0, "", fmt.Errorf("nntp: malformed reply %q", s)
	}
	code, err := strconv.Atoi(s[:3])
	if err != nil || code < 100 || code > 599 {
		c.broken = true
		return 0, "", fmt.Errorf("nntp: malformed reply %q", s)
	}
	return code, strings.TrimSpace(s[3:]), nil
}

// normalizeMessageID returns "<id>" and rejects ids that would break the
// command line.
func normalizeMessageID(id string) (string, error) {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "<")
	id = strings.TrimSuffix(id, ">")
	if id == "" || len(id) > 250 {
		return "", fmt.Errorf("%w: %q", ErrInvalidMessageID, id)
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c <= ' ' || c == 0x7f || c == '<' || c == '>' {
			return "", fmt.Errorf("%w: %q", ErrInvalidMessageID, id)
		}
	}
	return "<" + id + ">", nil
}

// withStatIdle temporarily raises the per-read inactivity window for
// background prefetch STAT / StatMany (default 15s vs 5s) so high-latency
// retention lookups do not false-timeout while keeping live start-up and BODY
// stall detection tight at 5s.
func (c *Conn) withStatIdle(ctx context.Context) func() {
	if c.paced == nil || c.statIdleTimeout <= 0 || commandPriority(ctx) != core.PriorityPrefetch {
		return func() {}
	}
	c.paced.mu.Lock()
	prev := c.paced.idle
	c.paced.idle = c.statIdleTimeout
	c.paced.mu.Unlock()
	return func() {
		c.paced.mu.Lock()
		c.paced.idle = prev
		c.paced.mu.Unlock()
	}
}

// Stat reports whether the server has the article (223) or not (430).
func (c *Conn) Stat(ctx context.Context, messageID string) (bool, error) {
	defer c.withStatIdle(ctx)()
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return false, err
	}
	code, msg, err := c.cmd(ctx, "STAT", "STAT "+id)
	if err != nil {
		return false, err
	}
	return c.statReply(id, code, msg)
}

func (c *Conn) statReply(id string, code int, msg string) (bool, error) {
	switch code {
	case 223, 430, 423, 451:
		// A success must echo the message ID. A miss may be plain text,
		// but any ID the server supplies must match the request.
		if _, echoed, ok := strings.Cut(msg, "<"); ok {
			if value, _, closed := strings.Cut(echoed, ">"); closed && value == id[1:len(id)-1] {
				return code == 223, nil
			}
		} else if code != 223 {
			return false, nil
		}
		c.broken = true
		return false, fmt.Errorf("nntp: STAT reply message ID does not match %s: %q", id, msg)
	default:
		return false, &ProtocolError{Cmd: "STAT", Code: code, Msg: msg}
	}
}

// StatMany pipelines STAT commands on this connection: all commands are
// flushed before any response is read. The connection is discarded by the
// pool if a pipeline is interrupted or its replies become desynchronised.
func (c *Conn) StatMany(ctx context.Context, messageIDs []string) (map[string]bool, error) {
	defer c.withStatIdle(ctx)()
	out := make(map[string]bool, len(messageIDs))
	if len(messageIDs) == 0 {
		return out, nil
	}
	if c.inBody {
		return nil, errors.New("nntp: STAT while a body is being read")
	}
	ids := make([]string, len(messageIDs))
	for i, id := range messageIDs {
		normalized, err := normalizeMessageID(id)
		if err != nil {
			return nil, err
		}
		ids[i] = normalized
	}
	end, err := c.begin(ctx, c.commandTimeout)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if c.onCommand != nil && (c.traceEnabled == nil || c.traceEnabled()) {
			c.onCommand("STAT " + id)
		}
		if _, err = c.w.WriteString("STAT " + id + "\r\n"); err != nil {
			break
		}
	}
	if err == nil {
		err = c.w.Flush()
	}
	if err != nil {
		c.broken = true
		return nil, fmt.Errorf("nntp: STAT pipeline write: %w", end(err))
	}
	start := time.Now()
	for i := range ids {
		if err := c.replyDeadline(ctx, time.Now().Add(c.commandTimeout)); err != nil {
			c.broken = true
			return out, fmt.Errorf("nntp: STAT pipeline reply %d/%d: %w", i+1, len(ids), end(err))
		}
		code, msg, readErr := c.readStatus()
		if readErr != nil {
			c.broken = true
			return out, fmt.Errorf("nntp: STAT pipeline reply %d/%d: %w", i+1, len(ids), end(readErr))
		}
		present, replyErr := c.statReply(ids[i], code, msg)
		if replyErr != nil {
			c.broken = true
			return out, fmt.Errorf("nntp: STAT pipeline reply %d/%d: %w", i+1, len(ids), end(replyErr))
		}
		out[messageIDs[i]] = present
		if i == 0 {
			c.lastStatFirst = time.Since(start)
		}
	}
	c.lastRTT = time.Since(start)
	if err := end(nil); err != nil {
		return nil, err
	}
	return out, nil
}

// Group selects a newsgroup.
func (c *Conn) Group(ctx context.Context, name string) error {
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("nntp: invalid group %q", name)
	}
	code, msg, err := c.cmd(ctx, "GROUP", "GROUP "+name)
	if err != nil {
		return err
	}
	if code != 211 {
		return &ProtocolError{Cmd: "GROUP", Code: code, Msg: msg}
	}
	c.group = name
	return nil
}

// CurrentGroup is the last group selected with Group.
func (c *Conn) CurrentGroup() string { return c.group }

// Date returns the server's clock (DATE, 111). It doubles as a cheap
// keepalive.
func (c *Conn) Date(ctx context.Context) (time.Time, error) {
	code, msg, err := c.cmd(ctx, "DATE", "DATE")
	if err != nil {
		return time.Time{}, err
	}
	if code != 111 {
		return time.Time{}, &ProtocolError{Cmd: "DATE", Code: code, Msg: msg}
	}
	f := strings.Fields(msg)
	if len(f) == 0 {
		return time.Time{}, fmt.Errorf("nntp: DATE: malformed %q", msg)
	}
	t, err := time.Parse("20060102150405", f[0])
	if err != nil {
		return time.Time{}, fmt.Errorf("nntp: DATE: malformed %q", msg)
	}
	return t, nil
}

// Quit says goodbye and closes the connection.
func (c *Conn) Quit() error {
	if !c.broken && !c.inBody {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, _ = c.cmd(ctx, "QUIT", "QUIT")
		cancel()
	}
	return c.Close()
}

// Close closes the connection without QUIT.
func (c *Conn) Close() error {
	c.broken = true
	return c.nc.Close()
}

// Broken reports whether the connection failed and must not be reused.
func (c *Conn) Broken() bool { return c.broken }

// RemoteIP returns the remote IP address of the underlying TCP connection, if known.
func (c *Conn) RemoteIP() netip.Addr { return c.remoteIP }

// Body issues BODY and returns a reader over the dot-unstuffed body. The
// reader must be closed (which drains any unread remainder) before the
// connection is used again.
func (c *Conn) Body(ctx context.Context, messageID string) (*BodyReader, error) {
	return c.body(ctx, messageID, nil, nil)
}

func (c *Conn) body(ctx context.Context, messageID string, abandoned, canDrain func() bool) (*BodyReader, error) {
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return nil, err
	}
	if c.inBody {
		return nil, errors.New("nntp: BODY while a body is being read")
	}
	c.bodyStarted = false
	var drain func() bool
	if abandoned != nil {
		drain = func() bool { return c.bodyInput.bodyActive() && (canDrain == nil || canDrain()) }
	}
	end, err := c.beginInterrupt(ctx, c.commandTimeout, false, drain)
	if err != nil {
		return nil, err
	}
	code, msg, err := c.roundTrip(ctx, "BODY "+id, 0)
	if err != nil {
		return nil, fmt.Errorf("nntp: BODY: %w", end(err))
	}
	if code != 222 {
		if err := end(nil); err != nil {
			return nil, fmt.Errorf("nntp: BODY: %w", err)
		}
		if code == 400 {
			c.broken = true
		}
		return nil, &ProtocolError{Cmd: "BODY", Code: code, Msg: msg}
	}
	c.bodyStarted = true
	c.bodyInput.start(c.r.Buffered(), abandoned, canDrain)
	c.inBody = true
	return &BodyReader{c: c, end: end}, nil
}

// BodyDecode fetches an article and yEnc-decodes it straight from the
// connection buffer. Decoding problems wrap ErrCorrupt; the connection stays
// usable after them because the body is drained to its terminator.
func (c *Conn) BodyDecode(ctx context.Context, messageID string, opt *yenc.DecodeOptions) (*yenc.Part, error) {
	return c.bodyDecode(ctx, messageID, opt, func() bool { return ctx.Err() != nil }, nil)
}

func (c *Conn) bodyDecode(ctx context.Context, messageID string, opt *yenc.DecodeOptions, abandoned, canDrain func() bool) (*yenc.Part, error) {
	if p := core.SourceProgressFrom(ctx); p != nil && p.Received != nil {
		c.wireConn.onRead = p.Received
		defer func() { c.wireConn.onRead = nil }()
	}
	br, err := c.body(ctx, messageID, abandoned, canDrain)
	if err != nil {
		return nil, err
	}
	return c.decodeOpen(ctx, messageID, br, opt)
}

// decodeOpen decodes a body whose 222 reply has been read.
func (c *Conn) decodeOpen(ctx context.Context, messageID string, br *BodyReader, opt *yenc.DecodeOptions) (*yenc.Part, error) {
	part, derr := decodeBody(br, opt)
	cerr := br.Close()
	if br.ioErr != nil {
		// The transport failed; that is what the caller needs to see.
		return nil, br.ioErr
	}
	if cerr != nil {
		return nil, cerr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if derr != nil {
		return part, fmt.Errorf("%w: %s: %w", ErrCorrupt, messageID, derr)
	}
	return part, nil
}

// BodyReader streams a multi-line response, undoing dot-stuffing. It
// implements yenc.LineReader (zero-copy lines straight from the connection
// buffer) and io.Reader (lines with their CRLF terminators).
type BodyReader struct {
	c       *Conn
	end     func(error) error
	done    bool
	ioErr   error
	long    []byte
	pending []byte // io.Reader leftovers
}

// readRaw returns the next line including its terminator, unstuffed.
func (b *BodyReader) readRaw() ([]byte, error) {
	return b.readBodyLine(false)
}

// readBodyLine optionally preserves original NNTP dot-stuffing and terminator.
// It never reads a line belonging to the following response.
func (b *BodyReader) readBodyLine(wire bool) ([]byte, error) {
	if b.done {
		if b.ioErr != nil {
			return nil, b.ioErr
		}
		return nil, io.EOF
	}
	line, err := b.c.r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		b.long = append(b.long[:0], line...)
		for err == bufio.ErrBufferFull {
			if len(b.long) > maxBodyLine {
				// A server streaming one endless line must not grow this
				// buffer without bound; the rest of the body is unread, so
				// the connection cannot be reused (ErrBufferFull marks it
				// broken).
				b.long = nil
				b.finish(fmt.Errorf("%w: body line longer than %d bytes: %w", ErrCorrupt, maxBodyLine, bufio.ErrBufferFull))
				return nil, b.ioErr
			}
			line, err = b.c.r.ReadSlice('\n')
			b.long = append(b.long, line...)
		}
		line = b.long
	}
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		b.finish(err)
		return nil, b.ioErr
	}
	b.c.bodyInput.observeLine(line)
	if line[0] == '.' {
		if len(line) == 3 && line[1] == '\r' || len(line) == 2 {
			b.finish(nil)
			if wire {
				return line, nil
			}
			return nil, io.EOF
		}
		if !wire {
			line = line[1:]
		}
	}
	return line, nil
}

func (b *BodyReader) finish(err error) {
	if b.done {
		return
	}
	b.done = true
	b.c.inBody = false
	e := b.end(err)
	b.c.bodyInput.clear()
	if e != nil {
		b.ioErr = fmt.Errorf("nntp: BODY: %w", e)
	} else if err == nil && !b.c.broken {
		// A nil finish on a closed socket can also mean a header probe
		// deliberately left the remainder unread.
		b.c.lastBodyReply = time.Now()
	}
}

// ReadLine returns the next body line without its terminator. The slice is
// valid until the next call. It returns io.EOF after the terminating ".".
func (b *BodyReader) ReadLine() ([]byte, error) {
	line, err := b.readRaw()
	if err != nil {
		return nil, err
	}
	n := len(line) - 1
	if n >= 0 && line[n] == '\n' {
		if n > 0 && line[n-1] == '\r' {
			n--
		}
		line = line[:n]
	}
	return line, nil
}

// Read implements io.Reader over the unstuffed body.
func (b *BodyReader) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		line, err := b.readRaw()
		if err != nil {
			return 0, err
		}
		b.pending = line
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

// Close drains the remainder of the body so the connection can be reused.
func (b *BodyReader) Close() error {
	b.pending = nil
	for !b.done {
		if _, err := b.readRaw(); err != nil {
			break
		}
	}
	return b.ioErr
}

// wireBytes is how many bytes this connection has read off the wire.
func (c *Conn) wireBytes() int64 { return c.wire.Load() }

// countingConn counts bytes read for provider statistics (n, optional) and
// for this connection alone (own).
type countingConn struct {
	net.Conn
	n         *atomic.Int64
	own       *atomic.Int64
	readLimit func(int) (int, error) // set only while one bounded BODY owns the socket
	onRead    func(int)              // connection owner observes BODY transfer bytes
}

func (c *countingConn) Read(p []byte) (int, error) {
	if c.readLimit != nil && len(p) > 0 {
		size, err := c.readLimit(len(p))
		if err != nil {
			return 0, err
		}
		p = p[:size]
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		if c.n != nil {
			c.n.Add(int64(n))
		}
		c.own.Add(int64(n))
		if c.onRead != nil {
			c.onRead(n)
		}
	}
	return n, err
}
