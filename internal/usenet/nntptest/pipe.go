package nntptest

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// A pipe server (Options.Pipe) has no listener: clients connect through
// Dial, over in-memory connections. Nothing then touches the operating
// system's network, so a test can run the server, and its clients, inside a
// testing/synctest bubble, where Latency, Fault.Delay and TeardownDelay pass
// on the bubble's fake clock and synctest.Wait sees every connection idle.
//
// Unlike net.Pipe, writes never block: each direction buffers like a socket's
// send buffer, so a client may pipeline commands while the server is still
// writing a reply.

// Dial connects to a pipe server, as a usenet DialContext. It counts the
// connection against MaxConns like an accepted TCP connection.
func (s *Server) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	if s.ln != nil {
		return nil, fmt.Errorf("nntptest: Dial needs Options.Pipe; dial %s instead", s.Addr())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, server := newPipe(s.Addr())
	if !s.admit(server) {
		client.Close()
		return nil, &net.OpError{Op: "dial", Net: "pipe", Err: errServerClosed}
	}
	return client, nil
}

// Dialer routes a usenet DialContext to the pipe server whose Addr is the
// dialed address.
func Dialer(servers ...*Server) func(ctx context.Context, network, addr string) (net.Conn, error) {
	byAddr := make(map[string]*Server, len(servers))
	for _, s := range servers {
		byAddr[s.Addr()] = s
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		s, ok := byAddr[addr]
		if !ok {
			return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("nntptest: no pipe server at %s", addr)}
		}
		return s.Dial(ctx, network, addr)
	}
}

var errServerClosed = fmt.Errorf("nntptest: server closed")

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeBuffer is one direction of a pipe.
type pipeBuffer struct {
	mu         sync.Mutex
	data       []byte
	eof        bool          // the writing end closed: reads drain, then EOF
	readerGone bool          // the reading end closed: writes fail
	wake       chan struct{} // closed and replaced on every change
	writerDone chan struct{} // closed when the writing end closes
}

func (b *pipeBuffer) changedLocked() {
	if b.wake != nil {
		close(b.wake)
		b.wake = nil
	}
}

func (b *pipeBuffer) waitLocked() <-chan struct{} {
	if b.wake == nil {
		b.wake = make(chan struct{})
	}
	return b.wake
}

type pipeConn struct {
	in, out       *pipeBuffer
	local, remote pipeAddr

	mu           sync.Mutex
	readDeadline time.Time
	deadlineWake chan struct{} // closed and replaced when the read deadline moves
	closed       bool
	done         chan struct{}
}

func newPipe(addr string) (client, server *pipeConn) {
	up, down := &pipeBuffer{writerDone: make(chan struct{})}, &pipeBuffer{writerDone: make(chan struct{})}
	client = &pipeConn{in: down, out: up, local: "client", remote: pipeAddr(addr), done: make(chan struct{})}
	server = &pipeConn{in: up, out: down, local: pipeAddr(addr), remote: "client", done: make(chan struct{})}
	return client, server
}

func (c *pipeConn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		closed, deadline := c.closed, c.readDeadline
		if c.deadlineWake == nil {
			c.deadlineWake = make(chan struct{})
		}
		moved := c.deadlineWake
		c.mu.Unlock()
		if closed {
			return 0, &net.OpError{Op: "read", Net: "pipe", Err: net.ErrClosed}
		}
		b := c.in
		b.mu.Lock()
		if len(b.data) > 0 {
			n := copy(p, b.data)
			b.data = b.data[n:]
			b.mu.Unlock()
			return n, nil
		}
		if b.eof {
			b.mu.Unlock()
			return 0, io.EOF
		}
		wake := b.waitLocked()
		b.mu.Unlock()
		var timer *time.Timer
		var expired <-chan time.Time
		if !deadline.IsZero() {
			d := time.Until(deadline)
			if d <= 0 {
				return 0, &net.OpError{Op: "read", Net: "pipe", Err: os.ErrDeadlineExceeded}
			}
			timer = time.NewTimer(d)
			expired = timer.C
		}
		select {
		case <-wake:
		case <-moved:
		case <-expired:
		case <-c.done:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (c *pipeConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return 0, &net.OpError{Op: "write", Net: "pipe", Err: net.ErrClosed}
	}
	b := c.out
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.readerGone {
		// The peer closed: like a reset TCP connection.
		return 0, &net.OpError{Op: "write", Net: "pipe", Err: io.ErrClosedPipe}
	}
	b.data = append(b.data, p...)
	b.changedLocked()
	return len(p), nil
}

func (c *pipeConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.done)
	c.mu.Unlock()
	c.out.mu.Lock()
	c.out.eof = true
	close(c.out.writerDone)
	c.out.changedLocked()
	c.out.mu.Unlock()
	c.in.mu.Lock()
	c.in.readerGone = true
	c.in.data = nil
	c.in.changedLocked()
	c.in.mu.Unlock()
	return nil
}

// peerGone is closed when the other end closes.
func (c *pipeConn) peerGone() <-chan struct{} { return c.in.writerDone }

// peerClosed reports whether the other end has closed.
func (c *pipeConn) peerClosed() bool {
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	return c.in.eof
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.local }
func (c *pipeConn) RemoteAddr() net.Addr { return c.remote }

func (c *pipeConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *pipeConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	if c.deadlineWake != nil {
		close(c.deadlineWake)
		c.deadlineWake = nil
	}
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline is a no-op: writes never block.
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }
