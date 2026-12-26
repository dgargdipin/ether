package plex

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type titlePageTestSource struct {
	testEditions
	lookups atomic.Int64
	refills atomic.Int64
	run     func(context.Context, frontend.ResolveRequest)
	info    frontend.MediaInfo
}

func (*titlePageTestSource) Variants(context.Context, frontend.ResolveRequest, int) ([]frontend.ReleaseVariant, error) {
	return nil, nil
}

func (s *titlePageTestSource) RefillSearchCache(*frontend.Title) <-chan struct{} {
	s.refills.Add(1)
	return nil
}

func (s *titlePageTestSource) LookupTitlePage(ctx context.Context, req frontend.ResolveRequest, _ bool) (frontend.MediaInfo, bool) {
	s.lookups.Add(1)
	if s.run != nil {
		s.run(ctx, req)
	}
	return s.info, len(s.info.Streams) != 0
}

type titlePageTestPlayback struct {
	*fakePlayback
	warms atomic.Int64
}

func (p *titlePageTestPlayback) Prewarm(context.Context, *frontend.User, frontend.RatingKey, frontend.ClientCaps, frontend.PrewarmOptions) bool {
	p.warms.Add(1)
	return true
}

func TestTitlePageLatestPerDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(func(d *testServerDeps) { d.DisableEnrichment = true })
		defer f.srv.Close()
		saved := f.srv.testConfig()
		f.srv.setTestConfig(func() frontend.HostConfig {
			cfg := saved()
			cfg.Resolver.SearchAllOnTitleOpen = true
			return cfg
		})
		type waitStep struct {
			ctx     context.Context
			elapsed chan struct{}
		}
		waits := make(chan waitStep, 4)
		f.srv.titlePages.wait = func(ctx context.Context, _ time.Duration) bool {
			step := waitStep{ctx: ctx, elapsed: make(chan struct{})}
			waits <- step
			select {
			case <-step.elapsed:
				return true
			case <-ctx.Done():
				return false
			}
		}
		type startedLookup struct {
			ctx context.Context
			key frontend.RatingKey
		}
		started := make(chan startedLookup, 1)
		source := &titlePageTestSource{run: func(ctx context.Context, req frontend.ResolveRequest) {
			started <- startedLookup{ctx: ctx, key: req.Title.Key}
			<-ctx.Done()
		}}
		f.srv.setVariants(source)
		first := &Request{User: &ownerUser, Product: "Plex for Android (TV)", ClientID: "tv"}
		other := &Request{User: &ownerUser, Product: "Plex for iOS", ClientID: "phone"}
		schedule := func(pr *Request, title *frontend.Title) waitStep {
			f.srv.scheduleTitlePage(pr, title, true, f.srv.titlePages.order.Add(1))
			synctest.Wait()
			select {
			case step := <-waits:
				return step
			default:
				t.Fatal("page did not enter debounce")
				return waitStep{}
			}
		}

		dropped := schedule(first, &bbE1)
		unrelated := schedule(other, &fightClub)
		running := schedule(first, &bbE2)
		if dropped.ctx.Err() != context.Canceled || unrelated.ctx.Err() != nil {
			t.Fatal("replacement must cancel only the same device's earlier debounce")
		}
		close(running.elapsed)
		synctest.Wait()
		var runningLookup startedLookup
		select {
		case runningLookup = <-started:
			if runningLookup.key != bbE2.Key {
				t.Fatalf("started %v, want the latest episode", runningLookup.key)
			}
		default:
			t.Fatal("latest episode did not start")
		}
		schedule(first, &alien)
		if runningLookup.ctx.Err() != context.Canceled || unrelated.ctx.Err() != nil || source.lookups.Load() != 1 {
			t.Fatal("replacement must cancel only the same device's running lookup")
		}
	})
}

func TestTitlePageTriggerAndLeanRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(func(d *testServerDeps) { d.DisableEnrichment = true })
		defer f.srv.Close()
		source := &titlePageTestSource{info: frontend.MediaInfo{Streams: []frontend.StreamInfo{
			{Type: "video", Codec: "h264", Width: 1280, Height: 720},
			{Type: "audio", Codec: "aac", Channels: 2},
		}}}
		f.srv.setVariants(source)
		playback := &titlePageTestPlayback{fakePlayback: f.playback}
		f.srv.d.Playback = playback
		f.srv.titlePages.wait = func(context.Context, time.Duration) bool { return true }

		const detailOptions = "?includeExtras=1&includeRelated=1"
		movie := "/library/metadata/" + fightClub.Key.String()
		for _, tc := range []struct{ path, product, app string }{
			{movie + detailOptions, "Tracearr", ""},
			{movie + detailOptions, "Tracearr library sync", "Plex"},
			{movie + detailOptions, "Plex for Android (TV)", "Tracearr"},
			{"/library/metadata/" + bbS1.Key.String() + detailOptions, "Plex for Android (TV)", ""},
			{"/library/metadata/" + bbS1.Key.String() + "/children" + detailOptions, "Plex for Android (TV)", ""},
			{movie + "," + alien.Key.String() + detailOptions, "Plex for Android (TV)", ""},
		} {
			f.get(t, tc.path, "X-Plex-Product", tc.product, "X-Plex-App-Name", tc.app)
		}
		synctest.Wait()
		if got := source.lookups.Load(); got != 0 {
			t.Fatalf("tools, batches and seasons scheduled %d lookups", got)
		}

		headers := []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Client-Identifier", "tv"}
		if r := f.get(t, movie+detailOptions, headers...); r.Code != http.StatusOK {
			t.Fatalf("opening page: %d %s", r.Code, r.Body.String())
		}
		synctest.Wait()
		if got := source.lookups.Load(); got != 1 {
			t.Fatalf("page opened %d lookups, want 1", got)
		}
		refills, warms := source.refills.Load(), playback.warms.Load()
		if r := f.get(t, movie, headers...); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `videoResolution="720"`) {
			t.Fatalf("lean refresh did not render the looked-up facts: %d %s", r.Code, r.Body.String())
		}
		synctest.Wait()
		if source.lookups.Load() != 1 || source.refills.Load() != refills || playback.warms.Load() != warms {
			t.Fatal("lean refresh started a lookup, refill or old warm-up")
		}
	})
}
