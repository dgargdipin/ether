package plex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

type watchRefreshExperience struct {
	splitShowsExperience
	db      *sql.DB
	release <-chan struct{}
}

const watchRefreshViewsSQL = "SELECT 42"

func (e watchRefreshExperience) PublishedViews(ctx context.Context) ([]frontend.View, error) {
	if store.QueryStatsFrom(ctx) != nil {
		<-e.release
	}
	var value int
	if err := e.db.QueryRowContext(ctx, watchRefreshViewsSQL).Scan(&value); err != nil {
		return nil, err
	}
	return e.splitShowsExperience.PublishedViews(ctx)
}

func TestSeriesWatchRefreshSharesReadsAndKeepsEpisodeNotifications(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := t.Context()
	db := store.OpenTest(t)
	watch := state.New(db, state.Options{})
	defer watch.Close(ctx)
	var membershipReads atomic.Int32
	release := make(chan struct{})
	exp := watchRefreshExperience{
		splitShowsExperience: splitShowsExperience{Experience: f.srv.exp(), split: breakingBad.Key, queries: &membershipReads},
		db:                   db, release: release,
	}
	adapter := Frontend{Server: f.srv, WatchRefresh: experience.BindWatchRefresh(watch)}
	instance, err := adapter.Mount(ctx, frontend.Host{Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close(ctx)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	subscribe := func(viewer *core.User) *subscriber {
		sub, ok := f.srv.notifier.subscribe([]string{"timeline"}, viewer)
		if !ok {
			t.Fatal("notification subscription failed")
		}
		return sub
	}
	owner, friend := subscribe(&ownerUser), subscribe(&friendUser)
	defer f.srv.notifier.unsubscribe(owner)
	defer f.srv.notifier.unsubscribe(friend)

	request, cancel := context.WithCancel(ctx)
	var queued lifecycle.Activity
	measured, stats := store.WithQueryStats(perftrace.WithBackgroundWork(request, &queued))
	stats.TrackAllStatements()
	keys := []core.RatingKey{bbE1.Key, bbE2.Key}
	err = watch.UnscrobbleMany(state.WithOrigin(measured, state.Origin{Surface: "jellyfin"}), ownerUser.ID, keys)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if queued.Idle() == nil {
		t.Fatal("committed notification work is missing from the request")
	}
	unblock()
	if err := watch.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if queued.Idle() != nil {
		t.Fatal("notification work did not release the request")
	}
	for _, key := range keys {
		select {
		case msg := <-owner.ch:
			var body struct{ NotificationContainer model.NotificationContainer }
			if err := json.Unmarshal(msg.data, &body); err != nil {
				t.Fatal(err)
			}
			entries := body.NotificationContainer.TimelineEntry
			if len(entries) != 1 || entries[0].ItemID != key.String() || entries[0].SectionID != "11" ||
				entries[0].ParentItemID != bbS1.Key.String() || entries[0].RootItemID != breakingBad.Key.String() {
				t.Fatalf("notification for %s: %s", key, msg.data)
			}
		default:
			t.Fatalf("missing notification for %s", key)
		}
	}
	select {
	case <-owner.ch:
		t.Fatal("duplicate watch notification")
	case <-friend.ch:
		t.Fatal("another viewer received the watch notification")
	default:
	}
	var views int64
	for _, stmt := range stats.Statements() {
		if stmt.SQL == watchRefreshViewsSQL {
			views += stmt.Count
		}
	}
	if views != 1 || membershipReads.Load() != 2 {
		t.Fatalf("request recorded %d view reads and %d membership reads, want 1 and 2", views, membershipReads.Load())
	}
}

func TestFrontendWatchSubscriptionFollowsMount(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	watch := state.New(store.OpenTest(t), state.Options{})
	defer watch.Close(ctx)
	adapter := Frontend{Server: f.srv, WatchRefresh: experience.BindWatchRefresh(watch)}
	sub, ok := f.srv.notifier.subscribe([]string{"timeline"}, &ownerUser)
	if !ok {
		t.Fatal("notification subscription failed")
	}
	defer f.srv.notifier.unsubscribe(sub)
	change := func(surface core.Protocol, want bool) {
		t.Helper()
		if err := watch.Scrobble(state.WithOrigin(ctx, state.Origin{Surface: surface, SuppressMetadataRefresh: surface == "plex"}), ownerUser.ID, core.MovieKey(5)); err != nil {
			t.Fatal(err)
		}
		// Subscribers run on their own queues; wait for this event to land.
		if err := watch.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sub.ch:
			if !want {
				t.Fatal("unexpected refresh while disabled or from Plex")
			}
		default:
			if want {
				t.Fatal("missing cross-surface refresh")
			}
		}
		select {
		case <-sub.ch:
			t.Fatal("duplicate refresh")
		default:
		}
	}
	change("jellyfin", false)
	for range 2 {
		instance, err := adapter.Mount(ctx, frontend.Host{})
		if err != nil {
			t.Fatal(err)
		}
		change("plex", false)
		change("jellyfin", true)
		if err := instance.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if err := instance.Close(ctx); err != nil {
			t.Fatal(err)
		}
		change("emby", false)
	}
}

// Use a distinct embedded field name so it does not shadow Sessions().
type mountSessionContract = frontend.Sessions
type mountSessions struct{ mountSessionContract }

var _ frontend.Sessions = (*mountSessions)(nil)

type heldArtworkTransport struct{ started, release chan struct{} }

func (t heldArtworkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	close(t.started)
	<-t.release
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("held-artwork"))}, nil
}

