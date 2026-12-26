package usenet

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// idlePeerClosed checks the transport without reading from the NNTP or TLS
// stream. Dial wrappers without a visible TCP socket can still fail on reuse.
func (c *Conn) idlePeerClosed() bool {
	conn := c.wireConn.Conn
	if budgeted, ok := conn.(*budgetedSocket); ok {
		conn = budgeted.Conn
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return false
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return false
	}
	var closed bool
	err = raw.Control(func(fd uintptr) {
		closed = tcpPeerClosed(fd)
	})
	return err == nil && closed
}

// idleReadConn keeps the absolute operation deadline set by begin/context
// cancellation, while renewing the shorter inactivity window on each wire read.
// The mutex prevents a read from overwriting a concurrent cancellation deadline.
type idleReadConn struct {
	net.Conn
	mu               sync.Mutex
	idle             time.Duration
	deadline         time.Time
	responseDeadline time.Time
}

func (c *idleReadConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
	return c.Conn.SetDeadline(t)
}

var errBodyResponseTimeout = errors.New("nntp: BODY status response timed out")

func (c *idleReadConn) setResponseDeadline(deadline time.Time) {
	c.mu.Lock()
	c.responseDeadline = deadline
	c.mu.Unlock()
}

func (c *idleReadConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	deadline := time.Now().Add(c.idle)
	response := !c.responseDeadline.IsZero()
	if response {
		deadline = c.responseDeadline
	}
	if !c.deadline.IsZero() && !deadline.Before(c.deadline) {
		response = false
		deadline = c.deadline
	}
	err := c.Conn.SetReadDeadline(deadline)
	c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	n, err := c.Conn.Read(p)
	if response && !time.Now().Before(deadline) && isTimeoutError(err) {
		err = fmt.Errorf("%w: %w", errBodyResponseTimeout, err)
	}
	return n, err
}
