package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type splitTrailerVideos struct{ extras.VideoProvider }

func (splitTrailerVideos) MovieVideos(context.Context, int64, string) ([]tmdb.Video, error) {
	return []tmdb.Video{{Site: "YouTube", Key: "xI4vbUvezLU", Type: "Trailer", Name: "Split fixture"}}, nil
}

type splitTrailerFixture struct {
	surface  extraSurface
	clip     extras.Extra
	parent   core.Title
	release  func()
	calls    *atomic.Int32
	requests *atomic.Int32
	canceled <-chan struct{}
	cacheDir string
}

func newSplitTrailerFixture(t *testing.T) splitTrailerFixture {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	inputs := make(map[string][]byte)
	for _, fixture := range []struct {
		name, source string
		args         []string
	}{
		{"video.mp4", "testsrc2=size=160x90:rate=24", []string{"-an", "-c:v", "libx264", "-g", "24", "-threads", "1"}},
		{"audio.m4a", "sine=frequency=440:sample_rate=48000", []string{"-vn", "-c:a", "aac"}},
	} {
		args := append([]string{"-v", "error", "-f", "lavfi", "-i", fixture.source, "-t", "20"}, fixture.args...)
		path := filepath.Join(dir, fixture.name)
		args = append(args, "-movflags", "+empty_moov+frag_keyframe", "-frag_duration", "1000000", path)
		if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("create %s: %v %s", fixture.name, err, output)
		}
		inputs["/"+fixture.name], err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
	}

	resume, canceled := make(chan struct{}), make(chan struct{})
	requests := &atomic.Int32{}
	sawCancel := sync.OnceFunc(func() { close(canceled) })
	release := sync.OnceFunc(func() { close(resume) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := inputs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		split := len(data) * 3 / 4
		_, _ = w.Write(data[:split])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-resume:
			_, _ = w.Write(data[split:])
		case <-r.Context().Done():
			sawCancel()
		}
	}))
	t.Cleanup(upstream.Close)
	calls := &atomic.Int32{}
	cacheDir := filepath.Join(dir, "cache")
	service := extras.New(extras.Options{
		Videos: splitTrailerVideos{}, CacheDir: cacheDir,
		Config:      func() config.Extras { return config.Extras{Enabled: true, ResolverCommand: "yt-dlp"} },
		LookPath:    func(s string) (string, error) { return s, nil },
		ThemeFFmpeg: func() string { return ffmpeg },
		Runner: func(context.Context, string, []string) ([]byte, error) {
			calls.Add(1)
			return []byte(upstream.URL + "/video.mp4\n" + upstream.URL + "/audio.m4a\n"), nil
		},
	})
	t.Cleanup(service.Close)
	t.Cleanup(release)
	parent := core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}}
	clips, err := service.List(ctx, &parent, "en")
	if err != nil || len(clips) != 1 {
		t.Fatalf("register split trailer: %v %v", clips, err)
	}
	return splitTrailerFixture{surface: extraSurface{extras: service}, clip: clips[0], parent: parent,
		release: release, calls: calls, requests: requests, canceled: canceled, cacheDir: cacheDir}
}

