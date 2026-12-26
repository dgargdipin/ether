package plex

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type liveHomeLineup struct {
	discoveryLineup
	asked []string
}

func (l *liveHomeLineup) LiveHomeShelves(_ context.Context, _ *frontend.Viewer, now time.Time, _ int, kinds ...string) (map[string]frontend.LiveHomeShelf, error) {
	l.asked = append(l.asked, kinds...)
	out := map[string]frontend.LiveHomeShelf{}
	for _, kind := range kinds {
		out[kind] = frontend.LiveHomeShelf{
			Channels: []frontend.LiveTVChannel{{ID: "7", Number: "7", Name: "Seven", Enabled: true}, {ID: "9", Number: "9", Name: "Nine", Enabled: true}},
			Programmes: []frontend.LiveTVProgramme{
				{ID: "7-now", ChannelID: "7", Start: now.Add(-time.Hour), End: now.Add(time.Hour), Item: frontend.LiveTVItem{Title: "On now"}},
				{ID: "9-later", ChannelID: "9", Start: now.Add(time.Hour), End: now.Add(2 * time.Hour), Item: frontend.LiveTVItem{Title: "Later"}},
			},
		}
	}
	return out, nil
}

func (*liveHomeLineup) NoteClientActivity() {}

func (*liveHomeLineup) LiveHomeRevision(context.Context, *frontend.Viewer) string { return "1" }

// The paging key of a themed Live now shelf lists the airings on now for
// that row only; rows that are not Live now sources are not found.
func TestLiveHomeRowRoute(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	l := &liveHomeLineup{}
	f.srv.setLiveTV(l)
	f.srv.setTestSubscription(true)

	rec := f.get(t, liveProviderPath+"/home/"+frontend.LiveHomeFavourites, jsonAccept...)
	if rec.Code != http.StatusOK {
		t.Fatalf("favourites row: %d %s", rec.Code, rec.Body.String())
	}
	mc := decodeShelfContainer(t, rec.Body.Bytes())
	if mc.Size != 1 || len(mc.Metadata) != 1 || mc.Metadata[0].RatingKey != "7-now" {
		t.Fatalf("favourites row: size %d, %d cards", mc.Size, len(mc.Metadata))
	}
	if len(l.asked) != 1 || l.asked[0] != frontend.LiveHomeFavourites {
		t.Fatalf("asked for rows %v", l.asked)
	}
	if rec := f.get(t, liveProviderPath+"/home/not-a-live-row", jsonAccept...); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown row: %d", rec.Code)
	}
}
