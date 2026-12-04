package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type cachedSplitExtras struct {
	*fakeExtrasProvider
	service        *extras.Service
	resolveStarted chan struct{}
}

func (s *cachedSplitExtras) Resolve(ctx context.Context, e frontend.ExtraClip) (frontend.ResolvedExtra, error) {
	if s.resolveStarted != nil {
		select {
		case s.resolveStarted <- struct{}{}:
		default:
		}
	}
	cached, err := s.service.CacheExtra(ctx, extras.Extra{Key: e.Key, ParentKey: e.ParentKey, Source: extras.SourceCommand, Site: e.Site, SiteKey: e.SiteKey, Subtype: e.Subtype})
	return frontend.ResolvedExtra{LocalPath: cached.Path, Container: "mp4"}, err
}

// The invariant is complete audio+video bytes across a shared fill, playback,
// and byte-range seeking. This uses real muxing and entirely offline inputs.
func TestSplitTrailerMuxAndPlexRange(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, input := range []struct {
		name string
		args []string
	}{
		{"video.mp4", []string{"-f", "lavfi", "-i", "color=size=64x64:rate=10", "-t", "0.5", "-an", "-c:v", "libx264", "-threads", "1", "-pix_fmt", "yuv420p"}},
		{"audio.m4a", []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "0.5", "-vn", "-c:a", "aac", "-threads", "1"}},
	} {
		args := append([]string{"-nostdin", "-v", "error", "-y"}, input.args...)
		out, err := exec.CommandContext(ctx, ff, append(args, filepath.Join(dir, input.name))...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
	}
	upstream := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer upstream.Close()
	var resolves atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	cfg := config.Extras{Enabled: true, ResolverCommand: "fake-resolver"}
	service := extras.New(extras.Options{Config: func() config.Extras { return cfg }, CacheDir: filepath.Join(dir, "cache"), ThemeFFmpeg: func() string { return ff }, LookPath: func(s string) (string, error) { return s, nil }, Runner: func(ctx context.Context, _ string, _ []string) ([]byte, error) {
		if resolves.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []byte(upstream.URL + "/video.mp4\n" + upstream.URL + "/audio.m4a\n"), nil
	}})
	defer service.Close()
	f, ex, _ := extrasFixture(t)
	provider := &cachedSplitExtras{fakeExtrasProvider: ex, service: service, resolveStarted: make(chan struct{}, 1)}
	f.srv.setExtras(provider)
	// A preview starts the fill; Plex joins it instead of getting a 404 or
	// launching a second resolver/muxer.
	type result struct {
		cached extras.CachedTrailer
		err    error
	}
	finished := make(chan result, 1)
	go func() {
		c, e := service.CacheTrailer(ctx, extras.Extra{Key: fightClubTrailer.Key, ParentKey: fightClubTrailer.ParentKey, Source: extras.SourceCommand, Site: fightClubTrailer.Site, SiteKey: fightClubTrailer.SiteKey, Subtype: "trailer"})
		finished <- result{c, e}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	path := "/library/parts/" + fightClubTrailer.Key.String() + "/1/file.mp4"
	served := make(chan *httptest.ResponseRecorder, 1)
	go func() { served <- f.get(t, path) }()
	select {
	case <-provider.resolveStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(release)
	first := <-finished
	if first.err != nil {
		t.Fatal(first.err)
	}
	full := <-served
	if full.Code != http.StatusOK {
		t.Fatalf("part: %d %s", full.Code, full.Body.String())
	}
	output := filepath.Join(dir, "delivered.mp4")
	if err := os.WriteFile(output, full.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.CommandContext(ctx, probe, "-v", "error", "-show_entries", "stream=codec_name,codec_type", "-of", "json", output).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Streams []struct {
			CodecName string `json:"codec_name"`
			CodecType string `json:"codec_type"`
		}
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if len(info.Streams) != 2 || info.Streams[0].CodecName != "h264" || info.Streams[1].CodecName != "aac" {
		t.Fatalf("streams: %s", raw)
	}
	for _, rng := range []struct {
		header     string
		start, end int
	}{{"bytes=0-31", 0, 32}, {"bytes=128-191", 128, 192}} {
		part := f.request(t, http.MethodGet, path, map[string]string{"Range": rng.header})
		if part.Code != http.StatusPartialContent || !bytes.Equal(part.Body.Bytes(), full.Body.Bytes()[rng.start:rng.end]) || part.Header().Get("Content-Range") == "" {
			t.Fatalf("range: %d %v", part.Code, part.Header())
		}
	}
	if resolves.Load() != 1 {
		t.Fatal("fill ran again", resolves.Load())
	}
	if bytes.Index(full.Body.Bytes(), []byte("moov")) > bytes.Index(full.Body.Bytes(), []byte("mdat")) {
		t.Fatal("MP4 is not faststart")
	}
}

type plexLiveTrailer struct {
	frontend.ExtraStreams
	complete <-chan struct{}
	track    atomic.Int32
	file     string
}

func (s *plexLiveTrailer) CanStreamExtra(e frontend.ExtraClip) bool {
	return e.Key == fightClubTrailer.Key
}

func (s *plexLiveTrailer) Resolve(ctx context.Context, _ frontend.ExtraClip) (frontend.ResolvedExtra, error) {
	s.track.Add(1)
	select {
	case <-s.complete:
		return frontend.ResolvedExtra{LocalPath: s.file, Container: "mp4"}, nil
	case <-ctx.Done():
		return frontend.ResolvedExtra{}, ctx.Err()
	}
}

func (s *plexLiveTrailer) OpenExtraStream(_ context.Context, _ frontend.RatingKey, progressive bool) (*os.File, io.ReadCloser, error) {
	select {
	case <-s.complete:
		f, err := os.Open(s.file)
		return f, nil, err
	default:
	}
	if !progressive {
		return nil, nil, errors.New("cold part did not request a progressive stream")
	}
	reader, writer := io.Pipe()
	go func() {
		defer writer.Close()
		if _, err := io.WriteString(writer, "init-fragment"); err != nil {
			return
		}
		<-s.complete
		_, _ = io.WriteString(writer, "-tail")
	}()
	return nil, reader, nil
}

func TestPlexColdTrailerDecisionAndPartDoNotWaitForCompleteMux(t *testing.T) {
	f, ex, _ := extrasFixture(t)
	complete := make(chan struct{})
	release := sync.OnceFunc(func() { close(complete) })
	path := filepath.Join(t.TempDir(), "trailer.mp4")
	if err := os.WriteFile(path, []byte("init-fragment-tail"), 0600); err != nil {
		t.Fatal(err)
	}
	streams := &plexLiveTrailer{ExtraStreams: testExtraStreams{src: ex}, complete: complete, file: path}
	f.srv.setExtras(streams)
	server := httptest.NewServer(f.srv)
	defer server.Close()
	defer release()
	request := func(ctx context.Context, path, value string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Plex-Token", ownerToken)
		req.Header.Set("X-Plex-Client-Identifier", "client-1")
		req.Header.Set("Range", value)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	key := fightClubTrailer.Key.String()
	decision := request(ctx, "/video/:/transcode/universal/decision?path=/library/metadata/"+key+"&session=cold-trailer&directPlay=1&directStream=1", "")
	decisionBody, err := io.ReadAll(decision.Body)
	if err != nil || decision.StatusCode != 200 || !bytes.Contains(decisionBody, []byte(`directPlayDecisionCode="1000"`)) || streams.track.Load() != 0 {
		t.Fatalf("cold decision: %d resolves=%d %v %s", decision.StatusCode, streams.track.Load(), err, decisionBody)
	}
	part := "/library/parts/" + key + "/1/file.mp4"
	resp := request(ctx, part, "bytes=0-")
	start := make([]byte, len("init-fragment"))
	if _, err := io.ReadFull(resp.Body, start); err != nil || resp.StatusCode != 200 || string(start) != "init-fragment" {
		t.Fatalf("live part: %d %q %v", resp.StatusCode, start, err)
	}
	release()
	tail, err := io.ReadAll(resp.Body)
	if err != nil || string(tail) != "-tail" {
		t.Fatalf("live part tail: %q %v", tail, err)
	}
	ranged := request(ctx, part, "bytes=5-12")
	body, err := io.ReadAll(ranged.Body)
	if err != nil || ranged.StatusCode != 206 || string(body) != "fragment" {
		t.Fatalf("cached Plex seek: %d %q %v", ranged.StatusCode, body, err)
	}
}
