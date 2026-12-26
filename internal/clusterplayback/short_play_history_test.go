package clusterplayback

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestShortPlayRecordsReleaseWithoutSampling(t *testing.T) {
	ctx := t.Context()
	start := time.Unix(1700000000, int64(750*time.Millisecond))
	var elapsed atomic.Int64
	now := func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	body := strings.Repeat("0123456789", 1<<17)
	manager, err := playback.New(playback.Deps{
		Catalog:    fixtureCatalog{},
		Resolver:   fixtureResolver{},
		Engine:     fixtureEngine{body: body},
		Transcoder: &fixtureEncoder{body: body},
		SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile {
			return core.QualityProfile{}
		},
	}, config.Defaults(t.TempDir()), playback.Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	db := store.OpenTest(t)
	history := stats.New(db, stats.Options{Now: now, Playback: manager})
	defer history.Close(ctx)
	unsubscribe := manager.Subscribe(history.ObservePlayback)
	defer unsubscribe()

	ps, err := manager.Prepare(ctx, &core.User{ID: 9}, core.MovieKey(1), core.ClientCaps{ClientID: "short-play"})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	manager.ServeRange(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil), ps.ID)
	if response.Code != http.StatusOK || response.Body.Len() != len(body) {
		t.Fatalf("direct play delivered status %d and %d bytes, want 200 and %d bytes", response.Code, response.Body.Len(), len(body))
	}
	elapsed.Store(int64(500 * time.Millisecond))
	manager.Stop(ps.ID)

	var name, releaseID string
	var started, ended, bytes int64
	if err := db.QueryRowContext(ctx, `SELECT release_name, release_id, started, ended, bytes FROM stats_plays WHERE id=?`, ps.ID).
		Scan(&name, &releaseID, &started, &ended, &bytes); err != nil {
		t.Fatal(err)
	}
	if name != "fixture.mkv" || releaseID != "fixture" || started != start.Unix() || ended != now().Unix() || bytes != int64(len(body)) {
		t.Fatalf("short play stored release %q (%q), started %d, ended %d, bytes %d", name, releaseID, started, ended, bytes)
	}
}
