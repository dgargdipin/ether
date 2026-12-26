package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestClusterCleanupPreservesPlexRows(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	for _, protocol := range []any{nil, "plex"} {
		id := "legacy"
		if protocol != nil {
			id = "plex"
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO plex_sessions(id,node_id,user_id,session_key,data,updated_at,protocol) VALUES(?,?,?,?,?,?,?)`, id, "node", 1, 1, `{}`, 0, protocol); err != nil {
			t.Fatal(err)
		}
	}
	c := clusterStore{policy: testSessionPolicy, db: db, node: "node"}
	s := frontend.Session{ID: "broker", Protocol: "jellyfin", ViewerID: 1, Item: core.MovieKey(1), Device: core.Device{ID: "d", Client: "secret-token"}, MediaPath: "/grant-secret", StartedAt: time.Now()}
	if err := c.put(ctx, s, "source", core.Viewer{ID: 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var data, device string
	if err := db.QueryRowContext(ctx, `SELECT data,device_data FROM plex_sessions WHERE id=?`, s.ID).Scan(&data, &device); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(data+device, "secret") {
		t.Fatal("credential or grant persisted")
	}
	if err := c.expire(ctx, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plex_sessions`).Scan(&remaining); err != nil || remaining != 2 {
		t.Fatalf("expiry removed Plex rows: %d %v", remaining, err)
	}
	if err := c.put(ctx, s, "source", core.Viewer{ID: 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := c.cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plex_sessions`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("plex rows lost: %d, %v", count, err)
	}
	// A frontend may adopt the same Plex identity after another frontend's
	// decision, but a reused public ID cannot cross viewer or device scope.
	s.Protocol = "plex"
	if err := c.put(ctx, s, "decision-source", core.Viewer{ID: 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var originalKey int64
	if err := db.QueryRowContext(ctx, `SELECT session_key FROM plex_sessions WHERE id=?`, s.ID).Scan(&originalKey); err != nil {
		t.Fatal(err)
	}
	other := clusterStore{policy: testSessionPolicy, db: db, node: "other"}
	for _, mutate := range []func(*frontend.Session){
		func(s *frontend.Session) { s.ViewerID = 2 },
		func(s *frontend.Session) { s.Device.ID = "other-device" },
	} {
		changed := s
		mutate(&changed)
		if err := other.put(ctx, changed, "wrong-source", core.Viewer{ID: changed.ViewerID}, time.Now()); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("foreign Plex identity adopted: %v", err)
		}
	}
	if err := other.put(ctx, s, "start-source", core.Viewer{ID: 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var adoptedKey int64
	var node string
	if err := db.QueryRowContext(ctx, `SELECT node_id,session_key FROM plex_sessions WHERE id=?`, s.ID).Scan(&node, &adoptedKey); err != nil || node != "other" || adoptedKey != originalKey {
		t.Fatal("adoption changed session identity", node, adoptedKey, err)
	}
	s.Item = core.MovieKey(2)
	s.StartedAt = time.Now().UTC().Truncate(time.Millisecond)
	if err := other.put(ctx, s, "next-source", core.Viewer{ID: 1}, s.StartedAt); err != nil {
		t.Fatal(err)
	}
	var nextKey int64
	var nextData string
	if err := db.QueryRowContext(ctx, `SELECT session_key,data FROM plex_sessions WHERE id=?`, s.ID).Scan(&nextKey, &nextData); err != nil {
		t.Fatal(err)
	}
	var next clusterEntry
	if err := json.Unmarshal([]byte(nextData), &next); err != nil || nextKey == originalKey || next.Item != s.Item || !next.StartedAt.Equal(s.StartedAt) {
		t.Fatalf("replacement kept stale playback identity: %+v, key %d, err %v", next, nextKey, err)
	}
	if err := c.remove(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if owned, err := other.ownsExternal(ctx, s.ID); err != nil || !owned {
		t.Fatalf("previous node retired the replacement: owned %t, err %v", owned, err)
	}
	if err := other.remove(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := db.QueryRowContext(ctx, `SELECT active FROM plex_sessions WHERE id=?`, s.ID).Scan(&active); err != nil || active != 0 {
		t.Fatalf("stop did not mark row inactive: %d, %v", active, err)
	}

	idleAt := s.StartedAt.Add(-5 * 24 * time.Hour)
	s.ID = "orphan"
	s.StartedAt = idleAt
	if err := c.put(ctx, s, "lost-source", core.Viewer{ID: 1}, idleAt); err != nil {
		t.Fatal(err)
	}
	if err := other.expireExternal(ctx, time.Now().Add(-externalSessionIdle)); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT active FROM plex_sessions WHERE id=?`, s.ID).Scan(&active); err != nil || active != 0 {
		t.Fatalf("idle broker row was not retired: %d, %v", active, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT active FROM plex_sessions WHERE id='plex'`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("idle cleanup modified the native tracker: %d, %v", active, err)
	}

}

func TestClusterBrokerListsStopsAndOrdersReportsAcrossNodes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	hub := clusterbus.NewHub()
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, IsOwner: id == 1}, nil
	}
	mk := func(node string) *Broker {
		busNode := hub.Node(node)
		events := NewEventBus(busNode, active)
		t.Cleanup(events.Close)
		b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, DB: db, Cluster: busNode, Events: events, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 5}, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close(ctx) })
		return b
	}
	a, b := mk("a"), mk("b")
	viewer, device := &core.Viewer{ID: 2}, core.Device{ID: "phone"}
	p, err := a.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Item: core.MovieKey(1), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", PlanID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	owner := frontend.SessionAccess{Viewer: &core.Viewer{ID: 1}, Owner: true}
	list, err := b.Sessions(ctx, owner)
	if err != nil || len(list) != 1 || list[0].ID != s.ID || list[0].MediaPath != "" || list[0].Protocol != "jellyfin" {
		t.Fatalf("remote list: %+v %v", list, err)
	}
	if err := b.Stop(ctx, frontend.SessionAccess{Viewer: &core.Viewer{ID: 3}, Device: device, Protocol: "jellyfin"}, s.ID); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("foreign stop: %v", err)
	}
	target, err := a.deps.Events.Subscribe(ctx, frontend.EventScope{Viewer: viewer, Protocol: "jellyfin", Device: device, SessionID: s.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Command(ctx, &core.Viewer{ID: 1}, s.ID, frontend.Command{Kind: frontend.CommandPause}); err != nil {
		t.Fatal(err)
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "jellyfin"}
	progress := a.deps.Progress.(*fakeProgress)
	sources := a.deps.Playback.Sessions()
	if len(sources) != 1 {
		t.Fatal("missing playback source")
	}
	sources[0].Info.Duration = time.Hour
	for _, report := range []struct {
		broker   *Broker
		sequence uint64
		position time.Duration
	}{{a, 2, 2 * time.Minute}, {b, 1, time.Minute}, {b, 2, time.Minute}, {b, 3, 3 * time.Minute}, {a, 0, 4 * time.Minute}} {
		if err := report.broker.Report(ctx, access, s.ID, frontend.Timeline{Sequence: report.sequence, Position: report.position, State: "playing"}); err != nil {
			t.Fatal(err)
		}
	}
	if progress.calls != 3 || progress.position != 4*time.Minute || progress.duration != time.Hour {
		t.Fatalf("out-of-order progress: %+v", progress)
	}
	var last string
	if err := db.QueryRowContext(ctx, `SELECT report_sequence FROM plex_sessions WHERE id=?`, s.ID).Scan(&last); err != nil || last != "00000000000000000003" {
		t.Fatalf("stored sequence=%q err=%v", last, err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, report := range []struct {
		broker   *Broker
		sequence uint64
	}{{a, 4}, {b, 5}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- report.broker.Report(ctx, access, s.ID, frontend.Timeline{Sequence: report.sequence, Position: time.Duration(report.sequence) * time.Minute, State: "playing"})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if progress.position != 5*time.Minute {
		t.Fatalf("concurrent reports ended at %v", progress.position)
	}
	if err := db.QueryRowContext(ctx, `SELECT report_sequence FROM plex_sessions WHERE id=?`, s.ID).Scan(&last); err != nil || last != "00000000000000000005" {
		t.Fatalf("concurrent sequence=%q err=%v", last, err)
	}
	priorCalls := progress.calls
	if err := b.Report(ctx, access, s.ID, frontend.Timeline{Sequence: ^uint64(0), Position: 5 * time.Minute, Duration: time.Hour, State: "playing"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Report(ctx, access, s.ID, frontend.Timeline{Sequence: 3, Position: time.Minute, Duration: time.Hour, State: "playing"}); err != nil {
		t.Fatal(err)
	}
	if progress.calls != priorCalls+1 || progress.position != 5*time.Minute {
		t.Fatalf("uint64 sequence ordering: %+v", progress)
	}
	select {
	case event := <-target:
		if event.Command == nil || event.Command.Kind != frontend.CommandPause {
			t.Fatalf("remote command %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("remote command not delivered")
	}
	if err := b.Stop(ctx, owner, s.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate the peer observing the row removal before the retirement event.
	b.mu.Lock()
	delete(b.retired, s.ID)
	b.mu.Unlock()
	stoppedCalls := progress.calls
	if err := b.Report(ctx, access, s.ID, frontend.Timeline{Sequence: 1, State: "stopped"}); err != nil || progress.calls != stoppedCalls {
		t.Fatalf("late stopped report changed progress: %v", err)
	}
	list, err = a.Sessions(ctx, owner)
	if err != nil || len(list) != 0 {
		t.Fatalf("remote stop: %+v %v", list, err)
	}
	p, err = a.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Item: core.MovieKey(1), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
	if err != nil {
		t.Fatal(err)
	}
	superseded, err := a.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", PlanID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	p, err = a.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Item: core.MovieKey(1), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
	if err != nil {
		t.Fatal(err)
	}
	current, err := a.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", PlanID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Report(ctx, access, superseded.ID, frontend.Timeline{State: "stopped"}); err != nil {
		t.Fatalf("late report on other node: %v", err)
	}
	list, err = b.Sessions(ctx, owner)
	if err != nil || len(list) != 1 || list[0].ID != current.ID {
		t.Fatalf("supersession on other node: %+v %v", list, err)
	}
	playing := a.deps.Playback.Sessions()
	if len(playing) != 1 || !b.StopPlayback(ctx, playing[0].ID) {
		t.Fatal("owner Activity could not stop remote source")
	}
	list, err = a.Sessions(ctx, owner)
	if err != nil || len(list) != 0 {
		t.Fatalf("owner remote stop: %+v %v", list, err)
	}
}

func TestClusterSnapshotStartupConversionPreservesSessions(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Now().UTC()
	writer := clusterStore{policy: testSessionPolicy, db: db, node: "writer"}
	session := frontend.Session{ID: "old-session", ViewerID: 7, Protocol: "jellyfin", Item: core.MovieKey(42), Device: core.Device{ID: "phone"}, StartedAt: now}
	if err := writer.put(ctx, session, "source-session", core.Viewer{ID: 7}, now); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"id": session.ID, "user": map[string]any{"id": 7}, "key": session.Item, "startedAt": now, "sourceID": "source-session"})
	if _, err := db.Exec("UPDATE plex_sessions SET data=? WHERE id=?", string(raw), session.ID); err != nil {
		t.Fatal(err)
	}
	reader := clusterStore{policy: testSessionPolicy, db: db, node: "reader"}
	if n, err := reader.migrateEntries(ctx); err != nil || n != 1 {
		t.Fatalf("convert: %d %v", n, err)
	}
	if n, err := reader.migrateEntries(ctx); err != nil || n != 0 {
		t.Fatalf("repeat: %d %v", n, err)
	}
	rows, err := reader.list(ctx, now.Add(-time.Minute), nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("remote: %v %+v", err, rows)
	}
	got := rows[0]
	if got.session.ID != session.ID || got.session.Item != session.Item || got.session.ViewerID != 7 || got.session.Device.ID != "phone" || got.sourceID != "source-session" || !got.session.StartedAt.Equal(now) {
		t.Fatalf("session changed: %+v", got)
	}
}

func TestClusterQueuedPromotionKeepsRemoteOutgoingRow(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	oldNode := clusterStore{db: db, node: "a", policy: testSessionPolicy}
	newNode := clusterStore{db: db, node: "b", policy: testSessionPolicy}
	now := time.Now()
	viewer := core.Viewer{ID: 1}
	playing := frontend.Session{ID: "playing", ViewerID: 1, Protocol: "vela", Device: core.Device{ID: "device"}, Item: core.MovieKey(1)}
	if err := oldNode.put(ctx, playing, "old", viewer, now); err != nil {
		t.Fatal(err)
	}
	queued := playing
	queued.ID, queued.Item = "queued", core.MovieKey(2)
	if err := newNode.putPlayback(ctx, queued, "next", viewer, now, true); err != nil {
		t.Fatal(err)
	}
	if active, err := oldNode.active(ctx, playing.ID); err != nil || !active {
		t.Fatalf("prefetch changed current ownership: %v, %v", active, err)
	}
	promotedAt := now.Add(time.Second)
	if promoted, err := newNode.promoteQueued(ctx, queued, nil, promotedAt); err != nil || !promoted {
		t.Fatalf("queued item was not promoted: %v, %v", promoted, err)
	}
	if err := oldNode.touch(ctx, playing.ID, promotedAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var state int
	var updated int64
	if err := db.QueryRowContext(ctx, `SELECT active,updated_at FROM plex_sessions WHERE id=?`, playing.ID).Scan(&state, &updated); err != nil || state != 3 || updated != promotedAt.UnixMilli() {
		t.Fatalf("outgoing row state=%d updated=%d err=%v", state, updated, err)
	}
}

func TestClusterWebDAVKeepsIndependentFilesCurrent(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	firstNode := clusterStore{db: db, node: "first", policy: testSessionPolicy}
	secondNode := clusterStore{db: db, node: "second", policy: testSessionPolicy}
	viewer := core.Viewer{ID: 1}
	now := time.Now()
	first := frontend.Session{ID: "file-a", Protocol: "webdav", ViewerID: viewer.ID, Item: core.MovieKey(1), Device: core.Device{ID: "mount"}, StartedAt: now}
	second := first
	second.ID, second.Item = "file-b", core.MovieKey(2)
	if err := firstNode.put(ctx, first, "first-source", viewer, now); err != nil {
		t.Fatal(err)
	}
	if err := secondNode.put(ctx, second, "second-source", viewer, now); err != nil {
		t.Fatal(err)
	}
	for _, session := range []frontend.Session{first, second} {
		if current, err := firstNode.current(ctx, session.ID); err != nil || !current {
			t.Fatalf("file %d no longer current: %t, %v", session.Item, current, err)
		}
	}
}

func TestClusterMediaBrowserStaticReadsCoexistUntilPlayerHandoff(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	firstNode := clusterStore{db: db, node: "first", policy: testSessionPolicy}
	secondNode := clusterStore{db: db, node: "second", policy: testSessionPolicy}
	viewer := core.Viewer{ID: 1}
	now := time.Now()
	base := frontend.Session{Protocol: "jellyfin", ViewerID: viewer.ID, Device: core.Device{ID: "device"}, StartedAt: now}
	put := func(node clusterStore, id string, item core.RatingKey, raw bool) {
		t.Helper()
		session := base
		session.ID, session.Item, session.StaticRead = id, item, raw
		if err := node.put(ctx, session, id+"-source", viewer, now); err != nil {
			t.Fatal(err)
		}
	}
	current := func(id string, want bool) {
		t.Helper()
		if got, err := firstNode.current(ctx, id); err != nil || got != want {
			t.Fatalf("%s current = %t, want %t (%v)", id, got, want, err)
		}
	}
	put(firstNode, "player", 1, false)
	put(firstNode, "raw-a", 2, true)
	put(secondNode, "raw-b", 3, true)
	current("player", true)
	current("raw-a", true)
	current("raw-b", true)
	remote, err := firstNode.list(ctx, now, nil)
	if err != nil || len(remote) != 1 || !remote[0].session.StaticRead || remote[0].session.Device.ID != base.Device.ID {
		t.Fatalf("remote raw read lost its mode or device: %+v (%v)", remote, err)
	}
	if err := secondNode.retireOtherItems(ctx, viewer.ID, base.Protocol, base.Device.ID, 3); err != nil {
		t.Fatal(err)
	}
	current("player", false)
	current("raw-a", false)
	current("raw-b", true)
	put(firstNode, "next-player", 4, false)
	current("raw-b", false)
	current("next-player", true)
}
