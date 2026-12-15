package adapters_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/remote"
	"github.com/braedonsaunders/ether/internal/plugins/remotetest"
	"github.com/braedonsaunders/ether/internal/safefetch"
	etherplugin "github.com/braedonsaunders/ether/sdk/go"
)

func TestRemoteKindResolveRetriesIncompleteSourceLookup(t *testing.T) {
	for _, tc := range []struct{ name, first string }{
		{"source HTTP 500", "fail"},
		{"source reported incomplete", partialAnswer(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPartialKindEnvWithRuntime(t, 0, func(p *partialKindEnv) plugins.RuntimeFactory {
				return remotePartialKindFactory(t, p)
			})
			src := &scriptedSource{bodies: []string{tc.first, partialAnswer(false, "r1")}}
			installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			viewer := &core.Viewer{ID: 1, IsOwner: true}
			if _, err := p.kr.KindVersions(ctx, viewer, p.item.Key, nil, true); !errors.Is(err, core.ErrPreparing) {
				t.Fatalf("first KindVersions: got %v, want ErrPreparing", err)
			}
			var rows int
			if err := p.h.db.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM plugin_resolutions WHERE item_ref = ?", p.item.Ref.String(),
			).Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("incomplete lookup left %d resolution rows, err %v, want none", rows, err)
			}
			versions, err := p.kr.KindVersions(ctx, viewer, p.item.Key, nil, true)
			if err != nil || len(versions) != 2 {
				t.Fatalf("retry KindVersions: got %d versions, err %v, want Auto and the recovered source", len(versions), err)
			}
			if kind, source := p.resolves.Load(), src.asked.Load(); kind != 2 || source != 2 {
				t.Fatalf("kind resolved %d times, source searched %d times, want 2 each", kind, source)
			}
		})
	}
}

func remotePartialKindFactory(t *testing.T, p *partialKindEnv) plugins.RuntimeFactory {
	t.Helper()
	const baseURL = "http://192.0.2.10"
	const credential = "test-plugin-credential"
	listener := &callbackPipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	transport := &http.Transport{DialContext: listener.dial}
	t.Cleanup(transport.CloseIdleConnections)
	factory := &remote.Factory{
		Guard:      &safefetch.Guard{Dial: listener.dial},
		TrustedLAN: func(string) bool { return true },
	}
	host := remote.NewHostHandler(remote.HostOptions{
		Host:                   remote.HostAdapter{HostFor: p.h.mgr.HostFor},
		Auth:                   remotetest.Credentials{credential: partialKindPlugin},
		ResolveCallbackContext: factory.ResolveCallbackContext,
	})
	mux := http.NewServeMux()
	host.Mount(mux)
	sidecar := etherplugin.New(etherplugin.Definition{
		RemoteHostOptions: etherplugin.RemoteHostOptions{
			BaseURL: baseURL, Credential: credential, HTTPClient: &http.Client{Transport: transport},
		},
	})
	sidecar.OnResolve("recordings", remotePartialResolver{env: p})
	mux.Handle("/", sidecar)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: plugins.ResolverTotal}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = listener.Close()
		_ = server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			t.Errorf("pipe HTTP server: %v", err)
		}
	})
	open := factory.RuntimeFactory()
	return func(inst plugins.Installed) (plugins.Runtime, error) {
		inst.SourceURL = baseURL
		return open(inst)
	}
}

type remotePartialResolver struct{ env *partialKindEnv }

func (r remotePartialResolver) Resolve(ctx *etherplugin.Context, _ etherplugin.KindResolveRequest) (etherplugin.KindResolveResponse, error) {
	r.env.resolves.Add(1)
	result, err := ctx.ResolveSourcesWithResult(etherplugin.SourceQuery{
		Kind: "indexer_search", Query: partialQuery, Category: "3000",
	})
	if err != nil {
		return etherplugin.KindResolveResponse{}, err
	}
	sources := make([]etherplugin.PlayableSource, 0, len(result.Candidates))
	for i, candidate := range result.Candidates {
		sources = append(sources, etherplugin.PlayableSource{
			ID: candidate.Title, Pattern: "range", MIME: "video/mp4", Size: 13,
			URL: fmt.Sprintf("https://media.example/%d.mp4", i),
		})
	}
	return etherplugin.KindResolveResponse{Sources: sources}, nil
}

// callbackPipeListener exercises HTTP with real request contexts and no sockets.
type callbackPipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *callbackPipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *callbackPipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *callbackPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *callbackPipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}
