package remote

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepNoTunnel(t *testing.T) {
	r := &tunnelRuntime{server: &TunnelServer{}}
	if _, err := r.CallStream(core.WithKeptBackground(t.Context()), Request{}); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Error("stream", err)
	}
	_, err := r.Call(core.WithKeptBackground(t.Context()), Request{})
	if !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatal("attempted to use shared tunnel", err)
	}
}
