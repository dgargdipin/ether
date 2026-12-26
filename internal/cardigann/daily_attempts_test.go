package cardigann

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDailyTorrentQueryUsesDateAndEpisodeNumber(t *testing.T) {
	r := &Runner{def: &Definition{}}
	req := core.SearchRequest{
		Type: core.TypeEpisode, Title: "Friday Night Showcase", Season: 28, Episode: 50,
		Released: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), Daily: true,
	}
	got := r.attempts(req, nil, []int{5030})
	if len(got) != 2 || got[1].season != 28 || got[1].ep != 50 || got[1].keywords != "Friday Night Showcase S28E50" {
		t.Fatalf("daily queries = %v", got)
	}
	q := got[0]
	if q.q != "Friday Night Showcase 2026.12.11" || q.keywords != q.q || q.season != 0 || q.ep != 0 ||
		len(q.wanted) != 1 || q.wanted[0] != 5030 {
		t.Fatalf("daily query = %+v", q)
	}
}
