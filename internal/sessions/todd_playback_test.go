package sessions

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestStoredBufferingReportDoesNotWaitForOwner(t *testing.T) {
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, Events: events, ActiveViewer: active,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key}, nil
		},
		Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2},
		Progress: &fakeProgress{}, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	const client = "tv"
	viewer, device := &core.Viewer{ID: 2}, core.Device{ID: client}
	ctx := frontend.WithTimelineStored(t.Context())
	p, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "silo", Item: core.MovieKey(1), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "silo", PlanID: p.ID})
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		unlock, err := b.gates.Acquire(ctx, ownerGateKey(viewer.ID, clientKey(s.Protocol, device)))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		reportCtx := frontend.WithTimelineStored(context.Background())
		go func() {
			done <- b.Report(reportCtx, frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: s.Protocol}, s.ID, frontend.Timeline{State: "buffering"})
		}()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		default:
			t.Error("buffering report waited for the admission gate")
		}
		unlock()
	})
}

func TestVersionTouchDoesNotWaitForCommitOrQueueSpace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flows := NewVersionFlows(ctx, nil)
		key := VersionFlowKey{UserID: 1, ClientID: "tv", Key: core.MovieKey(1)}
		done := make(chan error, 1)
		go func() {
			for range cap(flows.commands) + 1 {
				if _, err := flows.Call(ctx, key, nil, VersionTouch, time.Now(), 0); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("touch waited for the version-flow worker")
		}
		if len(flows.commands) != cap(flows.commands) {
			t.Fatal("touch did not enqueue renewals")
		}
	})
}
