package sessions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestTrailerPreviewPurposeIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 0}
	progress := &fakeProgress{}
	var picture *frontend.ActivePicture
	timeline := 0
	fills := 0
	cold := make(chan struct{})
	path := filepath.Join(t.TempDir(), "trailer.mp4")
	if err := os.WriteFile(path, []byte("preview bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Playback: pb, Progress: progress, ActiveViewer: active, Events: events, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, Now: func() time.Time { return now }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) { timeline++ }, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, PreviewSource: func(ctx context.Context, _ *core.Viewer, title *core.Title, _ string) (PreviewSource, error) {
		if title.Key == core.MovieKey(99) {
			select {
			case <-cold:
			case <-ctx.Done():
				return PreviewSource{}, ctx.Err()
			}
		}
		fills++
		return PreviewSource{MIMEType: "video/mp4", SourceGeneration: "internal-hash", Open: func() (*os.File, error) { return os.Open(path) }, ActivePicture: func() *frontend.ActivePicture { return picture }}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	req := PreviewRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "device"}, Protocol: "vela", Item: core.MovieKey(1), IdempotencyKey: "focus-1"}
	// Exercise the wrapper used by real adapters too.
	previews := BindSurface(b, "vela").(frontend.TrailerPreviews)
	status := BindSurface(b, "vela").(frontend.TrailerPreviewStatuses)
	if _, err := status.TrailerPreviewStatus(ctx, req); err != nil || fills != 0 || len(b.previewPreparations) != 0 {
		t.Fatal("status started preparation", err)
	}
	result, err := previews.TrailerPreview(ctx, req)
	if err != nil || result.State != "ready" {
		t.Fatal(result, err)
	}
	grant := result.Grant
	if grant.Purpose != "preview" || grant.SourceGeneration != 1 || grant.SeekGeneration != 1 || grant.ActivePicture != nil {
		t.Fatal("wrong grant purpose/generations", grant)
	}
	picture = &frontend.ActivePicture{Y: 0.125, Width: 1, Height: 0.75}
	retry, err := status.TrailerPreviewStatus(ctx, req)
	if err != nil || retry.Grant.SessionID != grant.SessionID || retry.Grant.ActivePicture != picture || fills != 1 {
		t.Fatal("idempotent retry changed grant", retry, err)
	}
	access := frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: req.Protocol}
	if err = b.Report(ctx, access, grant.SessionID, frontend.Timeline{Position: time.Minute, Duration: time.Minute, State: "playing"}); err != nil {
		t.Fatal(err)
	}
	if timeline != 0 || progress.calls != 0 || pb.prepares != 0 || pb.estimates != 0 {
		t.Fatal("preview reached library playback/progress", timeline, progress.calls, pb.prepares, pb.estimates)
	}
	serve := func(g *frontend.TrailerPreviewGrant, a *frontend.SessionAccess) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, g.URL, nil)
		if a == nil {
			b.ServeMedia(w, r)
		} else {
			b.ServeMediaAccess(w, r, *a)
		}
		return w.Code
	}
	if rows := b.ShortMediaSessions(); len(rows) != 0 {
		t.Fatalf("unused preview grant counted as activity: %+v", rows)
	}
	if code := serve(grant, &access); code != 200 {
		t.Fatal("preview not playable", code)
	}
	if rows := b.ShortMediaSessions(); len(rows) != 1 || rows[0].ID != grant.SessionID {
		t.Fatalf("recent preview delivery missing: %+v", rows)
	}
	// A resume before the idle deadline renews the grant beyond the original
	// two-minute cutoff, even if the broker prunes between requests.
	for range 2 {
		now = now.Add(90 * time.Second)
		if rows := b.ShortMediaSessions(); len(rows) != 0 {
			t.Fatalf("idle preview still counts as activity: %+v", rows)
		}
		b.mu.Lock()
		b.prunePreviewsLocked()
		b.mu.Unlock()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, grant.URL, nil)
		r.Header.Set("Range", "bytes=8-")
		b.ServeMediaAccess(w, r, access)
		if w.Code != http.StatusPartialContent || w.Body.String() != "bytes" {
			t.Fatal("preview range resume failed", w.Code, w.Body.String())
		}
	}
	wrong := access
	wrong.Viewer = &core.Viewer{ID: 2}
	if code := serve(grant, &wrong); code != 404 {
		t.Fatal("cross-viewer grant accepted", code)
	}
	if err = b.Stop(ctx, wrong, grant.SessionID); err != core.ErrUnauthorized {
		t.Fatal("cross-viewer stop accepted", err)
	}
	req.IdempotencyKey = "focus-2"
	req.Item = core.MovieKey(2)
	replacement, err := previews.TrailerPreview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if code := serve(grant, nil); code != http.StatusResetContent {
		t.Fatal("replaced grant survived", code)
	}
	list, err := b.Sessions(ctx, access)
	if err != nil || len(list) != 1 || list[0].Purpose != "preview" {
		t.Fatal("preview missing from stop-command scope", list, err)
	}
	if err = b.Command(ctx, req.Viewer, replacement.Grant.SessionID, frontend.Command{Kind: frontend.CommandStop}); err != nil {
		t.Fatal(err)
	}
	if code := serve(replacement.Grant, nil); code != http.StatusResetContent {
		t.Fatal("stopped grant survived", code)
	}
	req.IdempotencyKey = "focus-3"
	expired, err := previews.TrailerPreview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Minute)
	if code := serve(expired.Grant, nil); code != http.StatusResetContent {
		t.Fatal("expired grant survived", code)
	}
	// Cold focus must return promptly without promising a grant. A fresh poll
	// can issue a grant only after preparation completes and policy is rechecked.
	req.Item, req.IdempotencyKey = core.MovieKey(99), "cold-focus"
	preparing, err := previews.TrailerPreview(ctx, req)
	if err != nil || preparing.State != "preparing" || preparing.Grant != nil {
		t.Fatal("cold focus blocked or fabricated a grant", preparing, err)
	}
	if polled, err := status.TrailerPreviewStatus(ctx, req); err != nil || polled.State != "preparing" {
		t.Fatal("pending status changed", polled, err)
	}
	b.mu.Lock()
	done := b.previewPreparations[trailerIdentity(req.Viewer.ID, req, "preview").slot].done
	b.mu.Unlock()
	close(cold)
	<-done
	ready, err := status.TrailerPreviewStatus(ctx, req)
	if err != nil || ready.State != "ready" || ready.Grant == nil {
		t.Fatal("prepared focus did not become ready", ready, err)
	}

	t.Run("full trailer playback", func(t *testing.T) {
		extra := core.ExtraKey(7)
		b.deps.ExtraLookup = func(key core.RatingKey) (frontend.Extra, bool) {
			return frontend.Extra{Key: extra, ParentKey: core.MovieKey(1), Kind: "trailer"}, key == extra
		}
		b.deps.ExtraSource = func(ctx context.Context, v *core.Viewer, title *core.Title, key core.RatingKey, lang string) (PreviewSource, error) {
			if title.Key != core.MovieKey(1) || key != extra {
				t.Fatal("wrong authorized parent/extra")
			}
			return b.deps.PreviewSource(ctx, v, title, lang)
		}
		extras := BindSurface(b, "vela").(frontend.ExtraPlaybacks)
		fullReq := req
		fullReq.Item, fullReq.IdempotencyKey = extra, "explicit-play"
		full, err := extras.ExtraPlayback(ctx, fullReq)
		if err != nil || full.State != "ready" || full.Grant.Purpose != "playback" || full.Grant.ActivePicture != picture {
			t.Fatal(full, err)
		}
		again, err := extras.ExtraPlayback(ctx, fullReq)
		if err != nil || again.Grant.SessionID != full.Grant.SessionID {
			t.Fatal("retry duplicated full session", again, err)
		}
		req.Item, req.IdempotencyKey = core.MovieKey(2), "focus-during-playback"
		if _, err := previews.TrailerPreview(ctx, req); err != nil {
			t.Fatal(err)
		}
		now = now.Add(3 * time.Minute)
		if code := serve(full.Grant, &access); code != 200 {
			t.Fatal("full trailer was revoked by focus or preview expiry", code)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, full.Grant.URL, nil)
		r.Header.Set("Range", "bytes=0-3")
		b.ServeMediaAccess(w, r, access)
		if w.Code != 206 || w.Body.String() != "prev" {
			t.Fatal("trailer range seek failed", w.Code, w.Body.String())
		}
		for _, state := range []string{"playing", "paused", "playing", "ended"} {
			if err := b.Report(ctx, access, full.Grant.SessionID, frontend.Timeline{State: state, Position: time.Minute}); err != nil {
				t.Fatal(err)
			}
		}
		if timeline != 0 || progress.calls != 0 || pb.prepares != 0 || pb.estimates != 0 {
			t.Fatal("full trailer reached feature/history path")
		}
		if code := serve(full.Grant, &wrong); code != 404 {
			t.Fatal("full trailer crossed viewers", code)
		}
		if err := b.Stop(ctx, access, full.Grant.SessionID); err != nil {
			t.Fatal(err)
		}
		if code := serve(full.Grant, &access); code != 404 {
			t.Fatal("stopped full trailer survived", code)
		}
	})

}

func TestPreviewRefocusReusesWorkerSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceled := make(chan struct{})
	finishOld := make(chan struct{})
	defer close(finishOld)
	starts := make(chan core.RatingKey, 8)
	b := &Broker{deps: BrokerDeps{PreviewSource: func(work context.Context, _ *core.Viewer, title *core.Title, _ string) (PreviewSource, error) {
		starts <- title.Key
		if title.Key == 1 {
			<-work.Done()
			close(canceled)
			select {
			case <-finishOld:
			case <-ctx.Done():
			}
			return PreviewSource{}, work.Err()
		}
		return PreviewSource{SourceGeneration: "replacement"}, nil
	}}}
	defer func() {
		cancel()
		b.previewWG.Wait()
	}()
	preview := func(viewer int64, item core.RatingKey, poll bool) (*previewPreparation, error) {
		return b.previewSource(ctx, &core.Viewer{ID: viewer}, &core.Title{Key: item}, trailerIdentity(viewer, PreviewRequest{Item: item}, "preview"), poll)
	}
	if _, err := preview(1, 1, false); !errors.Is(err, ErrPreviewPreparing) {
		t.Fatal("initial focus:", err)
	}
	if key := <-starts; key != 1 {
		t.Fatal("unexpected initial focus:", key)
	}
	for viewer := int64(2); viewer <= 4; viewer++ {
		if _, err := preview(viewer, 2, false); err != nil {
			t.Fatal(err)
		}
		<-starts
	}
	if _, err := preview(5, 2, false); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatal("unaccepted work reported pending:", err)
	}
	if _, err := preview(1, 2, false); !errors.Is(err, ErrPreviewPreparing) {
		t.Fatal("replacement focus:", err)
	}
	<-canceled
	if _, err := preview(1, 2, true); !errors.Is(err, ErrPreviewPreparing) {
		t.Fatal("poll did not find queued replacement:", err)
	}
	if _, err := preview(1, 3, false); !errors.Is(err, ErrPreviewPreparing) {
		t.Fatal("latest focus:", err)
	}
	b.mu.Lock()
	done := b.previewPreparations[previewSlot{viewer: 1, purpose: "preview"}].done
	b.mu.Unlock()
	// Cancellation of the harness releases the old source callback. The
	// replacement workers use detached request contexts.
	cancel()
	<-done
	if key := <-starts; key != 3 {
		t.Fatal("viewer slot ran a superseded focus:", key)
	}
	job, err := b.previewSource(context.Background(), &core.Viewer{ID: 1}, &core.Title{Key: 3}, trailerIdentity(1, PreviewRequest{Item: 3}, "preview"), true)
	if err != nil || job.source.SourceGeneration != "replacement" {
		t.Fatal("replacement unavailable:", err)
	}
}
