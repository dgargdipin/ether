package app

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// listenerKeeper keeps the dedicated client ports (Jellyfin, Emby, Silo,
// Vela, plugin protocols) bound while a database move's switch replaces the
// App in place. The front door's own ports never close; these belong to
// the App, which closes them when it stops. While the keeper keeps, a
// closing App parks each socket instead of closing it, and the next App's
// listener on the same protocol and address takes it back. Meanwhile new
// connections wait in the kernel's accept queue, and the next App starts
// accepting them only once it is ready (open), so a client sees a pause
// and never a refused connection.
type listenerKeeper struct {
	mu      sync.Mutex
	keeping bool
	// ready is closed while sockets may accept; keep replaces it.
	ready  chan struct{}
	parked map[string]net.Listener
}

func newListenerKeeper() *listenerKeeper {
	ready := make(chan struct{})
	close(ready)
	return &listenerKeeper{ready: ready, parked: map[string]net.Listener{}}
}

func keptKey(id frontend.Protocol, address string) string { return string(id) + "\x00" + address }

// keep starts parking sockets that close, and holds back accepting.
func (k *listenerKeeper) keep() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keeping {
		return
	}
	k.keeping = true
	k.ready = make(chan struct{})
}

// open lets every socket accept again and closes the parked sockets no
// listener took back (a protocol the next App does not serve).
func (k *listenerKeeper) open() {
	k.mu.Lock()
	if !k.keeping {
		k.mu.Unlock()
		return
	}
	k.keeping = false
	close(k.ready)
	parked := k.parked
	k.parked = map[string]net.Listener{}
	k.mu.Unlock()
	for _, ln := range parked {
		_ = ln.Close()
	}
}

// listen returns the parked socket for id at address, or binds one.
func (k *listenerKeeper) listen(id frontend.Protocol, address string, bind func() (net.Listener, error)) (net.Listener, error) {
	key := keptKey(id, address)
	k.mu.Lock()
	ln, ok := k.parked[key]
	delete(k.parked, key)
	k.mu.Unlock()
	if ok {
		if d, isTCP := ln.(deadliner); isTCP {
			_ = d.SetDeadline(time.Time{})
		}
	} else {
		var err error
		if ln, err = bind(); err != nil {
			return nil, err
		}
	}
	return &keptListener{Listener: ln, keeper: k, key: key, done: make(chan struct{})}, nil
}

func (k *listenerKeeper) waitReady() <-chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ready
}

// park takes a closing socket while keeping. It reports false when the
// socket should simply close.
func (k *listenerKeeper) park(key string, ln net.Listener) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.keeping {
		return false
	}
	if _, taken := k.parked[key]; taken {
		return false
	}
	k.parked[key] = ln
	return true
}

// keptListener is one App's use of a kept socket.
type keptListener struct {
	net.Listener
	keeper *listenerKeeper
	key    string
	closed atomic.Bool
	done   chan struct{}
}

type deadliner interface{ SetDeadline(time.Time) error }

func (l *keptListener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.keeper.waitReady():
		case <-l.done:
			return nil, net.ErrClosed
		}
		c, err := l.Listener.Accept()
		if l.closed.Load() {
			// Parked while accepting: the deadline Close set woke it.
			if c != nil {
				_ = c.Close()
			}
			return nil, net.ErrClosed
		}
		var timeout net.Error
		if err != nil && errors.As(err, &timeout) && timeout.Timeout() {
			continue
		}
		return c, err
	}
}

// Close parks the socket while the keeper keeps, else closes it. A parked
// socket's blocked Accept is woken at once by a deadline in the past, which
// the next App clears when it takes the socket.
func (l *keptListener) Close() error {
	if !l.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(l.done)
	if l.keeper.park(l.key, l.Listener) {
		if d, ok := l.Listener.(deadliner); ok {
			_ = d.SetDeadline(time.Now())
		}
		return nil
	}
	return l.Listener.Close()
}