func (f splitTrailerFixture) mediaBrowser(t *testing.T, surface frontend.Frontend) *httptest.Server {
	t.Helper()
	inst, err := surface.Mount(context.Background(), frontend.Host{
		ExtraStreams: f.surface,
		Sessions:     frontendtest.Sessions{}, Capabilities: frontendtest.Capabilities{},
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			switch token {
			case "viewer-1":
				return &frontend.Viewer{ID: 1}, nil
			case "viewer-2":
				return &frontend.Viewer{ID: 2}, nil
			default:
				return nil, frontend.ErrUnauthorized
			}
		}},
		Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != f.parent.Key {
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
			return frontend.ItemDetail{Title: f.parent}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(inst.Handler())
	t.Cleanup(server.CloseClientConnections)
	t.Cleanup(server.Close)
	return server
}

func requestSplitTrailer(t *testing.T, client *http.Client, ctx context.Context, method, url, rangeValue, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	if rangeValue != "" {
		req.Header.Set("Range", rangeValue)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func readTrailerFragment(t *testing.T, r io.Reader) []byte {
	t.Helper()
	var initial []byte
	chunk := make([]byte, 1024)
	for len(initial) < 128<<10 {
		n, err := r.Read(chunk)
		initial = append(initial, chunk[:n]...)
		if bytes.Contains(initial, []byte("moof")) && bytes.Contains(initial, []byte("mdat")) {
			return initial
		}
		if err != nil {
			t.Fatalf("no playable fragment: %v", err)
		}
	}
	t.Fatal("no fragmented MP4 in initial stream")
	return nil
}

func TestMediaBrowserStreamsColdSplitTrailerBeforeUpstreamCompletes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		surface frontend.Frontend
	}{{"jellyfin", mediabrowser.Jellyfin{MachineID: "test"}}, {"emby", mediabrowser.Emby{MachineID: "test"}}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSplitTrailerFixture(t)
			server := f.mediaBrowser(t, tc.surface)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			id := ids.RatingKeyGUID(f.clip.Key)
			infoCtx, cancelInfo := context.WithTimeout(ctx, time.Second)
			defer cancelInfo()
			info := requestSplitTrailer(t, server.Client(), infoCtx, http.MethodPost, server.URL+"/Items/"+id+"/PlaybackInfo?IsPlayback=true", "", "viewer-1")
			var decoded struct {
				MediaSources []struct{ ID, DirectStreamURL string }
			}
			if info.StatusCode != 200 || json.NewDecoder(info.Body).Decode(&decoded) != nil || len(decoded.MediaSources) != 1 || f.calls.Load() != 0 {
				t.Fatalf("PlaybackInfo: status %d sources %+v resolver calls %d", info.StatusCode, decoded, f.calls.Load())
			}
			source := decoded.MediaSources[0]
			url := server.URL + source.DirectStreamURL
			if source.ID == "" || !strings.Contains(url, "MediaSourceId="+source.ID) {
				t.Fatalf("PlaybackInfo did not bind the media source to the stream: %+v", source)
			}
			replayed := requestSplitTrailer(t, server.Client(), infoCtx, http.MethodPost,
				server.URL+"/Items/"+id+"/PlaybackInfo?IsPlayback=true&MediaSourceId="+source.ID, "", "viewer-1")
			if replayed.StatusCode != http.StatusOK || f.calls.Load() != 0 {
				t.Fatalf("PlaybackInfo replay: %d, resolver calls %d", replayed.StatusCode, f.calls.Load())
			}
			if tc.name == "jellyfin" {
				// Android TV builds its own URL from the media source ID.
				url = server.URL + "/Videos/" + id + "/stream?static=true&mediaSourceId=" + source.ID
			}
			wrongItem := strings.Replace(url, id, ids.RatingKeyGUID(core.ExtraKey(777)), 1)
			if denied := requestSplitTrailer(t, server.Client(), ctx, http.MethodGet, wrongItem, "", ""); denied.StatusCode != http.StatusUnauthorized {
				t.Fatalf("wrong item accepted the stream grant: %d", denied.StatusCode)
			}
			if denied := requestSplitTrailer(t, server.Client(), ctx, http.MethodGet, url, "", "invalid"); denied.StatusCode != http.StatusUnauthorized {
				t.Fatalf("explicit invalid credential accepted with stream grant: %d", denied.StatusCode)
			}
			if strings.Contains(url, "viewer-1") {
				t.Fatal("stream URL contained an account credential")
			}
			resp := requestSplitTrailer(t, server.Client(), ctx, http.MethodGet, url, "bytes=0-", "")
			if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "video/mp4") {
				t.Fatalf("live stream status %d headers %v", resp.StatusCode, resp.Header)
			}
			initial := readTrailerFragment(t, resp.Body)
			f.release()
			rest, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			full := append(initial, rest...)
			path := filepath.Join(t.TempDir(), "delivered.mp4")
			if err := os.WriteFile(path, full, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", path).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "h264") || !strings.Contains(string(out), "aac") {
				t.Fatalf("verify muxed tracks: %v %s", err, out)
			}
			ranged := requestSplitTrailer(t, server.Client(), ctx, http.MethodGet, url, "bytes=128-159", "viewer-1")
			part, err := io.ReadAll(ranged.Body)
			if err != nil || ranged.StatusCode != 206 || !bytes.Equal(part, full[128:160]) || f.calls.Load() != 1 {
				t.Fatalf("cached range: %d, %x, %v, resolver calls %d", ranged.StatusCode, part, err, f.calls.Load())
			}
		})
	}
}

func TestLiveTrailerSharesProducerAndCancelsAfterLastReader(t *testing.T) {
	f := newSplitTrailerFixture(t)
	server := f.mediaBrowser(t, mediabrowser.Jellyfin{MachineID: "test"})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	url := server.URL + "/Videos/" + ids.RatingKeyGUID(f.clip.Key) + "/stream?Static=true"
	first := requestSplitTrailer(t, server.Client(), firstCtx, http.MethodGet, url, "", "viewer-1")
	initial := readTrailerFragment(t, first.Body)
	requests := f.requests.Load()

	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	second := requestSplitTrailer(t, server.Client(), secondCtx, http.MethodGet, url, "", "viewer-2")
	replayed := make([]byte, len(initial))
	if _, err := io.ReadFull(second.Body, replayed); err != nil || !bytes.Equal(initial, replayed) || f.requests.Load() != requests {
		t.Fatalf("late viewer did not share first viewer's mux: %v", err)
	}

	cancelFirst()
	_ = first.Body.Close()
	select {
	case <-f.canceled:
		t.Fatal("leaving the first viewer canceled the shared mux")
	case <-time.After(150 * time.Millisecond):
	}
	cancelSecond()
	_ = second.Body.Close()
	select {
	case <-f.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream is still open after both viewers left")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := os.ReadDir(f.cacheDir)
		if err == nil && len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("abandoned mux left cached or staged bytes: %v %v", entries, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	f.release()
	retry := requestSplitTrailer(t, server.Client(), ctx, http.MethodGet, url, "", "viewer-2")
	if retry.StatusCode != http.StatusOK {
		t.Fatalf("retry after cancel: %d", retry.StatusCode)
	}
	if _, err := io.Copy(io.Discard, retry.Body); err != nil || f.requests.Load() <= requests {
		t.Fatalf("retry did not restart the abandoned mux: %v", err)
	}
}
