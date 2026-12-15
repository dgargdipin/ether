package livetv

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLiveCaptionMasterUsesOutputAndKeepsVariantScoped(t *testing.T) {
	const prefix = "/livetv/sessions/cc-session/0/"
	timeline := newOwnedTimeline("cc-session", slog.Default(), nil, 4*time.Second, nil)
	init, err := os.ReadFile("../transcode/testdata/dash/pms-header-video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	timeline.addResource("init.mp4", init, "video/mp4")
	timeline.ingest(&ownedSegment{data: []byte{0xb5, 0, 0x31, 'G', 'A', '9', '4', 3, 0x41, 0xff, 0xfc, 0x94, 0x2c}, dur: time.Second, mapRes: "init.mp4", ext: "m4s"})
	for _, protocol := range []string{"vela", "plex", "jellyfin"} {
		t.Run(protocol, func(t *testing.T) {
			ss := &session{caps: core.ClientCaps{Protocol: core.Protocol(protocol)}, streamGrant: "caption-test"}
			root := httptest.NewRequest(http.MethodGet, prefix+"index.m3u8?offset=120", nil)
			w := httptest.NewRecorder()
			if !serveLiveCaptionMaster(w, root, ss, timeline, prefix) {
				t.Fatal("output contains captions but no master was emitted")
			}
			body := w.Body.String()
			for _, want := range []string{`TYPE=CLOSED-CAPTIONS`, `INSTREAM-ID="CC1"`,
				`CLOSED-CAPTIONS="cc"`, `CODECS="avc1.640028"`, prefix + "index.m3u8?caption-media=1", "offset=120", "caption-test"} {
				if !strings.Contains(body, want) {
					t.Fatalf("master missing %q: %s", want, body)
				}
			}
			variant := httptest.NewRequest(http.MethodGet, prefix+"index.m3u8?caption-media=1&offset=120", nil)
			if serveLiveCaptionMaster(httptest.NewRecorder(), variant, ss, timeline, prefix) {
				t.Fatal("caption variant recursively returned a master")
			}
		})
	}
}
