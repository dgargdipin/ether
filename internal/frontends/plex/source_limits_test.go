package plex

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The quality slider changes output, while source eligibility remains identical
// to the device's original request. Direct-play checks must still see the cap.
func TestTranscodeOutputSourceIndependence(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	pr := &Request{User: &ownerUser, ClientID: "lg", Product: "PlxNative", Platform: "webOS"}
	parse := func(query string) playRequest {
		r := httptest.NewRequest("GET", "/video/:/transcode/universal/decision?path=/library/metadata/"+fightClub.Key.String()+query, nil)
		r = r.WithContext(withRequest(context.Background(), pr))
		p, err := f.srv.parsePlayRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	baseline := parse("")
	original := baseline.sourceSelectionCaps()
	for _, query := range []string{"&videoResolution=426x240&maxVideoBitrate=320", "&videoResolution=854x480&videoBitrate=720"} {
		p := parse(query)
		source := p.sourceSelectionCaps()
		if source.MaxHeight != original.MaxHeight || source.ExplicitMaxHeight != original.ExplicitMaxHeight || source.MaxBitrateKbps != 0 {
			t.Fatalf("quality changed source caps: %+v (original %+v)", source, original)
		}
		info := core.MediaInfo{Container: "mp4", BitrateKbps: 8000, Streams: []core.StreamInfo{
			{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Type: "audio", Codec: "aac", Channels: 2},
		}}
		decision := transcode.Decide(info, p.caps, p.opts, transcode.Policy{})
		if decision.Kind != core.DecisionTranscode || decision.MaxHeight > p.caps.MaxHeight || p.opts.MaxBitrateKbps != p.caps.MaxBitrateKbps {
			t.Fatalf("output cap lost: %+v, caps %+v", decision, p.caps)
		}
	}
}

func TestPhoneRemuxSourceAndRequestedDelivery(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	info := core.MediaInfo{Container: "mkv", BitrateKbps: 45000, Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, Level: 153},
		{Type: "audio", Index: 1, Codec: "aac", Channels: 2},
	}}
	for _, pr := range []*Request{
		{Product: "Plex for Android (Mobile)", Platform: "Android", Device: "Android", ClientID: "pixel", User: &ownerUser,
			ProfileExtra: "add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=hevc&audioCodec=aac)+add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.level&value=153)"},
		{Product: "Plex for iOS", Platform: "iOS", Device: "iPhone", ClientID: "iphone", User: &ownerUser,
			ProfileExtra: "add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=hevc&audioCodec=aac)"},
	} {
		t.Run(pr.ClientID, func(t *testing.T) {
			for _, tc := range []struct {
				query string
				want  core.DecisionKind
			}{
				{"&directPlay=0&directStream=1&videoResolution=1280x720&maxVideoBitrate=2000", core.DecisionTranscode},
				{"&directPlay=1&directStream=1", core.DecisionDirectPlay},
			} {
				r := httptest.NewRequest("GET", "/video/:/transcode/universal/decision?path=/library/metadata/"+fightClub.Key.String()+tc.query, nil)
				p, err := f.srv.parsePlayRequest(r.WithContext(withRequest(context.Background(), pr)))
				if err != nil {
					t.Fatal(err)
				}
				caps := p.sourceSelectionCaps()
				if caps.MaxHeight != 2160 || caps.MaxBitrateKbps != 0 {
					t.Fatalf("source ceiling %d and bitrate %d for %q", caps.MaxHeight, caps.MaxBitrateKbps, tc.query)
				}
				if err := f.srv.applyDeviceProfile(pr, &fightClub, &core.PlaySession{Info: info}, &p); err != nil {
					t.Fatal(err)
				}
				dec := transcode.Decide(info, p.caps, p.opts, transcode.Policy{})
				if dec.Kind != tc.want || (tc.want == core.DecisionTranscode && (dec.MaxHeight <= 0 || dec.MaxHeight > 720 || dec.BitrateKbps != 2000)) {
					t.Fatalf("decision for %q = %+v", tc.query, dec)
				}
			}
		})
	}
}