func TestFrontendRetainsActiveRequestSessionAndImmutableHostOnRemount(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	firstHost, secondHost := &mountSessions{}, &mountSessions{}
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseRequest := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseRequest()
	f.srv.setImages(newFixtureArtworkCache(1024, &http.Client{Transport: heldArtworkTransport{started, release}}))
	adapter := Frontend{Server: f.srv}
	first, err := adapter.Mount(ctx, frontend.Host{Sessions: firstHost})
	if err != nil {
		t.Fatal(err)
	}
	// Preserve a currently playing protocol session across a routing toggle.
	id := trackID(ownerUser.ID, "client", "active")
	f.srv.sessions.ensure(id, 17)
	f.srv.sessions.update(id, func(e *playEntry) {
		e.user = ownerUser
		e.key = fightClub.Key
		e.state = "playing"
		e.updatedAt = time.Now()
	})
	response := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/library/metadata/"+fightClub.Key.String()+"/poster", nil)
	request.Header.Set("X-Plex-Token", ownerToken)
	done := make(chan struct{})
	go func() { first.Handler().ServeHTTP(response, request); close(done) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		releaseRequest()
		t.Fatal("request did not reach image source")
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if f.srv.ctx.Err() != nil || !f.srv.sessions.has(id) {
		t.Fatal("unmount destroyed retained server/session")
	}
	second, err := adapter.Mount(ctx, frontend.Host{Sessions: secondHost})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(ctx)
	oldBroker, err := first.(*plexInstance).sessionBroker()
	if err != nil || oldBroker != firstHost {
		t.Fatal("old mount scope changed")
	}
	newBroker, err := second.(*plexInstance).sessionBroker()
	if err != nil || newBroker != secondHost {
		t.Fatal("new mount scope missing")
	}
	if first.(*plexInstance).server != second.(*plexInstance).server {
		t.Fatal("remount replaced active server")
	}
	releaseRequest()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("held request did not finish")
	}
	if response.Code != 200 || response.Body.String() != "held-artwork" {
		t.Fatalf("held request: %d %q", response.Code, response.Body.String())
	}
	if _, err := (&plexInstance{}).sessionBroker(); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("nil host was not fail closed: %v", err)
	}
}

func TestFrontendCancelledMountDoesNotConstructOrSubscribe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	adapter := Frontend{NewServer: func() (*Server, error) { called = true; return nil, nil }}
	if _, err := adapter.Mount(ctx, frontend.Host{}); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("cancelled mount called factory=%v err=%v", called, err)
	}
}
