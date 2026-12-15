package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"
)

var ErrInvalidPairingInput = errors.New("plugins: invalid pairing input")

const (
	FrontendPairingPath = "/.pairing"
	HeaderPairingToken  = "X-Ether-Pairing-Token"
	PairingInitiate     = "frontend.quickConnect.initiate"
	PairingPoll         = "frontend.quickConnect.poll"
	PairingExchange     = "frontend.exchangeCode"
)

type FrontendPairingCall func(context.Context, string, json.RawMessage) (any, error)

type frontendPairingKey struct{}
type frontendPublicKey struct{}

func WithFrontendPublic(ctx context.Context) context.Context {
	return context.WithValue(ctx, frontendPublicKey{}, true)
}

func isFrontendPublic(ctx context.Context) bool {
	public, _ := ctx.Value(frontendPublicKey{}).(bool)
	return public
}

func WithFrontendPairing(ctx context.Context, call FrontendPairingCall) context.Context {
	var spent atomic.Bool
	return context.WithValue(ctx, frontendPairingKey{}, FrontendPairingCall(func(ctx context.Context, operation string, arg json.RawMessage) (any, error) {
		switch operation {
		case PairingInitiate, PairingPoll, PairingExchange:
		default:
			return nil, ErrPermissionDenied
		}
		if !spent.CompareAndSwap(false, true) {
			return nil, ErrPermissionDenied
		}
		return call(ctx, operation, arg)
	}))
}

func frontendPairingFromContext(ctx context.Context) FrontendPairingCall {
	call, _ := ctx.Value(frontendPairingKey{}).(FrontendPairingCall)
	return call
}

func (m *Manager) CallFrontendPairing(ctx context.Context, pluginID, token, operation string, arg json.RawMessage) (any, error) {
	m.adapterViewerMu.Lock()
	grant := m.adapterViewerTokens[token]
	m.adapterViewerMu.Unlock()
	now := time.Now()
	if m.now != nil {
		now = m.now()
	}
	if token == "" || grant.pluginID != pluginID || grant.pairing == nil || !now.Before(grant.expires) {
		return nil, ErrPermissionDenied
	}
	return grant.pairing(ctx, operation, arg)
}
