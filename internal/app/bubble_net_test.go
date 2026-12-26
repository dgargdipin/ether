package app

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"
)

// bubbleNet is an in-memory network for a server run inside a
// testing/synctest bubble. A socket wait is not a durable block, so a real
// listener stops the bubble's clock; these listeners and connections wait
// on channels instead (net.Pipe).
type bubbleNet struct {
	mu        sync.Mutex
	next      int
	listeners map[string]*bubbleListener
}

func newBubbleNet() *bubbleNet {
	return &bubbleNet{next: 40000, listeners: map[string]*bubbleListener{}}
}

func (n *bubbleNet) Listen(network, address string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	p, _ := strconv.Atoi(port)
	if p == 0 {
		n.next++
		p = n.next
	}
	addr := &net.TCPAddr{IP: net.ParseIP(host), Port: p}
	key := addr.String()
	if _, taken := n.listeners[key]; taken {
		return nil, fmt.Errorf("listen %s: address already in use", key)
	}
	l := &bubbleListener{net: n, addr: addr, conns: make(chan net.Conn), done: make(chan struct{})}
	n.listeners[key] = l
	return l, nil
}

func (n *bubbleNet) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	n.mu.Lock()
	l := n.listeners[net.JoinHostPort(host, port)]
	n.mu.Unlock()
	if l == nil {
		return nil, fmt.Errorf("dial %s: connection refused", address)
	}
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, fmt.Errorf("dial %s: connection refused", address)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type bubbleListener struct {
	net   *bubbleNet
	addr  *net.TCPAddr
	conns chan net.Conn
	once  sync.Once
	done  chan struct{}
}

func (l *bubbleListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *bubbleListener) Close() error {
	l.once.Do(func() {
		close(l.done)
		l.net.mu.Lock()
		delete(l.net.listeners, l.addr.String())
		l.net.mu.Unlock()
	})
	return nil
}

func (l *bubbleListener) Addr() net.Addr { return l.addr }

// ListenPacket stands in for a LAN discovery socket that never hears a
// query.
func (n *bubbleNet) ListenPacket() (net.PacketConn, error) {
	return &bubblePacketConn{done: make(chan struct{})}, nil
}

type bubblePacketConn struct {
	once sync.Once
	done chan struct{}
}

func (c *bubblePacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.done
	return 0, nil, net.ErrClosed
}
func (c *bubblePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (c *bubblePacketConn) Close() error                              { c.once.Do(func() { close(c.done) }); return nil }
func (c *bubblePacketConn) LocalAddr() net.Addr                       { return &net.UDPAddr{IP: net.IPv4zero, Port: 7359} }
func (c *bubblePacketConn) SetDeadline(time.Time) error               { return nil }
func (c *bubblePacketConn) SetReadDeadline(time.Time) error           { return nil }
func (c *bubblePacketConn) SetWriteDeadline(time.Time) error          { return nil }
