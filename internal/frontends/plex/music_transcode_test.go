package plex

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestPlexMusicAACDecodes(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	input := filepath.Join(dir, "track.flac")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=44100", "-t", "25", "-ac", "2", input).CombinedOutput(); err != nil {
		t.Fatalf("generate FLAC: %v: %s", err, out)
	}
	upstream := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer upstream.Close()
	tc, err := transcode.New(config.Transcode{FFmpegPath: ffmpeg, FFprobePath: ffprobe, TempDir: filepath.Join(dir, "transcode")}, nil, transcode.WithoutHWDetection(), transcode.WithRuntimeDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	withPlexAudioFixture(t, tc, upstream.URL+"/track.flac", func(f *fixture, trackKey, _ core.RatingKey) {
		headers := map[string]string{
			"Accept":                      "application/json",
			"X-Plex-Client-Identifier":    "aac-test",
			"X-Plex-Product":              "Plex Web",
			"X-Plex-Client-Profile-Extra": "add-transcode-target(type=musicProfile&context=streaming&protocol=http&container=mp4&audioCodec=aac)",
		}
		query := fmt.Sprintf("?path=%s&session=music-aac&protocol=http&directPlay=0&directStream=0&musicBitrate=192",
			url.QueryEscape("/library/metadata/"+trackKey.String()))
		const route = "/music/:/transcode/universal/"
		decision := f.request(t, http.MethodGet, route+"decision"+query, headers)
		if decision.Code != http.StatusOK || decodeJSON(t, decision)["generalDecisionCode"] != float64(codeConversionOK) {
			t.Fatalf("decision status %d: %s", decision.Code, decision.Body)
		}
		start := route + "start.mp4" + query
		headers["Range"] = "bytes=0-262143"
		prefix := f.request(t, http.MethodGet, start, headers)
		if prefix.Code != http.StatusPartialContent || prefix.Header().Get("Content-Type") != "audio/mp4" || prefix.Body.Len() != 262144 {
			t.Fatalf("range status %d, content type %q, %d bytes", prefix.Code, prefix.Header().Get("Content-Type"), prefix.Body.Len())
		}
		// Decode up through the first complete fragment. The last packet in
		// an arbitrary HTTP byte range can be cut in half.
		data := prefix.Body.Bytes()
		fragmentFound := false
		for len(data) >= 8 {
			size := int(binary.BigEndian.Uint32(data))
			if size < 8 || size > len(data) {
				break
			}
			if string(data[4:8]) == "mdat" {
				first := prefix.Body.Bytes()[:prefix.Body.Len()-len(data)+size]
				assertPlexAAC(t, ctx, ffprobe, ffmpeg, first, 48000*2*2/2)
				t.Logf("first complete MP4 fragment: %d bytes", len(first))
				fragmentFound = true
				break
			}
			data = data[size:]
		}
		if !fragmentFound {
			t.Error("initial 256 KiB range has no complete MP4 audio fragment")
		}

		delete(headers, "Range")
		full := f.request(t, http.MethodGet, start, headers)
		if full.Code != http.StatusOK || full.Body.Len() <= prefix.Body.Len() || !bytes.HasPrefix(full.Body.Bytes(), prefix.Body.Bytes()) {
			t.Fatalf("full stream status %d, %d bytes; range prefix %d bytes", full.Code, full.Body.Len(), prefix.Body.Len())
		}
		if got, want := prefix.Header().Get("Content-Range"), fmt.Sprintf("bytes 0-262143/%d", full.Body.Len()); got != want {
			t.Fatalf("content range %q, want %q", got, want)
		}
		assertPlexAAC(t, ctx, ffprobe, ffmpeg, full.Body.Bytes(), 48000*2*2*24)

		freshQuery := strings.Replace(query, "session=music-aac", "session=music-aac-fresh", 1)
		fresh := f.request(t, http.MethodGet, route+"start.mp4"+freshQuery, headers)
		if fresh.Code != http.StatusOK || fresh.Header().Get("Content-Type") != "audio/mp4" {
			t.Fatalf("fresh start status %d, content type %q", fresh.Code, fresh.Header().Get("Content-Type"))
		}
		assertPlexAAC(t, ctx, ffprobe, ffmpeg, fresh.Body.Bytes(), 48000*2*2*24)
	})
}

func assertPlexAAC(t *testing.T, ctx context.Context, ffprobe, ffmpeg string, data []byte, minPCMBytes int) {
	t.Helper()
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "csv=p=0", "-i", "pipe:0")
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil || string(bytes.TrimSpace(out)) != "aac" {
		t.Fatalf("probe %d MP4 bytes: %v: %s", len(data), err, out)
	}
	var pcm, stderr bytes.Buffer
	cmd = exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", "pipe:0", "-map", "0:a:0", "-f", "s16le", "pipe:1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(data), &pcm, &stderr
	if err := cmd.Run(); err != nil || pcm.Len() < minPCMBytes {
		t.Fatalf("decode %d MP4 bytes: %d PCM bytes, %v: %s", len(data), pcm.Len(), err, stderr.Bytes())
	}
}
