package plugins

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	byteSourceReadPath = "/ether/v1/bytes/read"
	byteSourceIdle     = time.Minute
	MaxByteSourceChunk = 128 << 10
)

type byteSourceContextKey struct{}

func playbackSocketRevoked(ctx context.Context, grants Grants) bool {
	scope, _ := ctx.Value(tcpScopeKey{}).(*tcpScope)
	return scope != nil && scope.playback != nil && grants.revoked("tcp.playback")
}

type byteSourceSession struct {
	plugin   string
	limit    int64
	used     atomic.Int64
	gate     chan struct{} // Serializes guest calls sharing a protocol connection.
	lifetime context.Context
	mu       sync.Mutex
	runtime  *hostedRuntime
	scope    *tcpScope
	timer    *time.Timer
	closed   bool
}

func (s *tcpScope) admits(access tcpAccess, address string) bool {
	return s.playback == nil || access.permission.Playback && operatorTCPApproved(access.operatorHosts, address)
}

func (s *tcpScope) bytesLeft() int64 {
	if s.playback != nil {
		return max(0, s.playback.limit-s.playback.used.Load())
	}
	return 4*maxTCPBytes - s.bytes
}

func (s *tcpScope) recordBytes(n int) {
	if s.playback != nil {
		s.playback.used.Add(int64(n))
	} else {
		s.bytes += int64(n)
	}
}

func (h *host) reserveScopedTCPBytes(s *tcpScope, requested, minimum int) (int, func(int)) {
	if s.playback == nil {
		return h.reserveTCPBytes(s.ctx, requested, minimum)
	}
	if requested < minimum || s.ctx.Err() != nil {
		return 0, nil
	}
	return requested, func(int) {}
}

// byteSourceScope runs with the session lock held. It belongs to one hosted
// runtime generation and cannot transfer a live connection to a new guest.
func (r *hostedRuntime) byteSourceScope(s *byteSourceSession) (*tcpScope, error) {
	if s.runtime != nil && s.runtime != r {
		return nil, ErrDisabled
	}
	if s.scope != nil {
		if s.scope.ctx.Err() != nil {
			return nil, ErrDisabled
		}
		return s.scope, nil
	}
	r.tcpMu.Lock()
	defer r.tcpMu.Unlock()
	if r.lifetime.Err() != nil {
		return nil, ErrDisabled
	}
	ctx, cancel := context.WithCancel(r.lifetime)
	s.scope = &tcpScope{ctx: ctx, cancel: cancel, playback: s, sockets: make(map[int]*tcpSocket)}
	s.runtime = r
	if r.scopes == nil {
		r.scopes = make(map[*tcpScope]struct{})
	}
	r.scopes[s.scope] = struct{}{}
	return s.scope, nil
}

func (s *byteSourceSession) dropScope() {
	if s.scope == nil {
		return
	}
	scope := s.scope
	s.scope = nil
	scope.closeAll()
	s.runtime.tcpMu.Lock()
	delete(s.runtime.scopes, scope)
	s.runtime.tcpMu.Unlock()
}

// OpenByteSource provides a scoped range callback for a source already
// selected by the playback pipeline. No plugin-supplied ID can select a scope.
func (m *Manager) OpenByteSource(ctx context.Context, pluginID, ref string, size int64) (
	func(context.Context, int64, int) ([]byte, error), func(), error,
) {
	const overhead = 64 << 20
	if size <= 0 || size >= 1<<53 || ref == "" || len(ref) > 8192 || localLaunchPrefetch(ctx) {
		return nil, nil, ErrPermissionDenied
	}
	h := &host{m: m, plugin: pluginID}
	r, g, err := h.record(ctx)
	if err != nil || r.Shadow || !m.effectiveRecord(r).Enabled || r.Manifest.RuntimeKind() != "hosted" ||
		!declaresOperatorTCP(r.Manifest) || !r.Manifest.Ether.Permissions.TCP.Playback || g.revoked("tcp") || g.revoked("tcp.playback") || g.revoked("network") {
		return nil, nil, ErrPermissionDenied
	}
	lifetime, cancelSession := context.WithCancel(context.Background())
	s := &byteSourceSession{plugin: pluginID, limit: size*4 + overhead, gate: make(chan struct{}, 1), lifetime: lifetime}
	read := func(ctx context.Context, offset int64, length int) ([]byte, error) {
		if length < 1 || length > MaxByteSourceChunk || offset < 0 || offset > size-int64(length) {
			return nil, ErrPermissionDenied
		}
		select {
		case s.gate <- struct{}{}:
			defer func() { <-s.gate }()
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.lifetime.Done():
			return nil, context.Canceled
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || ctx.Err() != nil || s.lifetime.Err() != nil {
			return nil, context.Canceled
		}
		if s.timer != nil {
			s.timer.Stop()
			s.timer = nil
		}
		r, g, err := h.record(ctx)
		if err != nil || r.Shadow || !m.effectiveRecord(r).Enabled || !declaresOperatorTCP(r.Manifest) ||
			!r.Manifest.Ether.Permissions.TCP.Playback || g.revoked("network") || g.revoked("tcp") || g.revoked("tcp.playback") {
			s.dropScope()
			return nil, ErrPermissionDenied
		}
		defer func() {
			if s.scope == nil || s.closed {
				return
			}
			var timer *time.Timer
			timer = time.AfterFunc(byteSourceIdle, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.timer == timer {
					s.dropScope()
					s.timer = nil
				}
			})
			s.timer = timer
		}()
		payload, _ := json.Marshal(struct {
			Ref    string `json:"ref"`
			Offset int64  `json:"offset"`
			Length int    `json:"length"`
		}{ref, offset, length})
		ctx, cancel := context.WithCancel(context.WithValue(ctx, byteSourceContextKey{}, s))
		stop := context.AfterFunc(s.lifetime, cancel)
		defer cancel()
		defer stop()
		response, err := m.Call(ctx, pluginID, Request{Method: "POST", Path: byteSourceReadPath, Body: payload})
		if err != nil || response.Status != 200 {
			s.dropScope()
			if err != nil {
				return nil, err
			}
			var failure struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(response.Body, &failure) == nil && failure.Error.Message != "" && len(failure.Error.Message) <= 256 {
				return nil, errors.New(m.store.redactKnown(ctx, pluginID, failure.Error.Message))
			}
			return nil, errors.New("the plugin could not read this file")
		}
		var data struct {
			Base64 string `json:"base64"`
		}
		if json.Unmarshal(response.Body, &data) != nil || len(data.Base64) != base64.StdEncoding.EncodedLen(length) {
			s.dropScope()
			return nil, errors.New("the plugin returned an incomplete file range")
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(data.Base64)
		if err != nil || len(decoded) != length {
			s.dropScope()
			return nil, errors.New("the plugin returned an invalid file range")
		}
		return decoded, nil
	}
	close := func() {
		cancelSession()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = true
		if s.timer != nil {
			s.timer.Stop()
			s.timer = nil
		}
		s.dropScope()
	}
	return read, close, nil
}
