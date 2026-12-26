package newznab

import (
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestUniqueSearchAttemptsPreservesDifferentWireQueries(t *testing.T) {
	client := New(config.Indexer{URL: "https://example.invalid/1/api"}, nil, Options{})
	generic := url.Values{"t": {"search"}, "q": {"Show S01"}, "cat": {"5000"}}
	tv := url.Values{"t": {"tvsearch"}, "q": {"Show S01"}, "cat": {"5000"}}
	otherCat := url.Values{"t": {"search"}, "q": {"Show S01"}, "cat": {"5030"}}
	got := client.uniqueSearchAttempts([]url.Values{generic, tv, generic, otherCat}, config.Identity{})
	if len(got) != 3 || got[0].Encode() != generic.Encode() ||
		got[1].Encode() != tv.Encode() || got[2].Encode() != otherCat.Encode() {
		t.Fatalf("distinct queries in original order: got %v", got)
	}
}

func TestDailySearchAttempts(t *testing.T) {
	req := core.SearchRequest{
		Type: core.TypeEpisode, Title: "Friday Night Showcase", Season: 28, Episode: 50, Daily: true,
		IDs: core.IDs{TVDB: 42}, Released: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
	}
	got := dailySearchAttempts(req, nil)
	if len(got) != 2 {
		t.Fatalf("attempts = %v", got)
	}
	if got[0].Get("t") != "tvsearch" || got[0].Get("season") != "2026" || got[0].Get("ep") != "12/11" || got[0].Get("tvdbid") != "42" {
		t.Errorf("structured query = %v", got[0])
	}
	if got[1].Get("t") != "search" || got[1].Get("q") != "Friday Night Showcase 2026.12.11" {
		t.Errorf("text query = %v", got[1])
	}
	req.Anime = true
	if got := dailySearchAttempts(req, nil); len(got) != 0 {
		t.Errorf("anime query = %v", got)
	}
	req.Anime, req.Daily = false, false
	if got := dailySearchAttempts(req, nil); len(got) != 0 {
		t.Errorf("regular episode date query = %v", got)
	}
}

func TestKnownDailyPrimaryUsesEachIndexersSupportedDateSearch(t *testing.T) {
	req := core.SearchRequest{
		Type: core.TypeEpisode, Title: "Friday Night Showcase", Season: 28, Episode: 50, Daily: true,
		IDs: core.IDs{TVDB: 42}, Released: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
	}
	client := New(config.Indexer{URL: "https://example.invalid/api"}, nil, Options{})
	caps := &Caps{TVAvail: true, TVParams: []string{"tvdbid", "season", "ep"}}
	primary := client.primarySearchAttempts(req, caps, searchCatDefault)
	if len(primary) < 3 || primary[0].Get("q") != "Friday Night Showcase 2026.12.11" ||
		primary[1].Get("season") != "28" || primary[1].Get("ep") != "50" ||
		primary[2].Get("season") != "2026" || primary[2].Get("ep") != "12/11" {
		t.Fatalf("date-first queries = %v", primary)
	}
	primary = client.primarySearchAttempts(req, &Caps{TVDisabled: true}, searchCatDefault)
	if len(primary) < 2 || primary[0].Get("q") != "Friday Night Showcase 2026.12.11" ||
		primary[1].Get("q") != "Friday Night Showcase S28E50" {
		t.Fatalf("text-only date query = %v", primary)
	}
	for _, query := range client.rescueAttempts(req, caps, false) {
		if query.Get("season") == "28" && query.Get("ep") == "50" && query.Get("tvdbid") == "42" {
			return
		}
	}
	t.Fatal("numbered identifier query did not survive in rescue")
}
