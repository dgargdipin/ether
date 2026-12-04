package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type remoteSamsungDASHTranscoder struct{ *dashTranscoder }

func (t *remoteSamsungDASHTranscoder) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	return transcode.Decide(info, caps, opts, transcode.Policy{})
}

type authoredSamsungDASH struct{ fakeHLS }

func (d *authoredSamsungDASH) ServeManifest(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/dash+xml")
	fmt.Fprintf(w, `<MPD><Period><AdaptationSet><SegmentTemplate initialization="session/%s/$RepresentationID$/header" media="session/%s/$RepresentationID$/$Number$.m4s"/></AdaptationSet></Period></MPD>`, d.id, d.id)
}

func (d *authoredSamsungDASH) ServeInit(w http.ResponseWriter, _ *http.Request, rep int) {
	fmt.Fprintf(w, "init-%d", rep)
}

func (d *authoredSamsungDASH) ServeMedia(w http.ResponseWriter, _ *http.Request, rep, n int) {
	fmt.Fprintf(w, "media-%d-%d", rep, n)
}

type authoredSamsungTranscoder struct {
	*remoteSamsungDASHTranscoder
	session *authoredSamsungDASH
}

func (t *authoredSamsungTranscoder) StartHLS(_ context.Context, req core.HLSRequest) (core.HLSSession, error) {
	t.session = &authoredSamsungDASH{fakeHLS{id: req.SessionID, req: req}}
	return t.session, nil
}

func (t *authoredSamsungTranscoder) Session(id string) (core.HLSSession, bool) {
	if t.session != nil && t.session.id == id {
		return t.session, true
	}
	return t.remoteSamsungDASHTranscoder.Session(id)
}

func TestRemoteSamsungDASHFriendPublicHTTPS(t *testing.T) {
	f, dt := dashFixture()
	defer f.srv.Close()
	f.playback.info = core.MediaInfo{
		Container:   "mkv",
		Duration:    90 * time.Minute,
		BitrateKbps: 5147,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8, Profile: "High", Level: 40, BitrateKbps: 4507},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, ChannelLayout: "5.1(side)", SampleRate: 48000, BitrateKbps: 640, Default: true},
		},
	}
	tc := &authoredSamsungTranscoder{remoteSamsungDASHTranscoder: &remoteSamsungDASHTranscoder{dashTranscoder: dt}}
	f.srv.setTranscoder(tc)

	const (
		publicOrigin = "https://203-0-113-8.0123456789abcdef0123456789abcdef01234567.plex.direct:32400"
		remoteAddr   = "198.51.100.42:51000"
		sessionID    = "samsung-remote"
	)
	headers := map[string]string{
		"X-Plex-Token":                friendToken,
		"X-Plex-Client-Identifier":    "samsung-friend",
		"X-Plex-Session-Identifier":   "samsung-playback",
		"X-Plex-Product":              "Plex for Samsung",
		"X-Plex-Platform":             "Tizen",
		"X-Plex-Version":              "5.94.1",
		"X-Plex-Client-Profile-Extra": samsungReportedProfile,
	}
	request := func(target string, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, publicOrigin+target, nil)
		req.RemoteAddr = remoteAddr
		if authenticated {
			for name, value := range headers {
				req.Header.Set(name, value)
			}
		} else {
			req.Header.Set("User-Agent", "SamsungDASH/2.0 (;;;;;)")
		}
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		return rec
	}

	baseQuery := "path=%2Flibrary%2Fmetadata%2F1000000000000550&protocol=dash&directPlay=0&directStream=1&location=wan&session=" + sessionID
	decisionQuery := baseQuery + "&maxVideoBitrate=2000&videoResolution=1280x720"
	decision := request("/video/:/transcode/universal/decision?"+decisionQuery, true)
	if decision.Code != http.StatusOK {
		t.Fatalf("remote friend decision: %d %s", decision.Code, decision.Body.String())
	}
	entry, ok := f.srv.transcodes.get(sessionID)
	if !ok {
		t.Fatal("remote friend decision did not bind a session")
	}
	if !entry.caps.Remote || entry.caps.ClientIP != "198.51.100.42" || entry.caps.MaxBitrateKbps != 2000 {
		t.Fatalf("remote request/cap lost: %+v", entry.caps)
	}
	if entry.decision.VideoCopy || entry.decision.VideoCodec != "h264" || entry.decision.BitrateKbps > 2000 {
		t.Fatalf("remote quality cap did not force a <=2 Mbps video encode: %+v", entry.decision)
	}

	// Samsung's native start may omit the quality fields that were already
	// negotiated on /decision. PMS continues that decision; losing them here
	// would turn the capped remote encode back into a full-bitrate video copy.
	startPath := "/video/:/transcode/universal/start.mpd?" + baseQuery
	manifest := request(startPath, true)
	if manifest.Code != http.StatusOK {
		t.Fatalf("remote friend start.mpd: %d %s", manifest.Code, manifest.Body.String())
	}
	if tc.session == nil || tc.session.req.Decision.VideoCopy || tc.session.req.Decision.BitrateKbps > 2000 {
		t.Fatalf("started encoder lost remote quality decision: %+v", tc.session)
	}

	// Samsung hands the URL to its native player, which first refetches only
	// ?session= and then follows the relative SegmentTemplate without Plex
	// headers. Both reads must remain on the public HTTPS origin and authorize
	// through the manifest's scoped stream grant.
	refetch := request("/video/:/transcode/universal/start.mpd?session="+sessionID, false)
	if refetch.Code != http.StatusOK {
		t.Fatalf("headerless Samsung manifest refetch: %d %s", refetch.Code, refetch.Body.String())
	}
	manifestURL, err := url.Parse(publicOrigin + startPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, template := range manifestURI.FindAllStringSubmatch(refetch.Body.String(), -1) {
		raw := strings.NewReplacer("$RepresentationID$", "0", "$Number$", "0").Replace(template[2])
		rel, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		resolved := manifestURL.ResolveReference(rel)
		if resolved.Scheme != "https" || resolved.Host != manifestURL.Host {
			t.Fatalf("mixed-content or wrong-host DASH URL: %s", resolved)
		}
		req := httptest.NewRequest(http.MethodGet, resolved.String(), nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("User-Agent", "SamsungDASH/2.0 (;;;;;)")
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("headerless remote media read %s: %d %q", resolved, rec.Code, rec.Body.String())
		}
	}
}
