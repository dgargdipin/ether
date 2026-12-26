package plex

import "testing"

// Plex for Samsung reads only part of a DASH audio segment made of several
// fragments, so its sessions ask for one. Other players keep theirs.
func TestSamsungDASHJoinsAudioFragments(t *testing.T) {
	for _, tc := range []struct {
		product, platform string
		want              bool
	}{
		{"Plex for Samsung", "Tizen", true},
		{"Plex for LG", "webOS", false},
		{"Plex Web", "Chrome", false},
	} {
		t.Run(tc.product, func(t *testing.T) {
			f, dt := dashFixture()
			defer f.srv.Close()
			headers := []string{"X-Plex-Product", tc.product, "X-Plex-Platform", tc.platform, "X-Plex-Client-Profile-Extra", "add-transcode-target(type=videoProfile&context=streaming&protocol=dash&container=mp4&videoCodec=h264&audioCodec=aac)"}
			startPath := "/video/:/transcode/universal/start.mpd?" + dashQuery
			f.get(t, decisionPath(startPath), headers...)
			if rec := f.get(t, startPath, headers...); rec.Code != 200 {
				t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
			}
			dt.mu.Lock()
			defer dt.mu.Unlock()
			s := dt.dash["web-1"]
			if s == nil {
				t.Fatal("no DASH session started")
			}
			if s.req.JoinAudioFragments != tc.want {
				t.Fatalf("JoinAudioFragments = %v, want %v", s.req.JoinAudioFragments, tc.want)
			}
		})
	}
}
