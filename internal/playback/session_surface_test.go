package playback

import (
	"testing"
	"time"
)

func TestSessionForSurfaceClientFindsVariant(t *testing.T) {
	now := time.Unix(1, 0)
	m := &Manager{
		byIdent: map[identity]*session{},
		now:     func() time.Time { return now },
	}
	ident := identity{userID: 7, clientID: "jf-dev", key: 42, surface: "jellyfin", variant: "rel-a", exact: true}
	m.byIdent[ident] = &session{id: "sess-jf", ident: ident}

	if _, ok := m.SessionFor(7, "jf-dev", 42); ok {
		t.Fatal("SessionFor matched a surface+variant identity")
	}
	if _, ok := m.SessionForSurface("jellyfin", 7, "jf-dev", 42, "", false); ok {
		t.Fatal("SessionForSurface matched without the registered variant")
	}
	got, ok := m.SessionForSurfaceClient("jellyfin", 7, "jf-dev", 42)
	if !ok || got == nil || got.ID != "sess-jf" {
		t.Fatalf("SessionForSurfaceClient = %+v ok=%v", got, ok)
	}
	if _, ok := m.SessionForSurfaceClient("emby", 7, "jf-dev", 42); ok {
		t.Fatal("other surface")
	}
}

// A client can hold a prepared variant next to the source it opened. The
// opened source is the one a mid-play subtitle download must join.
func TestSessionForSurfaceClientPrefersOpenedSource(t *testing.T) {
	now := time.Unix(1, 0)
	m := &Manager{
		byIdent: map[identity]*session{},
		now:     func() time.Time { return now },
	}
	for i, variant := range []string{"rel-a", "rel-b", "rel-c", "rel-d"} {
		ident := identity{userID: 7, clientID: "jf-dev", key: 42, surface: "jellyfin", variant: variant, exact: true}
		m.byIdent[ident] = &session{id: "prepared-" + variant, ident: ident, preparedOnly: true, startedAt: now.Add(time.Duration(i+1) * time.Minute)}
	}
	opened := identity{userID: 7, clientID: "jf-dev", key: 42, surface: "jellyfin", variant: "rel-open", exact: true}
	m.byIdent[opened] = &session{id: "opened", ident: opened, startedAt: now}

	for range 20 {
		got, ok := m.SessionForSurfaceClient("jellyfin", 7, "jf-dev", 42)
		if !ok || got == nil || got.ID != "opened" || got.PreparedOnly {
			t.Fatalf("SessionForSurfaceClient = %+v, want the opened source", got)
		}
	}
}
