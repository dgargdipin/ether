package plex

import (
	"context"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestHLSStartDeclinesAlreadyUnavailableDirectPlay(t *testing.T) {
	expected := playRequest{protocol: "hls", mediaIndex: 1, opts: frontend.DecideOptions{DirectPlay: true, DirectStream: true, MaxHeight: 2160}}
	entry := &transcodeEntry{decision: frontend.Decision{Kind: frontend.DecisionRemux, VideoCopy: true, AudioCopy: true}}
	start := expected
	start.opts.DirectPlay = false
	if !start.sameHLSStartSettings(expected, entry, &Request{}, false) {
		t.Fatal("the segmented loader should reuse the selected remux")
	}
	for _, test := range []struct {
		name   string
		change func(*playRequest)
	}{
		{"quality", func(p *playRequest) { p.opts.MaxHeight = 720 }},
		{"version", func(p *playRequest) { p.mediaIndex = 0 }},
		{"disable remux", func(p *playRequest) { p.opts.DirectStream = false }},
		{"subtitle burn", func(p *playRequest) { p.opts.BurnSubtitles = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := start
			test.change(&changed)
			if changed.sameHLSStartSettings(expected, entry, &Request{}, false) {
				t.Fatal("start reused a decision after delivery controls changed")
			}
		})
	}
	entry.decision.Kind = frontend.DecisionDirectPlay
	if start.sameHLSStartSettings(expected, entry, &Request{}, false) {
		t.Fatal("start reused an actual direct-play decision")
	}
}

type admissionRecordingEncoder struct {
	recordedPlexEncoder
	hasDeadline bool
}

func (e *admissionRecordingEncoder) StartSegmentedHLS(ctx context.Context, u *core.User, playID, id string, q core.HLSRequest) (core.HLSSession, error) {
	_, e.hasDeadline = ctx.Deadline()
	return e.recordedPlexEncoder.StartSegmentedHLS(ctx, u, playID, id, q)
}

func TestHLSLoaderKeepsExistingRemuxAndBoundsEncoderStart(t *testing.T) {
	enc := &admissionRecordingEncoder{recordedPlexEncoder: recordedPlexEncoder{sessions: map[string]core.HLSSession{}}}
	f := newFixture(withTestEncoder(enc))
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"}
	const start = "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=copy&directStream=1"
	for _, direct := range []string{"1", "0"} {
		if response := f.getWarm(t, start+"&directPlay="+direct); response.Code != http.StatusOK {
			t.Fatalf("start directPlay=%s: %d %s", direct, response.Code, response.Body.String())
		}
	}
	if enc.starts != 1 || enc.stops != 0 {
		t.Errorf("equivalent start restarted the remux: %d starts, %d stops", enc.starts, enc.stops)
	}
	if !enc.hasDeadline {
		t.Error("encoder start escaped the playback admission deadline")
	}
}

func TestStaleBufferingTimelineDoesNotRetireEncoder(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	owners := f.srv.playbackOwners
	owners.Bind(ownerUser.ID, "tv", fightClub.Key, "old", "source-old", true, f.srv.now())
	owners.Bind(ownerUser.ID, "tv", fightClub.Key, "new", "source-new", true, f.srv.now())
	f.srv.transcodes.put(&transcodeEntry{id: "encoder-old", playbackID: "old", userID: ownerUser.ID, clientID: "tv", key: fightClub.Key, updatedAt: f.srv.now()})
	h := []string{"X-Plex-Client-Identifier", "tv", "X-Plex-Session-Identifier", "old"}
	response := f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state=buffering&time=0", h...)
	if response.Code != http.StatusOK {
		t.Fatalf("stale heartbeat: %d %s", response.Code, response.Body.String())
	}
	if _, ok := f.srv.transcodes.get("encoder-old"); !ok {
		t.Fatal("stale heartbeat took responsibility for encoder retirement")
	}
}

func TestBufferingTimelineDoesNotAdmitAnEncoderSource(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	const client = "buffering-tv"
	if _, err := f.playback.Prepare(t.Context(), &ownerUser, fightClub.Key, core.ClientCaps{ClientID: client}); err != nil {
		t.Fatal(err)
	}
	request := &Request{User: &ownerUser, ClientID: client, SessionID: "buffering-session"}
	ctx := frontend.WithTimelineStored(t.Context())
	f.srv.reportBrokerTimeline(ctx, request, fightClub.Key, 0, sampleInfo.Duration, "buffering", "")
	if _, ok := f.srv.brokerRuntime().PlexSessionSource(request.SessionID); ok {
		t.Fatal("buffering before delivery should not publish a broker session")
	}
}

func TestHLSStartCanRetryPendingEncoderRetirement(t *testing.T) {
	enc := &recordedPlexEncoder{sessions: map[string]core.HLSSession{}, startErr: core.ErrEncoderPending}
	f := newFixture(withTestEncoder(enc))
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"}
	const start = "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=copy&directPlay=0&directStream=1"
	response := f.get(t, start)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" ||
		response.Header().Get("X-Ether-Media-Error") != "encoder_pending" {
		t.Fatalf("encoder still retiring: %d %v %s", response.Code, response.Header(), response.Body.String())
	}
	enc.startErr = nil
	if response = f.get(t, start); response.Code != http.StatusOK {
		t.Fatalf("retry after retirement: %d %s", response.Code, response.Body.String())
	}
}

type retiringPlexOutput struct {
	core.HLSSession
	retired bool
}

func (s *retiringPlexOutput) RetireEncoder() error {
	s.retired = true
	return nil
}

func TestHLSRestartSealsOldEncoderWithoutAnExtraStopWait(t *testing.T) {
	enc := &recordedPlexEncoder{sessions: map[string]core.HLSSession{}}
	f := newFixture(withTestEncoder(enc))
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"}
	const start = "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=copy&directPlay=0&directStream=1"
	if response := f.get(t, start); response.Code != http.StatusOK {
		t.Fatalf("first start: %d %s", response.Code, response.Body.String())
	}
	old := &retiringPlexOutput{HLSSession: enc.sessions["copy"]}
	enc.sessions["copy"] = old
	if response := f.get(t, start+"&offset=30"); response.Code != http.StatusOK {
		t.Fatalf("seek: %d %s", response.Code, response.Body.String())
	}
	if !old.retired || enc.stops != 0 || enc.starts != 2 {
		t.Fatalf("restart did not seal the exact encoder before replacement: retired=%t stops=%d starts=%d", old.retired, enc.stops, enc.starts)
	}
}
