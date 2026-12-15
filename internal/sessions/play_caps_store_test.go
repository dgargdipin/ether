package sessions

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// A device's declared play caps outlive a restart: the first detail page
// after it warms with the same caps as before (Emby has no inferred-caps
// fallback), the load is logged, and a declaration older than playCapsTTL
// warms nothing.
func TestDeclaredPlayCapsSurviveRestart(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var nowMS atomic.Int64
	nowMS.Store(time.Now().UnixMilli())
	clock := func() time.Time { return time.UnixMilli(nowMS.Load()) }
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	newBroker := func(log *syncLog) (*Broker, *warmRecordingPlayback, func()) {
		events := NewEventBus(nil, active)
		pb := &warmRecordingPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
		var logger *slog.Logger
		if log != nil {
			logger = slog.New(slog.NewTextHandler(log, nil))
		}
		b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, DB: db, Now: clock, Logger: logger, Events: events, Playback: pb, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
			CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 40000 },
			OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: k, Type: core.TypeMovie}, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		return b, pb, func() { b.Close(ctx); events.Close() }
	}
	viewer, dev := &core.Viewer{ID: 1}, core.Device{ID: "emby-tv"}
	detail := frontend.PlanRequest{Viewer: viewer, Device: dev, Protocol: "emby", Item: core.MovieKey(2), Caps: core.ClientCaps{Product: "Emby", ClientID: "emby-tv"}}
	declared := core.ClientCaps{Product: "Emby", ClientID: "emby-tv", VideoCodecs: []string{"hevc", "h264"}, MaxHeight: 2160, HDR10: true, MaxBitrateKbps: 80000, DeviceMaxHeight: 2160, MaxHeightSource: "declaration"}

	first, pb1, close1 := newBroker(nil)
	if first.WarmDetail(ctx, detail) {
		t.Fatal("warmed before any declaration")
	}
	if _, err := first.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: dev, Protocol: "emby", Item: core.MovieKey(1), Caps: declared, Intent: frontend.PlayIntent{DeclaredCaps: true, Options: core.DecideOptions{DirectPlay: true}}}); err != nil {
		t.Fatal(err)
	}
	if !first.WarmDetail(ctx, detail) || len(pb1.warmed) != 1 {
		t.Fatal("declared caps did not warm")
	}
	before := pb1.warmed[0]
	close1()

	log := &syncLog{}
	restarted, pb2, close2 := newBroker(log)
	defer close2()
	if !restarted.WarmDetail(ctx, detail) || len(pb2.warmed) != 1 {
		t.Fatal("first detail page after a restart warmed nothing")
	}
	if !reflect.DeepEqual(pb2.warmed[0], before) {
		t.Fatalf("restored caps differ:\nbefore %+v\nafter  %+v", before, pb2.warmed[0])
	}
	if !strings.Contains(log.String(), "play caps loaded from database") || strings.Contains(log.String(), "emby-tv") {
		t.Fatalf("load not logged, or logged the device: %s", log.String())
	}

	nowMS.Add((playCapsTTL + time.Hour).Milliseconds())
	expired, pb3, close3 := newBroker(nil)
	defer close3()
	if expired.WarmDetail(ctx, detail) || len(pb3.warmed) != 0 {
		t.Fatal("an expired declaration warmed")
	}
	if n, err := expired.Prune(ctx); err != nil || n < 1 {
		t.Fatalf("expired declaration not pruned: %d, %v", n, err)
	}
}

type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
