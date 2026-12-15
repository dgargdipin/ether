package debrid

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestMediaGrantsForSharedAddressSpace(t *testing.T) {
	const origin = "http://100.99.0.7:8080"
	const target = origin + "/media"
	const otherPort = "http://100.99.0.7:8081/media"

	svc := NewService(config.Debrid{Providers: []config.DebridProvider{{
		ID: "proxy", Kind: config.DebridDebridge, Enabled: true, APIKey: "fixture", BaseURL: origin,
	}}}, Options{})
	defer svc.Close()
	engine := &Engine{svc: svc}

	dialReached := errors.New("fixture dial reached")
	guard := &safefetch.Guard{Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, dialReached
	}}
	client := guard.Client(&http.Client{})
	ctx := t.Context()
	hosts := safefetch.WithTrustedHosts(ctx, []string{"100.99.0.7:8080"})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		url  string
		want error
	}{
		{"ungranted", ctx, target, safefetch.ErrBlocked},
		{"configured provider", engine.providerMediaContext(ctx, "proxy", target), target, dialReached},
		{"configured provider wrong port", engine.providerMediaContext(ctx, "proxy", otherPort), otherPort, safefetch.ErrBlocked},
		{"trusted host", engine.providerMediaContext(hosts, "missing", target), target, dialReached},
		{"trusted host wrong port", hosts, otherPort, safefetch.ErrBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(tc.ctx, http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Do(req); !errors.Is(err, tc.want) {
				t.Fatalf("request error = %v, want %v", err, tc.want)
			}
		})
	}
	t.Run("add-on preserves explicit trusted origin", func(t *testing.T) {
		req, err := http.NewRequestWithContext(safefetch.WithTrustedOrigin(ctx, origin), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(prepareDirect(req, Payload{Link: target})); !errors.Is(err, dialReached) {
			t.Fatalf("request error = %v, want %v", err, dialReached)
		}
	})
}
