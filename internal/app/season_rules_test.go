package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWithoutHiddenSeasonsHidesSpecials(t *testing.T) {
	t.Setenv("ETHER_SHOW_SPECIALS", "false")
	ctx := context.Background()
	db := store.OpenTest(t)
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{libraries: libs}
	show := core.ShowKey(4242)
	seasons := []core.Title{
		{Type: core.TypeSeason, ShowKey: show, Season: 0, Title: "Specials"},
		{Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1"},
		{Type: core.TypeSeason, ShowKey: show, Season: 2, Title: ""},
	}
	regularEpisode, _ := core.AllocatedKey(core.KindEpisode, 42)
	episodes := []core.Title{
		{Type: core.TypeEpisode, ShowKey: show, Season: 0, Episode: 1},
		{Key: regularEpisode, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, SeasonTitle: "Season 1"},
	}
	if got := a.withoutHiddenSeasons(ctx, seasons); len(got) != 2 {
		t.Fatalf("with default settings: %d seasons, want 2", len(got))
	}

	if got := a.withoutHiddenSeasons(ctx, episodes); len(got) != 1 || got[0].Key != regularEpisode {
		t.Fatalf("with default settings: want allocated regular episode, got %+v", got)
	}

	rule := core.LibraryExclusion{Name: "Hide specials", Action: "hide", MediaType: core.RuleMediaSeason, Match: "any", Rules: []core.CollectionRule{
		{Field: core.RuleFieldSeasonNumber, Op: "is", Value: json.RawMessage(`0`)},
		{Field: core.RuleFieldSeasonTitle, Op: "is", Value: json.RawMessage(`"Specials"`)},
	}}
	if err := libs.SetRules(ctx, core.LibraryShows, []core.LibraryExclusion{rule}, "show"); err != nil {
		t.Fatal(err)
	}
	got := a.withoutHiddenSeasons(ctx, seasons)
	if len(got) != 2 || got[0].Season != 1 || got[1].Season != 2 {
		t.Fatalf("seasons after Hide specials = %+v", got)
	}
	// An episode with no season name still counts as season 0's "Specials".
	eps := a.withoutHiddenSeasons(ctx, episodes)
	if len(eps) != 1 || eps[0].Season != 1 {
		t.Fatalf("episodes after Hide specials = %+v", eps)
	}
	showSpecials := true
	if err := libs.SetRuleSettings(ctx, core.LibraryShows, []core.LibraryExclusion{rule}, "show", &showSpecials); err != nil {
		t.Fatal(err)
	}
	if got := a.withoutHiddenSeasons(ctx, seasons); len(got) != 2 {
		t.Fatalf("explicit Hide over Show specials: %d seasons, want 2", len(got))
	}
	rule.Action = "show"
	showSpecials = false
	if err := libs.SetRuleSettings(ctx, core.LibraryShows, []core.LibraryExclusion{rule}, "show", &showSpecials); err != nil {
		t.Fatal(err)
	}
	if got := a.withoutHiddenSeasons(ctx, seasons); len(got) != 3 {
		t.Fatalf("explicit Show with specials off: %d seasons, want 3", len(got))
	}
	showSpecials = true
	if err := libs.SetRuleSettings(ctx, core.LibraryShows, nil, "show", &showSpecials); err != nil {
		t.Fatal(err)
	}
	if got := a.withoutHiddenSeasons(ctx, seasons); len(got) != 3 {
		t.Fatalf("after removing the rule: %d seasons, want 3", len(got))
	}
	showSpecials = false
	if err := libs.SetRuleSettings(ctx, core.LibraryShows, nil, "show", &showSpecials); err != nil {
		t.Fatal(err)
	}
	if got := a.withoutHiddenSeasons(ctx, seasons); len(got) != 2 || got[0].Season != 1 || got[1].Season != 2 {
		t.Fatalf("with the switch off: got %+v, want both regular seasons", got)
	}
}
