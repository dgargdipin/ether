package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

type decoyIndexer struct {
	core.Indexer
	data []byte
}

func (d decoyIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) { return d.data, nil }

func TestNZBDecoySelection(t *testing.T) {
	const decoyRuntime = 213040 * time.Millisecond
	const episodeRuntime = 22 * time.Minute
	const obfuscated = "d41d8cd98f00b204e9800998ecf8427e"
	const movie = "Example.Movie.2026.mkv"
	const episode = "Example.Show.S01E02.mkv"
	for _, mode := range []string{"plain", "opaque", "rar", "pack", "retry", "fake"} {
		t.Run(mode, func(t *testing.T) {
			decoy := "Example.Movie.2026.1080p.mkv"
			want := movie
			data := decoyMKV(episodeRuntime, 2_000_000)
			files := map[string][]byte{}

			target := &core.ReleaseTarget{}
			name := "Example.Movie.2026"
			switch mode {
			case "plain":
				files[movie] = data
			case "opaque":
				files[obfuscated+".mkv"] = data
				want = obfuscated + ".mkv"
				target.MovieTitles, target.MovieYear = []string{"Example Movie"}, 2026
			case "retry":
				files[movie] = data
			case "fake":
				want = decoy
			case "rar":
				vols, err := archivetest.BuildRAR([]archivetest.RARFile{{Name: movie, Data: data}}, archivetest.RAROptions{Version: 5, VolumeSize: 500_000})
				if err != nil {
					t.Fatal(err)
				}
				for i, v := range vols {
					files[fmt.Sprintf("%s.part%02d.rar", obfuscated, i+1)] = v
				}
			case "pack":
				name = "Example.Show.S01.1080p.COMPLETE"
				decoy, want = "000.Short.Clip.mkv", episode
				files["Example.Show.S01E01.mkv"] = data
				files[episode] = data
				target.Season, target.Episode = 1, 2
			}
			decoySize := 100_000
			if mode == "retry" {
				decoySize = len(data) // plausible by size, and first in the posting
			}
			files[decoy] = decoyMKV(decoyRuntime, decoySize)
			srv := nntptest.Start(t, nntptest.Options{})
			post, err := srv.Post(files, 100_000, nntptest.PostOptions{Order: []string{decoy}})
			if err != nil {
				t.Fatal(err)
			}
			fetcher := usenet.New([]config.UsenetProvider{srv.Provider("fixture", 4)}, usenet.Options{
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), MinIdle: -1,
			})
			t.Cleanup(func() { _ = fetcher.Close() })
			e := stream.New(fetcher, newFakeCache(), stream.Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			t.Cleanup(func() { _ = e.Close() })
			if mode == "pack" {
				post.NZB = bytes.ReplaceAll(post.NZB, []byte(episode), []byte(obfuscated+".mkv"))
			}
			ix := debrid.NewIndexer(decoyIndexer{data: post.NZB}, nil)
			ix.SetPackNamer(e)
			rel := core.Release{ID: mode, Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolUsenet, Target: target}
			doc, err := ix.FetchNZB(t.Context(), rel)
			if err != nil {
				t.Fatal(err)
			}
			open := e.Open
			if mode == "pack" || mode == "retry" {
				// Playback can use the original vault record with the resolver's
				// episode or retry view. Keep its file indexes intact.
				original, err := nzb.Parse(post.NZB)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "pack" {
					original.Meta = map[string][]string{nzb.MetaEpisode: {(nzb.EpisodeHint{Season: 1, Episode: 2}).String()}}
				}
				rec := &vault.Record{NZB: original}
				open = func(ctx context.Context, id string, view []byte) (core.MediaSource, error) {
					return e.OpenRecordAlias(ctx, id, "vault:"+id, rec, view)
				}
			}
			src, err := open(t.Context(), mode, doc)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			info, err := transcode.ProbeSource(t.Context(), src, src.Size())
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("opened %q (%d bytes), probed %v", src.Name(), src.Size(), info.Duration)
			if mode == "retry" || mode == "fake" {
				if src.Name() != decoy || info.Duration != decoyRuntime {
					t.Fatalf("initial stream must be the %v decoy", decoyRuntime)
				}
				h := newHarness(t, nil, nil, func(h *harness, _ *Options) {
					h.testEngine = e
					h.nativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
						return transcode.ProbeSource(ctx, src, src.Size())
					}
				})
				h.m.deps.OpenResolution = func(ctx context.Context, res *core.Resolution) (core.MediaSource, error) {
					return open(ctx, res.Release.ID, res.NZB)
				}
				rejects := &runtimeRejectRecorder{Resolver: h.resolver}
				h.m.deps.Resolver = rejects
				title := &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Example Movie", Year: 2026, Runtime: episodeRuntime}
				s := newSession(mode, identity{userID: owner.ID, key: movieKey}, owner, defaultCaps(mode), title, "", h.clock.Now())
				defer s.stopCancel()
				defer s.sources.seal()
				g, err := h.m.openGeneration(withDeferredGenerationFills(t.Context()), s, &core.Resolution{Release: rel, NZB: doc}, nil)
				if mode == "fake" {
					if !errors.Is(err, core.ErrReleaseRejected) || rejects.rejected != rel.ID {
						t.Fatalf("decoy-only release must be rejected, got %v, rejected %q", err, rejects.rejected)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer h.m.dropGeneration(g)
				if g.src.Name() != want || g.infoSnapshot().Duration != episodeRuntime || rejects.rejected != "" || bytes.Equal(g.res.NZB, doc) {
					t.Fatalf("retry opened %q with runtime %v, rejected %q", g.src.Name(), g.infoSnapshot().Duration, rejects.rejected)
				}
				return
			}

			if src.Name() != want || info.Duration != episodeRuntime {
				t.Fatalf("wanted %q with runtime %v", want, episodeRuntime)
			}
		})
	}
}

// Minimal Matroska header with an AV1 track and a declared duration in ms.
func decoyMKV(duration time.Duration, size int) []byte {
	head := []byte{
		0x1a, 0x45, 0xdf, 0xa3, 0x8b, 0x42, 0x82, 0x88, 'm', 'a', 't', 'r', 'o', 's', 'k', 'a',
		0x18, 0x53, 0x80, 0x67, 0xff,
		0x15, 0x49, 0xa9, 0x66, 0x8b, 0x44, 0x89, 0x88,
	}
	head = binary.BigEndian.AppendUint64(head, math.Float64bits(float64(duration.Milliseconds())))
	head = append(head,
		0x16, 0x54, 0xae, 0x6b, 0xad, 0xae, 0xab,
		0xd7, 0x81, 1, 0x83, 0x81, 1, 0x86, 0x85, 'V', '_', 'A', 'V', '1',
		0x63, 0xa2, 0x84, 0x81, 0, 0, 0,
		0x23, 0xe3, 0x83, 0x84, 0x02, 0x62, 0x5a, 0x00,
		0xe0, 0x8d, 0xb0, 0x81, 128, 0xba, 0x81, 72,
		0x55, 0xb0, 0x84, 0x55, 0xba, 0x81, 1,
		0x1f, 0x43, 0xb6, 0x75, 0x80,
	)
	return append(head, make([]byte, size-len(head))...)
}
