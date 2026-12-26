package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type pinHistoryIndexer struct{ releases []core.Release }

func (pinHistoryIndexer) Name() string { return "fake" }
func (f pinHistoryIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return f.releases, nil
}
func (pinHistoryIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrNotAvailable
}

// pinHistoryFixture returns a resolver with one complete release remembered
// from a search and a second release present only in resolver history, like
// the state after a restart. The history release is only known by its stub:
// ID, name, indexer and size, with no protocol or transport fields.
func pinHistoryFixture(t *testing.T) (*resolver.Service, *core.Title, *appResolverService) {
	t.Helper()
	title := &core.Title{
		Key: core.MovieKey(88001), Type: core.TypeMovie,
		Title: "Pin History", Year: 2020,
		Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	memRel := core.Release{
		ID: "mem-1", GUID: "mem-1", Indexer: "Fake", Name: "Pin.History.2020.1080p.WEB-DL.x264-GRP",
		Protocol: core.ProtocolTorrent, InfoHash: strings.Repeat("b", 40), Size: 4 << 30,
		PubDate: time.Now().Add(-24 * time.Hour),
	}
	histRel := core.Release{
		ID: "hist-1", GUID: "hist-1", Indexer: "Fake", Name: "Pin.History.2020.720p.WEB-DL.x264-GRP",
		Protocol: core.ProtocolTorrent, InfoHash: strings.Repeat("a", 40), Size: 2 << 30,
		PubDate: time.Now().Add(-24 * time.Hour),
	}
	svc := resolver.New(pinHistoryIndexer{releases: []core.Release{memRel}}, nil, nil, config.Defaults(t.TempDir()), resolver.Options{})
	t.Cleanup(func() { _ = svc.Close() })
	if _, err := svc.SearchReleases(context.Background(), title, resolver.SearchOptions{}); err != nil {
		t.Fatalf("search releases: %v", err)
	}
	svc.RecordDeliveredRelease(title.Key, title.Title, "", "", histRel, false, "test")
	if _, ok := svc.LookupRelease(histRel.ID); ok {
		t.Fatal("history release unexpectedly in resolver memory")
	}
	return svc, title, &appResolverService{a: &App{resolver: svc}}
}

func TestPinReleaseRejectsHistoryOnlyRelease(t *testing.T) {
	ctx := context.Background()
	svc, title, appSvc := pinHistoryFixture(t)

	// The read-only history fallback still resolves the stub by id.
	if _, ok := appSvc.LookupRelease("hist-1"); !ok {
		t.Fatal("history release not found by LookupRelease")
	}
	if err := appSvc.PinRelease(ctx, title.Key, "hist-1", ""); !errors.Is(err, resolver.ErrUnknownRelease) {
		t.Fatalf("PinRelease history-only err = %v, want %v", err, resolver.ErrUnknownRelease)
	}
	if pins := svc.Pins(); len(pins) != 0 {
		t.Fatalf("PinRelease created pins for a history-only release: %+v", pins)
	}
}

func TestPinReleasePinsInMemoryRelease(t *testing.T) {
	ctx := context.Background()
	svc, title, appSvc := pinHistoryFixture(t)

	if err := appSvc.PinRelease(ctx, title.Key, "mem-1", "from test"); err != nil {
		t.Fatalf("PinRelease in-memory err = %v", err)
	}
	pins := svc.Pins()
	if len(pins) != 1 || pins[0].Release.ID != "mem-1" {
		t.Fatalf("pins = %+v, want one pin for mem-1", pins)
	}
	if pins[0].Release.Protocol != core.ProtocolTorrent || pins[0].Release.InfoHash != strings.Repeat("b", 40) {
		t.Fatalf("pinned release lost transport fields: %+v", pins[0].Release)
	}
}
