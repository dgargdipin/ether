package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
)

// slowArticleFetcher serves in-memory articles. Once armed, the gated
// article arrives slowly: a little of it each second, as from a slow
// provider, reported through the fetch's source progress.
type slowArticleFetcher struct {
	mu       sync.Mutex
	articles map[string]slowArticle
	calls    map[string]int

	gate    string
	armed   atomic.Bool
	entered chan struct{}
	ticks   int
}

type slowArticle struct {
	data []byte
	part core.ArticlePart
}

func (f *slowArticleFetcher) Body(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, error) {
	b, _, err := f.BodyPart(ctx, id, groups, prio)
	return b, err
}

func (f *slowArticleFetcher) BodyPart(ctx context.Context, id string, _ []string, _ core.Priority) ([]byte, core.ArticlePart, error) {
	f.mu.Lock()
	f.calls[id]++
	a, ok := f.articles[id]
	f.mu.Unlock()
	if !ok {
		return nil, core.ArticlePart{}, fmt.Errorf("<%s>: %w", id, core.ErrArticleMissing)
	}
	if id == f.gate && f.armed.Load() {
		f.entered <- struct{}{}
		progress := core.SourceProgressFrom(ctx)
		for range f.ticks {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return nil, core.ArticlePart{}, ctx.Err()
			}
			if progress != nil && progress.Received != nil {
				progress.Received(len(a.data) / (f.ticks + 1))
			}
		}
	}
	return bytes.Clone(a.data), a.part, nil
}

func (f *slowArticleFetcher) Stat(context.Context, string) (bool, error) { return true, nil }

type listedFile struct {
	name string
	data []byte
}

// listing posts files to f once and returns an NZB listing them in order.
func (f *slowArticleFetcher) listing(partSize int, files ...listedFile) []byte {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(`<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><head><meta type="title">test</meta></head>` + "\n")
	for fi, file := range files {
		parts := (len(file.data) + partSize - 1) / partSize
		fmt.Fprintf(&sb, `<file poster="t@test" date="1700000000" subject="[%d/%d] - &quot;%s&quot; yEnc (1/%d)"><groups><group>alt.binaries.test</group></groups><segments>`, fi+1, len(files), file.name, parts)
		for n := 1; n <= parts; n++ {
			off := (n - 1) * partSize
			end := min(off+partSize, len(file.data))
			id := fmt.Sprintf("%s.p%d@ether.test", file.name, n)
			f.mu.Lock()
			f.articles[id] = slowArticle{
				data: file.data[off:end],
				part: core.ArticlePart{Name: file.name, FileSize: int64(len(file.data)), Part: n, Total: parts, Begin: int64(off) + 1, End: int64(end)},
			}
			f.mu.Unlock()
			fmt.Fprintf(&sb, `<segment bytes="%d" number="%d">%s</segment>`, end-off+400, n, id)
		}
		sb.WriteString("</segments></file>\n")
	}
	sb.WriteString("</nzb>\n")
	return []byte(sb.String())
}

// Two viewers start one episode from two indexers' listings of the same
// posting. Viewer B's read joins viewer A's fetch of an article that takes
// longer than the startup stall limit to arrive. The bytes arriving for A
// are B's progress too, so B's startup attempt is not failed over while
// they flow.
func TestJoinedViewerOfAnotherListingIsNotAStalledStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const part = 64 << 10
		episode := make([]byte, 8*part)
		for i := range episode {
			episode[i] = byte(i * 7)
		}
		copy(episode, []byte{0x1a, 0x45, 0xdf, 0xa3})
		video := listedFile{name: "Show.S01E05.1080p.mkv", data: episode}
		nfo := listedFile{name: "Show.S01E05.1080p.nfo", data: bytes.Repeat([]byte("nfo "), 4096)}
		f := &slowArticleFetcher{
			articles: map[string]slowArticle{},
			calls:    map[string]int{},
			gate:     video.name + ".p5@ether.test",
			entered:  make(chan struct{}, 2),
			ticks:    2 * int(startupCandidateIdle/time.Second),
		}
		first := f.listing(part, video, nfo)
		second := f.listing(part, nfo, video)

		e := stream.New(f, nil, stream.Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer e.Close()
		a, err := e.Open(t.Context(), "indexer-one-release", first)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		b, err := e.Open(t.Context(), "indexer-two-release", second)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		f.armed.Store(true)

		off := int64(4 * part) // part 5
		read := func(ctx context.Context, src core.MediaSource) ([]byte, error) {
			buf := make([]byte, part)
			n, err := src.(core.MetadataReaderAt).ReadMetadataAtContext(ctx, buf, off)
			return buf[:n], err
		}
		play := func(id string) context.Context {
			return core.WithPlaybackRead(t.Context(), core.PlaybackRead{PlayID: id})
		}
		gotA := make(chan error, 1)
		go func() {
			got, err := read(play("fire-tv"), a)
			if err == nil && !bytes.Equal(got, episode[off:off+part]) {
				err = errors.New("wrong bytes")
			}
			gotA <- err
		}()
		<-f.entered // A's fetch is at the provider

		attempt, state, cancel := startupAttemptContext(play("roku"))
		defer cancel()
		got, err := read(attempt, b)
		if cause := context.Cause(attempt); cause != nil {
			t.Fatalf("viewer B's startup was cancelled (%v) after %v while the article arrived", cause, time.Since(state.last))
		}
		if err != nil || !bytes.Equal(got, episode[off:off+part]) {
			t.Fatalf("viewer B: %v", err)
		}
		if err := <-gotA; err != nil {
			t.Fatalf("viewer A: %v", err)
		}
		state.mu.Lock()
		received := state.received
		state.mu.Unlock()
		if received == 0 {
			t.Fatal("viewer B saw none of the bytes arriving")
		}
		f.mu.Lock()
		calls := f.calls[f.gate]
		f.mu.Unlock()
		if calls != 1 {
			t.Fatalf("the article was fetched %d times, want once (B joins A's fetch)", calls)
		}
	})
}
