package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// blockedLinkProvider adds a torrent whose link the provider then blocks.
type blockedLinkProvider struct {
	*fakeProvider
	maybeHeld bool
	linkOK    bool // the link works, so the add can lose a Play
	mu        sync.Mutex
	removed   []string
}

func (p *blockedLinkProvider) Acquire(context.Context, AcquireRequest) (*Acquired, error) {
	return &Acquired{TorrentID: "T1", File: File{ID: "1", Path: "Movie.2024.mkv", Size: 1 << 20}, Added: true, maybeHeld: p.maybeHeld}, nil
}

func (p *blockedLinkProvider) Link(ctx context.Context, h Handle) (DirectLink, error) {
	if p.linkOK {
		return p.fakeProvider.Link(ctx, h)
	}
	return DirectLink{}, ErrBlocked
}

func (p *blockedLinkProvider) Remove(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, id)
	return nil
}

// A blocked link no longer removes even the torrent the add made (the
// removal rule deletes only a just-failed uncached trial), nor one the add
// may have found already on the account.
func TestBlockedLinkKeepsPossiblyHeldTorrent(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("maybeHeld=%t", held), func(t *testing.T) {
			p := &blockedLinkProvider{fakeProvider: newFakeProvider("debridlink", nil, nil), maybeHeld: held}
			cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "dl", Kind: "debridlink", APIKey: "k", Enabled: true}}}
			svc := NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
			if _, err := svc.Acquire(context.Background(), torrentRelease("blocked")); !errors.Is(err, ErrBlocked) {
				t.Fatalf("acquire err = %v, want blocked", err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.removed) != 0 {
				t.Fatalf("removed %v, want none", p.removed)
			}
		})
	}
}

// Inside a Play, an add that loses the selection, or whose link is blocked,
// is no longer removed as a rejected trial, whoever made it (removal rule).
func TestPlayTrialKeepsPossiblyHeldTorrent(t *testing.T) {
	for _, linkOK := range []bool{true, false} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("linkOK=%t/maybeHeld=%t", linkOK, held), func(t *testing.T) {
				media := newMediaServer(t, 4096)
				p := &blockedLinkProvider{fakeProvider: newFakeProvider("torbox", media, nil), maybeHeld: held, linkOK: linkOK}
				p.torrents[testHash] = "T1"
				cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "tb", Kind: "torbox", APIKey: "k", Enabled: true}}}
				svc := NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
					NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
				ctx, finish := TrackPlayTrials(context.Background())
				_, err := svc.Acquire(ctx, torrentRelease("trial"))
				if linkOK != (err == nil) {
					t.Fatalf("acquire err = %v", err)
				}
				finish(nil, nil) // another candidate won
				p.mu.Lock()
				defer p.mu.Unlock()
				if len(p.removed) != 0 {
					t.Fatalf("removed %v, want none", p.removed)
				}
			})
		}
	}
}
