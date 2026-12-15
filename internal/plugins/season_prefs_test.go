package plugins

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestSeasonPrefsHideOccasionsForOneViewer(t *testing.T) {
	choice, err := ParseSeasonsReply([]byte(`{
		"viewerChoice": true,
		"occasions": [
			{"id": "spring", "name": "Spring", "when": {"months": [4]}},
			{"id": "birthday", "name": "Birthday", "priority": 100, "viewers": [7],
			 "when": {"dates": [{"from": "04-10", "to": "04-10", "yearly": true}]}}
		]
	}`))
	if err != nil || !choice.ViewerChoice {
		t.Fatalf("parse: %+v %v", choice, err)
	}
	fixed, _ := ParseSeasonsReply([]byte(`{"occasions": [{"id": "easter", "name": "Easter", "priority": -1, "when": {"months": [4]}}]}`))
	replies := map[string]SeasonsReply{"a.seasons": choice, "b.fixed": fixed}
	april10 := time.Date(2027, 4, 10, 12, 0, 0, 0, time.Local)

	// Switching the winner off shows the next occasion in line.
	off := SeasonPrefs{Off: []string{SeasonChoiceKey("a.seasons", "birthday")}}
	if s := pickSeason(replies, 7, SeasonSurfacePortal, april10, off); s == nil || s.ID != "spring" {
		t.Fatalf("birthday off: %+v", s)
	}
	// All off hides every occasion of plugins that let viewers choose, but
	// not a plugin that keeps the server's choice.
	if s := pickSeason(replies, 7, SeasonSurfacePortal, april10, SeasonPrefs{AllOff: true}); s == nil || s.ID != "easter" {
		t.Fatalf("all off: %+v", s)
	}
	// Shared surfaces (viewer 0) never read a viewer's choice.
	if s := pickSeason(replies, 0, SeasonSurfaceJellyfin, april10, SeasonPrefs{AllOff: true}); s == nil || s.ID != "spring" {
		t.Fatalf("shared surface: %+v", s)
	}

	choices := seasonChoices(replies, 8, april10)
	if len(choices) != 1 || choices[0].Key != "a.seasons/spring" || !choices[0].Active {
		t.Fatalf("choices for viewer 8: %+v", choices)
	}
	if got := seasonChoices(replies, 7, april10); len(got) != 2 {
		t.Fatalf("choices for viewer 7: %+v", got)
	}
}

func TestSeasonPrefsStore(t *testing.T) {
	ctx := context.Background()
	m := &Manager{store: &storage{db: store.OpenTest(t)}}
	if p, err := m.SeasonPrefs(ctx, 5); err != nil || p.AllOff || len(p.Off) != 0 {
		t.Fatalf("default prefs: %+v %v", p, err)
	}
	saved, err := m.SetSeasonPrefs(ctx, 5, SeasonPrefs{Off: []string{"a.seasons/spring", "a.seasons/spring", "bad", "a.seasons/Bad Id", " b.fixed/easter "}})
	if err != nil || len(saved.Off) != 2 || saved.Off[0] != "a.seasons/spring" || saved.Off[1] != "b.fixed/easter" {
		t.Fatalf("save: %+v %v", saved, err)
	}
	if _, err := m.SetSeasonPrefs(ctx, 5, SeasonPrefs{AllOff: true, Off: saved.Off}); err != nil {
		t.Fatal(err)
	}
	if p, _ := m.SeasonPrefs(ctx, 5); !p.AllOff || len(p.Off) != 2 {
		t.Fatalf("read back: %+v", p)
	}
	if p, _ := m.SeasonPrefs(ctx, 6); p.AllOff {
		t.Fatal("prefs leak to another viewer")
	}
	if _, err := m.SetSeasonPrefs(ctx, 0, SeasonPrefs{}); err == nil {
		t.Fatal("viewer 0 has no prefs")
	}
}

func TestSeasonPrefsKeepLockedOccasionsOn(t *testing.T) {
	reply, err := ParseSeasonsReply([]byte(`{
		"viewerChoice": true,
		"occasions": [
			{"id": "spring", "name": "Spring", "when": {"months": [4]}},
			{"id": "mascot", "name": "Mascot", "priority": 95, "locked": true,
			 "when": {"dates": [{"from": "04-10", "to": "04-10", "yearly": true}]}}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	replies := map[string]SeasonsReply{"a.seasons": reply}
	april10 := time.Date(2027, 4, 10, 12, 0, 0, 0, time.Local)
	for name, prefs := range map[string]SeasonPrefs{
		"switched off": {Off: []string{SeasonChoiceKey("a.seasons", "mascot")}},
		"all off":      {AllOff: true},
	} {
		if s := pickSeason(replies, 7, SeasonSurfacePortal, april10, prefs); s == nil || s.ID != "mascot" {
			t.Fatalf("%s: %+v", name, s)
		}
	}
	// With everything off, the next day shows nothing again.
	if s := pickSeason(replies, 7, SeasonSurfacePortal, april10.AddDate(0, 0, 1), SeasonPrefs{AllOff: true}); s != nil {
		t.Fatalf("all off on another day: %+v", s)
	}
	choices := seasonChoices(replies, 7, april10)
	if len(choices) != 2 || choices[0].Locked || !choices[1].Locked {
		t.Fatalf("choices: %+v", choices)
	}
}
