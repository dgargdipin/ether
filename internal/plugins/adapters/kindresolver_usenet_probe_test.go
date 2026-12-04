package adapters

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

type probeTestCatalog struct{ core.Catalog }
type probeTestTranscoder struct{ core.Transcoder }

type unreadableProbeSource struct{ kindstream.ByteSource }

func (unreadableProbeSource) ReadAt([]byte, int64) (int, error) {
	return 0, errors.New("duration verification must use the persisted probe")
}

func TestUsenetCheckProbeWarmsOpenDurationVerification(t *testing.T) {
	if os.Getenv("ETHER_TEST_USENET_PROBE") != "1" {
		t.Skip("set ETHER_TEST_USENET_PROBE=1 to run the NNTP and durable playback probe test")
	}
	ctx := t.Context()
	original, err := os.ReadFile("../../transcode/testdata/nativeprobe/hevc_hdr10_eac3_ac3_moovtail.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Keep the sample offsets intact and move moov beyond the initial
	// header read so it has to be fetched from different NNTP articles.
	moov := bytes.Index(original, []byte("moov")) - 4
	mdat := bytes.Index(original, []byte("mdat")) - 4
	if mdat < 0 || moov <= mdat {
		t.Fatal("expected mdat before moov in fixture")
	}
	padding := make([]byte, 1<<20)
	data := bytes.Join([][]byte{original[:moov], padding, original[moov:]}, nil)
	binary.BigEndian.PutUint32(data[mdat:], uint32(moov-mdat+len(padding)))
	server := nntptest.Start(t, nntptest.Options{})
	post, err := server.Post(map[string][]byte{"movie.mp4": data}, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := usenet.New([]config.UsenetProvider{server.Provider("test", 4)}, usenet.Options{})
	t.Cleanup(func() { _ = fetcher.Close() })
	streamEngine := stream.New(fetcher, nil, stream.Options{}, nil)
	t.Cleanup(func() { _ = streamEngine.Close() })
	engine := debrid.NewEngine(nil, debrid.EngineOptions{Inner: (&StreamSources{}).WrapEngine(streamEngine)})
	t.Cleanup(func() { _ = engine.Close() })
	const ref = "test-nzb-ref"
	indexer := &stubUsenetIndexer{fetchFn: func(context.Context, core.Release) ([]byte, error) {
		return post.NZB, nil
	}}

	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Defaults(t.TempDir())
	newPlayback := func() *playback.Manager {
		pb, err := playback.New(playback.Deps{
			DB: db, Engine: engine, Resolver: resolver.New(nil, nil, nil, cfg, resolver.Options{}),
			Catalog: &probeTestCatalog{}, Transcoder: &probeTestTranscoder{},
			SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
		}, cfg, playback.Options{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pb.Close() })
		return pb
	}
	kr := NewKindResolver(KindResolverDeps{Indexer: indexer, Engine: engine, ProbeCache: newPlayback()})
	t.Cleanup(kr.Close)
	const pluginID = "p.probe"
	query := core.SourceQuery{Kind: "usenet_check", NZBRef: ref, Probe: true}
	limited := core.WithBackgroundBudget(ctx, func(ctx context.Context, resource, _ string, n int64) error {
		if core.MeteredUsenetBody(ctx) && resource == "bytes" && n > 0 {
			return core.ErrBudgetExhausted
		}
		return nil
	})
	candidates, err := kr.ResolveSources(limited, pluginID, query)
	if err != nil || len(candidates) != 1 || candidates[0].UsenetCheck == nil {
		t.Fatalf("budgeted usenet_check: %+v, %v", candidates, err)
	}
	if verdict := candidates[0].UsenetCheck; !verdict.Available || verdict.Probe != nil || verdict.ProbeError != "budget_exhausted" {
		t.Fatalf("expected available verdict with exhausted probe budget, got %+v", verdict)
	}

	candidates, err = kr.ResolveSources(ctx, pluginID, query)
	if err != nil || len(candidates) != 1 || candidates[0].UsenetCheck == nil {
		t.Fatalf("usenet_check: %+v, %v", candidates, err)
	}
	verdict := candidates[0].UsenetCheck
	if !verdict.Available || verdict.Probe == nil || verdict.Probe.DurationSec <= 0 || verdict.Probe.Width == 0 || verdict.Probe.SizeBytes != int64(len(data)) {
		t.Fatalf("expected passing verdict and measured container facts, got %+v", verdict)
	}

	// A fresh manager reads release_probes from the database. A deliberately
	// wrong declared duration proves open-time verification used those facts.
	play := NewKindResolver(KindResolverDeps{Indexer: indexer, Engine: engine, ProbeCache: newPlayback()})
	t.Cleanup(play.Close)
	var articleFetched atomic.Bool
	server.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" || cmd == "STAT" {
			articleFetched.Store(true)
			return nntptest.Fault{Code: 430, Text: "article reads disabled after check"}
		}
		return nntptest.Fault{}
	})
	src := core.PlayableSource{
		Pattern: "release", Release: &core.ReleaseHint{NZBURL: core.PluginNZBRefPrefix + ref},
		DurationSec: verdict.Probe.DurationSec + 60, DurationToleranceSec: 1,
	}
	_, err = kindstream.Open(ctx, src, kindstream.Deps{
		OpenRelease: play.openRelease,
		ProbeMedia: func(ctx context.Context, src core.PlayableSource, bs kindstream.ByteSource) (*core.MediaInfo, error) {
			return play.probeOpenByteSource(ctx, pluginID, src, "", unreadableProbeSource{bs})
		},
	})
	if !errors.Is(err, kindstream.ErrDurationMismatch) {
		t.Fatalf("expected cached duration to reject mismatched source, got %v", err)
	}
	if articleFetched.Load() {
		t.Fatal("open fetched an article after usenet_check")
	}
}
