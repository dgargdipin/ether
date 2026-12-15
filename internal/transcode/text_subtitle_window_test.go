package transcode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type subtitleWindowRunner struct {
	Runner
	started chan []string
	release chan struct{}
	script  string
}

func (f *subtitleWindowRunner) Run(ctx context.Context, cmd Command) error {
	select {
	case f.started <- cmd.Args:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-f.release:
		_, err := io.WriteString(cmd.Stdout, f.script)
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestTextSubtitleDemandReadsMissingWindow(t *testing.T) {
	for _, tc := range []struct {
		name             string
		segment, newest  int
		seek, start, end string
	}{
		{"opening prefetch", 8, 7, "12.000000", "0:00:33.00", "0:00:34.00"},
		{"opening interrupted by a seek", 16, 15, "48.000000", "0:01:05.00", "0:01:06.00"},
		{"forward seek", 304, 15, "1200.000000", "0:20:17.00", "0:20:18.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &subtitleWindowRunner{
				started: make(chan []string),
				release: make(chan struct{}),
				script:  "[Events]\nFormat: Start, End, Text\nDialogue: " + tc.start + "," + tc.end + ",Hello there\n",
			}
			s := &Session{
				m:      &Manager{runner: f, tempDir: t.TempDir(), opts: options{segmentTimeout: time.Minute}},
				segDur: 4 * time.Second,
				total:  900,
				sessionInput: sessionInput{
					input:                 "/media/movie.mkv",
					textSubtitleSource:    "source",
					textSubtitleStreams:   []int{21},
					seekableTextSubtitles: true,
					info: core.MediaInfo{
						Duration: time.Hour,
						Streams:  []core.StreamInfo{{Index: 21, Type: "subtitle", Codec: "subrip"}},
					},
				},
				sessionDelivery: sessionDelivery{
					done:    []map[int]bool{{tc.newest: true}},
					lastReq: tc.newest,
					changed: make(chan struct{}),
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			response := make(chan *httptest.ResponseRecorder, 1)
			request := func() {
				rec := httptest.NewRecorder()
				s.ServeTextSubtitleSegment(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), 21, tc.segment)
				response <- rec
			}
			go request()
			select {
			case args := <-f.started:
				if got := argValue(args, "-ss"); got != tc.seek {
					t.Errorf("subtitle seek = %s, want %s", got, tc.seek)
				}
				if got := argValue(args, "-map"); got != "0:21" {
					t.Errorf("subtitle map = %s, want 0:21", got)
				}
			case rec := <-response:
				t.Fatalf("subtitle answered before extraction: %d %s", rec.Code, rec.Body.String())
			}
			close(f.release)
			check := func(rec *httptest.ResponseRecorder) {
				t.Helper()
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Hello there") {
					t.Errorf("subtitle response: %d %s", rec.Code, rec.Body.String())
				}
			}
			check(<-response)

			go request()
			select {
			case <-f.started:
				t.Fatal("repeated segment extracted the same window again")
			case rec := <-response:
				check(rec)
			}
			if s.lastReq != tc.newest || s.done[0][tc.segment] {
				t.Fatal("subtitle extraction changed video delivery state")
			}
		})
	}
}
