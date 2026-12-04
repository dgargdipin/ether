package plex

import (
	"net/http"
	"testing"
)

// Plezy plays through libmpv, whose part reads can arrive without Plex
// headers: they open a session under a synthetic native device id, while
// the app's timelines name its real client. The timelines are that
// session's only viewer reports, so they must reach it: its liveness,
// stop and History viewing time follow them.
func TestPlezyTimelineReachesNativePlayerSession(t *testing.T) {
	f, m := issue94Fixture(t, false, "open")
	app := []string{"X-Plex-Client-Identifier", "plezy-app", "X-Plex-Product", "Plezy", "X-Plex-Platform", "Linux"}
	f.get(t, "/library/metadata/"+fightClub.Key.String(), app...)
	clientless := map[string]string{"X-Plex-Client-Identifier": "", "User-Agent": "libmpv"}
	if rec := f.request(t, http.MethodGet, "/library/parts/1000000000000550/1759276800/file.mkv", clientless); rec.Code != http.StatusOK && rec.Code != http.StatusPartialContent {
		t.Fatalf("native part read %d", rec.Code)
	}
	native := nativeDeviceID(ownerUser.ID, ownerToken, "192.168.1.50")
	if _, ok := m.SessionFor(ownerUser.ID, native, fightClub.Key); !ok {
		t.Fatal("the clientless read opened no native player session")
	}
	if rec := f.get(t, "/:/timeline?ratingKey=1000000000000550&key=/library/metadata/1000000000000550&state=playing&time=600000&duration=8340000", app...); rec.Code != http.StatusOK {
		t.Fatalf("timeline %d", rec.Code)
	}
	ps, ok := m.SessionFor(ownerUser.ID, native, fightClub.Key)
	if !ok {
		t.Fatal("native player session ended")
	}
	if ps.ViewerState != "playing" || ps.ViewOffset == nil || *ps.ViewOffset != 600000 {
		t.Fatalf("native player session did not get the app's timeline: state %q offset %v", ps.ViewerState, ps.ViewOffset)
	}
}
