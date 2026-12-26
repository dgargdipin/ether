package playback

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

type audioTrialAccount struct {
	debrid.Provider
	torrents map[string]bool
	added    []string
}

func (p *audioTrialAccount) Find(_ context.Context, hash string) (string, error) {
	if p.torrents[hash] {
		return hash, nil
	}
	return "", nil
}

func (p *audioTrialAccount) Acquire(_ context.Context, req debrid.AcquireRequest) (*debrid.Acquired, error) {
	added := req.TorrentID == ""
	if added {
		p.torrents[req.InfoHash] = true
		p.added = append(p.added, req.InfoHash)
	}
	return &debrid.Acquired{
		TorrentID: req.InfoHash, Added: added,
		File: debrid.File{ID: "file", Path: "The.Signal.1999.mkv", Size: 8 << 20},
	}, nil
}

func (*audioTrialAccount) Link(context.Context, debrid.Handle) (debrid.DirectLink, error) {
	return debrid.DirectLink{URL: "https://media.example.test/the-signal"}, nil
}

func (p *audioTrialAccount) Remove(_ context.Context, id string) error {
	delete(p.torrents, id)
	return nil
}

type audioTrialResolver struct {
	*fakeResolver
	fetch func(context.Context, core.Release) ([]byte, error)
}

func (r audioTrialResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err == nil {
		res.NZB, err = r.fetch(ctx, res.Release)
	}
	return res, err
}

type audioTrialEngine struct{ *fakeEngine }

func (e audioTrialEngine) Open(ctx context.Context, id string, payload []byte) (core.MediaSource, error) {
	if _, err := debrid.DecodePayload(payload); err != nil {
		return nil, err
	}
	return e.fakeEngine.Open(ctx, id, []byte("nzb-"+id))
}

// Rejected ready trials stay on the account: the removal rule deletes only
// a just-failed uncached trial the add's record proves is its own.
func TestAudioSearchKeepsOneReadyTorrentAndRejectedTrials(t *testing.T) {
	const unrelated = "existing-account-item"
	var ids []string
	var releases []*fakeRelease
	var candidates []core.Release
	for i, suffix := range []string{"", ".WEB-DL", ".BluRay", ".DUAL", ".Dublado", ".MULTI"} {
		id := fmt.Sprintf("release-%d", i)
		name := "The.Signal.1999.1080p" + suffix + ".mkv"
		ids = append(ids, id)
		releases = append(releases, &fakeRelease{ID: id, Name: name, Size: 8 << 20, Duration: time.Hour})
		candidates = append(candidates, core.Release{ID: id, Name: name, InfoHash: fmt.Sprintf("%040x", i+1), Protocol: core.ProtocolTorrent})
	}
	h := newHarness(t, releases, ids, func(h *harness, _ *Options) {
		h.testEngine = audioTrialEngine{h.engine}
		h.nativeProbe = func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return &core.MediaInfo{Size: src.Size(), Duration: time.Hour, Container: "mkv", Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Language: "en"},
				{Index: 2, Type: "subtitle", Codec: "subrip", Language: "pt-BR"},
			}}, nil
		}
	})
	h.catalog.titles[movieKey].Language = "en"
	h.resolver.candidates = candidates
	account := &audioTrialAccount{torrents: map[string]bool{unrelated: true}}
	svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{
		{ID: "fixture", Kind: config.DebridRealDebrid, APIKey: "fixture-key", Enabled: true},
	}}, debrid.Options{NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) {
		return account, nil
	}})
	h.m.deps.Resolver = audioTrialResolver{h.resolver, svc.Acquire}
	h.m.deps.FetchNZB = svc.Acquire

	viewer := &core.User{ID: 2, AudioLanguages: []string{"pt-BR"}}
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), viewer, movieKey, defaultCaps("language-search"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.ID != ids[0] || ps.AudioFallback == nil ||
		ps.AudioFallback.Audio != 1 || ps.AudioFallback.Subtitle != 2 {
		t.Fatalf("selected %s with fallback tracks %+v", ps.Resolution.Release.ID, ps.AudioFallback)
	}
	if opened := h.engine.openCount(); opened > 3 {
		t.Fatalf("opened %d candidates, want at most 3", opened)
	}
	if !slices.Equal(account.added, []string{candidates[0].InfoHash, candidates[4].InfoHash, candidates[3].InfoHash}) {
		t.Fatalf("added %v, want the first release followed by Dublado and then DUAL", account.added)
	}
	if !maps.Equal(account.torrents, map[string]bool{unrelated: true, candidates[0].InfoHash: true, candidates[3].InfoHash: true, candidates[4].InfoHash: true}) {
		t.Fatalf("remaining torrents: %v", account.torrents)
	}
	for _, candidate := range []core.Release{candidates[3], candidates[4]} {
		if info, ok := h.m.CachedReleaseProbe(candidate); !ok || info.Streams[1].Language != "en" {
			t.Fatalf("missing rejected release's audio facts for %s", candidate.ID)
		}
	}
}
