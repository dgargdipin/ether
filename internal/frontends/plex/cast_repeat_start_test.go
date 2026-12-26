package plex

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const castHTTPStart = "/video/:/transcode/universal/start?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=cast-http&protocol=http&directPlay=0&directStream=1&offset=889"

var castHTTPHeaders = []string{"X-Plex-Product", "Plex Cast", "X-Plex-Platform", "Chromecast", "X-Plex-Client-Identifier", "cast-1"}

// A Chromecast reopens the same direct-stream start while the first response
// is still wanted. The second start must reuse the running session.
func TestStartHTTPRepeatStartReusesSession(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: false, Container: "mkv"}
	q := castHTTPStart + "&X-Plex-Product=Plex+Cast&X-Plex-Platform=Chromecast"
	f.get(t, decisionPath(q), castHTTPHeaders...)
	for i := 0; i < 3; i++ {
		rec := f.get(t, q, castHTTPHeaders...)
		if rec.Code != http.StatusOK {
			t.Fatalf("start %d: %d", i, rec.Code)
		}
		if len(f.trans.stopped) != 0 {
			t.Fatalf("start %d rebuilt the session: %v", i, f.trans.stopped)
		}
	}
}

// The usenet source finishes probing after the first start: its play session
// then reports a complete stream list. That is no reason to tear down the
// running encoder when the client repeats the same start.
func TestStartHTTPRepeatStartAfterProbeCompletes(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	startCastBeforeProbe(t, f, castHTTPStart)
	completeCastProbe(t, f)
	if rec := f.get(t, castHTTPStart, castHTTPHeaders...); rec.Code != http.StatusOK {
		t.Fatalf("second start: %d", rec.Code)
	}
	if len(f.trans.stopped) != 0 {
		t.Fatalf("repeat start rebuilt the session: %v", f.trans.stopped)
	}
}

func TestStartHTTPChangesAfterProbeCompletesReprepare(t *testing.T) {
	for _, tc := range []struct {
		name   string
		next   string
		offset time.Duration
	}{
		{"seek", strings.Replace(castHTTPStart, "offset=889", "offset=900", 1), 900 * time.Second},
		{"direct stream change", strings.Replace(castHTTPStart, "directStream=1", "directStream=0", 1), 889 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			first := startCastBeforeProbe(t, f, castHTTPStart)
			completeCastProbe(t, f)
			if rec := f.get(t, tc.next, castHTTPHeaders...); rec.Code != http.StatusOK {
				t.Fatalf("changed start: %d %s", rec.Code, rec.Body.String())
			}
			entry, ok := f.srv.transcodes.get("cast-http")
			if !ok || entry.info.StreamListIncomplete || len(entry.info.Streams) <= len(first.req.Info.Streams) {
				t.Fatalf("changed start did not prepare against the full probe: %+v", entry)
			}
			next := f.trans.sessions["cast-http"]
			if len(f.trans.stopped) != 1 || next == nil || next == first || next.req.StartOffset != tc.offset {
				t.Fatalf("changed start did not replace the encoder at %s: stopped %v, session %+v", tc.offset, f.trans.stopped, next)
			}
		})
	}
}

func TestStartHTTPRepeatStartAfterProbeKeepsSelectedSidecar(t *testing.T) {
	f, _ := newSubtitleFixture(t)
	f.playback.info.Estimated = false
	const sidecarURL = "ether-subtitle:cached-en"
	f.get(t, "/library/metadata/"+fightClub.Key.String(), castHTTPHeaders...)
	q := fmt.Sprintf("%s&subtitleStreamID=%d", castHTTPStart, externalID(fightClub.Key, sidecarURL))
	first := startCastBeforeProbe(t, f, q)
	assertSidecar := func() {
		t.Helper()
		entry, ok := f.srv.transcodes.get("cast-http")
		if !ok || entry.subtitle < 0 || entry.subtitle >= len(entry.info.Streams) ||
			entry.info.Streams[entry.subtitle].ExternalURL != sidecarURL {
			t.Fatalf("start lost the selected sidecar: %+v", entry)
		}
	}
	assertSidecar()
	completeCastProbe(t, f)
	for i := 0; i < 3; i++ {
		if rec := f.get(t, castHTTPStart, castHTTPHeaders...); rec.Code != http.StatusOK {
			t.Fatalf("repeat start %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if len(f.trans.stopped) != 0 || f.trans.sessions["cast-http"] != first {
			t.Fatalf("repeat start %d replaced the encoder: %v", i, f.trans.stopped)
		}
		assertSidecar()
	}
}

func startCastBeforeProbe(t *testing.T, f *fixture, q string) *fakeHLS {
	t.Helper()
	f.playback.info.StreamListIncomplete = true
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: false, Container: "mkv"}
	if rec := f.get(t, decisionPath(q), castHTTPHeaders...); rec.Code != http.StatusOK {
		t.Fatalf("decision: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, q, castHTTPHeaders...); rec.Code != http.StatusOK {
		t.Fatalf("first start: %d %s", rec.Code, rec.Body.String())
	}
	first := f.trans.sessions["cast-http"]
	if first == nil || !first.req.Info.StreamListIncomplete {
		t.Fatalf("expected an encoder using the incomplete probe: %+v", first)
	}
	return first
}

func completeCastProbe(t *testing.T, f *fixture) {
	t.Helper()
	f.playback.mu.Lock()
	defer f.playback.mu.Unlock()
	if len(f.playback.sessions) == 0 {
		t.Fatal("no playback session to update")
	}
	for id, ps := range f.playback.sessions {
		completed := *ps
		completed.Info.StreamListIncomplete = false
		streams := append([]core.StreamInfo(nil), completed.Info.Streams...)
		completed.Info.Streams = append(streams, core.StreamInfo{Index: len(streams), Type: "audio", Codec: "aac", Language: "fr"})
		f.playback.sessions[id] = &completed
	}
}
