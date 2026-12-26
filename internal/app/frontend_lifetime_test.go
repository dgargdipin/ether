package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type shutdownTestFrontend struct {
	calls *atomic.Int32
}

func (shutdownTestFrontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "plex", Name: "Plex"}
}

func (shutdownTestFrontend) Mount(context.Context, frontend.Host) (frontend.Instance, error) {
	return nil, errors.New("unused")
}

func (f shutdownTestFrontend) Shutdown(context.Context) error {
	f.calls.Add(1)
	return nil
}

func TestFrontendPartialRuntimeCloseIsSingleOwner(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var watch, artwork, server, meta atomic.Int32
	reg := frontend.NewRegistry(nil)
	if err := reg.Register(shutdownTestFrontend{calls: &server}); err != nil {
		t.Fatal(err)
	}
	a := &App{plexMetaClose: func() { meta.Add(1) }}
	r := &frontendRuntime{app: a, registry: reg, ctx: ctx, cancel: cancel, stateUnsub: func() { watch.Add(1) }, artworkWait: func() { artwork.Add(1) }}
	r.close()
	r.close()
	if ctx.Err() == nil || watch.Load() != 1 || artwork.Load() != 1 || server.Load() != 1 || meta.Load() != 1 || a.plexMetaClose != nil {
		t.Fatalf("close counts %d %d %d %d ctx=%v", watch.Load(), artwork.Load(), server.Load(), meta.Load(), ctx.Err())
	}
}

func TestPlexFactoryCancellationUnderConstructionLock(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	f := plex.NewFrontend()
	f.NewServer = func() (*plex.Server, error) {
		close(started)
		<-release
		return nil, errors.New("aborted")
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := f.Mount(context.Background(), frontend.Host{})
		firstDone <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() {
		_, err := f.Mount(ctx, frontend.Host{})
		secondDone <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	close(release)
	<-firstDone
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled construction blocked")
	}
	if f.HasRetainedServer() {
		t.Fatal("cancelled construction published a server")
	}
}

func TestNeutralServerLibrariesMatchPlexIncludingSpike(t *testing.T) {
	for _, spike := range []bool{false, true} {
		cfg := config.Config{}
		cfg.Spike.Enabled = spike
		deps := plex.Deps{
			Host: frontend.Host{
				Sessions:   sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{}),
				HostConfig: func() config.Config { return cfg },
			},
			DisableEnrichment: true,
		}
		server := plex.NewServer(deps)
		got, want := serverLibraries(cfg.Spike.Enabled), server.LibrarySections()
		_ = server.Close()
		if len(got) != len(want) {
			t.Fatalf("spike=%v library count %d want %d", spike, len(got), len(want))
		}
		for i := range got {
			if got[i].ID != want[i].ID || got[i].Type != want[i].Type || got[i].Name != want[i].Title {
				t.Fatalf("library ordering/identity mismatch: %+v %+v", got, want)
			}
		}
		visibility := experienceVisibility(nil, nil, nil, nil, got)
		for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode, core.MediaType("unknown")} {
			wantType := core.TypeMovie
			if kind == core.TypeShow || kind == core.TypeSeason || kind == core.TypeEpisode {
				wantType = core.TypeShow
			}
			wantID, wantOK := 0, false
			for _, section := range want {
				if section.Type == wantType {
					wantID, wantOK = section.ID, true
					break
				}
			}
			if id, ok := visibility.SectionFor(kind); id != wantID || ok != wantOK {
				t.Fatalf("spike=%v kind=%s id=%d/%v want=%d/%v", spike, kind, id, ok, wantID, wantOK)
			}
		}
	}
}
