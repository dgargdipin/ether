package livetv

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// There is no producer in either request. The owned timeline's startup timer
// would advance the virtual clock, and a broadcast segment wait would call
// the nil embedded index. Both requests must just read the current snapshot.
func TestFirstLivePlaylistDoesNotWaitForSegments(t *testing.T) {
	check := func(t *testing.T, rec *httptest.ResponseRecorder, target, sequence string) {
		t.Helper()
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.HasPrefix(body, "#EXTM3U\n") ||
			!strings.Contains(body, "#EXT-X-TARGETDURATION:"+target+"\n") ||
			!strings.Contains(body, "#EXT-X-MEDIA-SEQUENCE:"+sequence+"\n") ||
			strings.Contains(body, "#EXTINF:") || strings.Contains(body, "#EXT-X-ENDLIST") {
			t.Fatalf("expected an empty live playlist, got %d %s", rec.Code, body)
		}
	}

	t.Run("owned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			timeline := newOwnedTimeline("cold", log, nil, 0, nil)
			timeline.expectStart(2, 2*time.Second)
			ss := &session{owned: &ownedLease{tl: timeline}}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/index.m3u8", nil)
			start := time.Now()
			(&Service{}).serveOwnedPlaylist(rec, req, ss)
			if !time.Now().Equal(start) {
				t.Fatal("playlist request advanced the virtual clock")
			}
			check(t, rec, "2", "0")
		})
	})

	t.Run("broadcast", func(t *testing.T) {
		index := coldLivePlaylistIndex{}
		rendition := &broadcastRendition{startSeq: 42, encoder: &broadcastFakeEncoder{index: index}}
		b := &broadcast{segment: 2 * time.Second, renditions: map[string]*broadcastRendition{"cold": rendition}}
		ss := &session{
			broadcast:             &broadcastLease{broadcast: b, rendition: "cold", attached: rendition},
			caps:                  core.ClientCaps{HLSContainers: []string{"fmp4"}},
			broadcastOpeningUntil: time.Now().Add(12 * time.Second),
		}
		rec := httptest.NewRecorder()
		(&Service{}).serveBroadcastPlaylist(rec, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), ss)
		check(t, rec, "2", "42")
		if strings.Contains(rec.Body.String(), "#EXT-X-MAP") {
			t.Fatal("empty playlist advertised an init segment")
		}
	})
}

type coldLivePlaylistIndex struct{ transcode.SegmentIndex }

func (coldLivePlaylistIndex) Latest() (transcode.Segment, bool) {
	return transcode.Segment{}, false
}

func (coldLivePlaylistIndex) Since(int64, int) []transcode.Segment {
	return nil
}
