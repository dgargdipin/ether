package vela

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

type idleBootstrapExperience struct {
	frontendtest.Experience
	*experience.RowViewService
	db            *sql.DB
	validate      func()
	staleBackfill bool
	revisionReads int
	churn         int
	revisionErr   error
	ranking       string
	// playhead moves Viewer on every read, as a playing device's progress
	// writes do; listing (or, with listingChurn, a moving value) is Listing.
	playhead     bool
	playheadSeq  int
	listing      string
	listingChurn bool
}

func (f *idleBootstrapExperience) ValidateRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) error {
	if f.validate != nil {
		f.validate()
	}
	return f.RowViewService.ValidateRowViews(ctx, reqs)
}

func (f *idleBootstrapExperience) HomeRevision(ctx context.Context, _ *frontend.Viewer) (frontend.HomeRevision, bool, error) {
	if f.revisionErr != nil {
		return frontend.HomeRevision{}, false, f.revisionErr
	}
	f.revisionReads++
	epoch, err := viewerpolicy.Read(ctx, f.db)
	if f.churn > 0 {
		epoch += int64(f.churn)
		f.churn--
	}
	viewer, listing := "idle", f.listing
	if f.playhead {
		f.playheadSeq++
		viewer = fmt.Sprint("idle.", f.playheadSeq)
	}
	if f.listingChurn {
		listing = viewer
	}
	return frontend.HomeRevision{Viewer: viewer, Listing: listing, Ranking: f.ranking, Policy: epoch}, true, err
}
func (f *idleBootstrapExperience) ResolveRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) ([]frontend.RowViewPage, error) {
	for _, req := range reqs {
		if req.Offset > 0 && f.staleBackfill {
			f.staleBackfill = false
			return nil, frontend.ErrRowViewStale
		}
	}
	return f.RowViewService.ResolveRowViews(ctx, reqs)
}

type idleBootstrapImages struct{ frontend.ImageGrants }

type restrictedBootstrapIdentity struct{ identityFake }

func (restrictedBootstrapIdentity) ResolveDevice(context.Context, string, frontend.Device) (*frontend.Viewer, time.Time, error) {
	return &frontend.Viewer{ID: 1, Username: "viewer", MaxContentRating: "PG-13"}, time.Now().Add(time.Hour), nil
}

func (restrictedBootstrapIdentity) GrantScopeCurrent(context.Context, string, frontend.Device) (*frontend.Viewer, error) {
	return &frontend.Viewer{ID: 1, Username: "viewer", MaxContentRating: "PG-13"}, nil
}

type bootstrapRevisionExperience struct {
	frontendtest.Experience
	revision *frontend.HomeRevision
}

func (s bootstrapRevisionExperience) HomeRevision(context.Context, *frontend.Viewer) (frontend.HomeRevision, bool, error) {
	return *s.revision, true, nil
}

func TestVelaBootstrapReusesRestrictedHeadAfterLiveTVSettles(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	visible := true
	builds := 0
	source := bootstrapRevisionExperience{revision: &frontend.HomeRevision{Viewer: "viewer", Listing: "home", Policy: 1}, Experience: frontendtest.Experience{
		RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.Placement != frontend.PlacementHome || req.Viewer.MaxContentRating != "PG-13" {
				t.Fatalf("unexpected bootstrap row request: placement=%q rating=%q", req.Placement, req.Viewer.MaxContentRating)
			}
			builds++
			// Live TV initially advertises availability while its audience
			// check runs. An empty result can settle without changing rows.
			visible = false
			return nil, nil
		},
	}}
	mounted, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
		Identity: restrictedBootstrapIdentity{}, Experience: source, Sessions: frontendtest.Sessions{},
		LiveTV: frontendtest.LiveTV{VisibleToFunc: func(context.Context, *frontend.User) bool { return visible }},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(ctx) })
	request := func(method, tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/vela/v0/bootstrap", nil)
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Vela-Device-Id", "device")
		req.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(w, req)
		return w
	}

	first := request(http.MethodHead, "")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" || builds != 2 {
		t.Fatalf("cold HEAD status=%d ETag=%q assemblies=%d, want one retry with settled availability", first.Code, tag, builds)
	}
	warm := request(http.MethodHead, tag)
	if warm.Code != http.StatusNotModified || warm.Header().Get("ETag") != tag || builds != 2 {
		t.Fatalf("warm HEAD status=%d ETag=%q assemblies=%d, want cached 304", warm.Code, warm.Header().Get("ETag"), builds)
	}
	get := request(http.MethodGet, "")
	if get.Code != http.StatusOK || get.Header().Get("ETag") != tag || builds != 2 {
		t.Fatalf("GET status=%d ETag=%q assemblies=%d, want the same cached document", get.Code, get.Header().Get("ETag"), builds)
	}
	var wire struct {
		Capabilities struct {
			Features struct {
				LiveTV *struct{ Available bool }
			}
		}
	}
	if err := json.Unmarshal(get.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if live := wire.Capabilities.Features.LiveTV; live == nil || live.Available {
		t.Fatal("bootstrap did not report settled Live TV availability")
	}
}

func TestVelaBootstrapRetainsRestrictedHeadAfterPublicationDuringAssembly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		publish func(context.Context, *frontend.HomeRevision)
	}{
		{"pending work settles", func(ctx context.Context, _ *frontend.HomeRevision) {
			frontend.ReportHomeWorkPending(ctx)
			frontend.HomeWorkSettled()
		}},
		{"recommendations advance", func(_ context.Context, rev *frontend.HomeRevision) { rev.Recommendations++ }},
		{"ranking model loads", func(_ context.Context, rev *frontend.HomeRevision) { rev.Ranking = "loaded" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			revision := frontend.HomeRevision{Viewer: "viewer", Listing: "home", Policy: 1}
			visible := true
			builds := 0
			source := bootstrapRevisionExperience{revision: &revision, Experience: frontendtest.Experience{
				RowsFunc: func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
					builds++
					switch builds {
					case 1:
						// Live TV settles before the first attempt reaches its final check.
						visible = false
					case 2:
						tc.publish(ctx, &revision)
					}
					return nil, nil
				},
			}}
			mounted, err := (Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
				Identity: restrictedBootstrapIdentity{}, Experience: source, Sessions: frontendtest.Sessions{},
				LiveTV: frontendtest.LiveTV{VisibleToFunc: func(context.Context, *frontend.User) bool { return visible }},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mounted.Close(context.Background()) })
			request := func(method, tag string) *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(ctx, method, "/vela/v0/bootstrap", nil)
				req.Header.Set("Authorization", "Bearer token")
				req.Header.Set("X-Vela-Device-Id", "device")
				req.Header.Set("If-None-Match", tag)
				w := httptest.NewRecorder()
				mounted.Handler().ServeHTTP(w, req)
				return w
			}
			cold := request(http.MethodHead, "")
			tag := cold.Header().Get("ETag")
			if cold.Code != http.StatusOK || tag == "" || builds != 3 {
				t.Fatalf("cold HEAD status=%d ETag=%q assemblies=%d, want a retry for each publication before delivery", cold.Code, tag, builds)
			}
			for _, step := range []struct {
				method, validator string
				status            int
			}{
				{http.MethodHead, "", http.StatusOK},
				{http.MethodHead, tag, http.StatusNotModified},
				{http.MethodGet, "", http.StatusOK},
			} {
				w := request(step.method, step.validator)
				if w.Code != step.status || w.Header().Get("ETag") != tag || builds != 3 {
					t.Fatalf("%s with validator %q: status=%d ETag=%q assemblies=%d, want cached %d", step.method, step.validator, w.Code, w.Header().Get("ETag"), builds, step.status)
				}
			}
		})
	}
}

type bootstrapCurrentIdentity struct {
	restrictedBootstrapIdentity
	revoked bool
	rating  string
}

func (f *bootstrapCurrentIdentity) ResolveDevice(ctx context.Context, token string, device frontend.Device) (*frontend.Viewer, time.Time, error) {
	if f.revoked {
		return nil, time.Time{}, frontend.ErrUnauthorized
	}
	v, until, err := f.restrictedBootstrapIdentity.ResolveDevice(ctx, token, device)
	if f.rating != "" {
		v.MaxContentRating = f.rating
	}
	return v, until, err
}

func TestVelaBootstrapGETDoesNotRebuildForUnscopedHomeWork(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*frontend.HomeRevision, *bootstrapCurrentIdentity)
		wantStatus int
		wantBuilds int
	}{
		{"unrelated completion", func(*frontend.HomeRevision, *bootstrapCurrentIdentity) {}, http.StatusOK, 1},
		{"listing changes", func(r *frontend.HomeRevision, _ *bootstrapCurrentIdentity) { r.Listing = "current" }, http.StatusOK, 2},
		{"policy changes", func(r *frontend.HomeRevision, _ *bootstrapCurrentIdentity) { r.Policy++ }, http.StatusOK, 2},
		{"profile changes", func(_ *frontend.HomeRevision, id *bootstrapCurrentIdentity) { id.rating = "PG" }, http.StatusOK, 2},
		{"grant revoked", func(_ *frontend.HomeRevision, id *bootstrapCurrentIdentity) { id.revoked = true }, http.StatusUnauthorized, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			identity := &bootstrapCurrentIdentity{}
			revision := frontend.HomeRevision{Viewer: "viewer", Listing: "home", Policy: 1}
			builds := 0
			ready := false
			source := bootstrapRevisionExperience{revision: &revision, Experience: frontendtest.Experience{
				RowsFunc: func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
					builds++
					if !ready {
						frontend.ReportHomeWorkPending(ctx)
						frontend.HomeWorkSettled()
						if builds == 1 {
							tc.change(&revision, identity)
						}
					}
					return []frontend.Row{{ID: "fixture", Kind: "trending", Title: fmt.Sprintf("visit-%d", builds)}}, nil
				},
			}}
			mounted, err := (Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
				Identity: identity, Experience: source, Sessions: frontendtest.Sessions{},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mounted.Close(context.Background()) })
			get := func(tag string) *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/vela/v0/bootstrap", nil)
				req.Header.Set("Authorization", "Bearer token")
				req.Header.Set("X-Vela-Device-Id", "device")
				req.Header.Set("If-None-Match", tag)
				w := httptest.NewRecorder()
				mounted.Handler().ServeHTTP(w, req)
				return w
			}
			first := get("")
			if first.Code != tc.wantStatus || builds != tc.wantBuilds {
				t.Fatalf("first status=%d builds=%d, want %d and %d", first.Code, builds, tc.wantStatus, tc.wantBuilds)
			}
			if first.Code != http.StatusOK {
				if first.Header().Get("ETag") != "" || strings.Contains(first.Body.String(), "visit-") {
					t.Fatalf("revoked grant received Home: %s", first.Body)
				}
				return
			}
			if want := fmt.Sprintf(`"name":"visit-%d"`, builds); !strings.Contains(first.Body.String(), want) {
				t.Fatalf("first response lacks current row %s: %s", want, first.Body)
			}
			ready = true
			settled := get(first.Header().Get("ETag"))
			tag := settled.Header().Get("ETag")
			if settled.Code != http.StatusOK || tag == "" || tag == first.Header().Get("ETag") || builds != tc.wantBuilds+1 {
				t.Fatalf("settled status=%d ETag=%q builds=%d", settled.Code, tag, builds)
			}
			if cached := get(tag); cached.Code != http.StatusNotModified || builds != tc.wantBuilds+1 {
				t.Fatalf("warm status=%d builds=%d", cached.Code, builds)
			}
		})
	}
}

func TestBootstrapWireEntryExpiresAtBrowseBoundary(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	release := now.Add(10 * time.Second)
	i := &instance{host: frontend.Host{Now: func() time.Time { return now }}}
	entry := &bootstrapEntry{expires: time.Now().Add(time.Minute), until: release}
	if !i.bootstrapEntryLive(entry) {
		t.Fatal("bootstrap expired before the release")
	}
	now = release
	if i.bootstrapEntryLive(entry) {
		t.Fatal("bootstrap remained cacheable at the release")
	}
}

func (idleBootstrapImages) SignPage(_ context.Context, q frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
	var out []frontend.ImageBatchItem
	for _, title := range q.Titles {
		out = append(out, frontend.ImageBatchItem{Item: title.Key, Images: []frontend.GrantedImage{{Secret: "image", Image: frontend.Image{Kind: frontend.ImageBackdrop, Path: fmt.Sprint(title.Key), Tag: "backdrop"}}}})
	}
	return out, nil
}

type watchBootstrapExperience struct{ idleBootstrapExperience }

func (f *watchBootstrapExperience) HomeRevision(ctx context.Context, v *frontend.Viewer) (frontend.HomeRevision, bool, error) {
	watch, err := experience.ReadWatchRevision(ctx, f.db, v.ID, 0)
	return frontend.HomeRevision{Viewer: fmt.Sprint(watch.Persisted)}, true, err
}

func TestVelaVisibleCardNeedsOnlyItsIssuedEntryReceipt(t *testing.T) {
	ctx := t.Context()
	viewer := &core.User{ID: 1}
	device := frontend.Device{ID: "device"}
	card := core.NeutralEntryRef{Kind: "title", ID: core.MovieKey(1).String()}
	snapshot := &core.NeutralImpression{
		RowID: "source", Kind: "trending", Placement: string(frontend.PlacementHome),
		Entries: []core.NeutralEntryRef{card},
	}
	entryImpressions := 0
	policy := experience.RowInteractionPolicy{
		AllowEntry: func(_ context.Context, _ *core.User, kind, id string) bool {
			return kind == card.Kind && id == card.ID
		},
		Impression: func(*core.User, core.NeutralImpression) {
			t.Error("entry receipt recorded a row impression")
		},
		EntryImpression: func(_ *core.User, imp core.NeutralImpression, entry core.NeutralEntryRef) {
			entryImpressions++
			if entry != card || imp.RowID != snapshot.RowID || imp.Surface != "vela" {
				t.Errorf("wrong entry impression: %+v from %+v", entry, imp)
			}
		},
	}
	receipts, err := experience.NewReceipts(experience.ReceiptOptions{
		DB: store.OpenTest(t), TTL: time.Minute, MaxPerDevice: 10,
		Active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Allowed: func(ctx context.Context, u *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject) bool {
			return policy.Allowed(ctx, u, subject)
		},
		AllowedAction: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject, kind frontend.RowInteractionKind) bool {
			return policy.AllowedAction(subject, kind)
		},
		Record: func(ctx context.Context, u *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject, kind frontend.RowInteractionKind) error {
			return policy.Record(ctx, u, subject, kind)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := receipts.Issue(ctx, viewer, device, "vela", experience.ReceiptSubject{
		Kind: card.Kind, ID: snapshot.RowID + "/" + card.Kind + "/" + card.ID, Impression: snapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	i := &instance{host: frontend.Host{Identity: identityFake{}, Experience: frontendtest.Experience{
		ReportRowInteractionFunc: receipts.ReportRowInteraction,
	}}}
	post := func(deviceID, token string, status int, code string) {
		t.Helper()
		raw := json.RawMessage(fmt.Sprintf(`{"interactions":[{"receiptToken":%q,"kind":"visible","visibleMilliseconds":600}]}`, token))
		r := httptest.NewRequest(http.MethodPost, "/vela/v0/interactions", nil)
		r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, raw))
		r.Header.Set("Authorization", "Bearer token")
		r.Header.Set("X-Vela-Device-Id", deviceID)
		w := httptest.NewRecorder()
		i.interactions(w, r)
		var response struct {
			Error struct{ Code string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != status || response.Error.Code != code {
			t.Fatalf("visible report returned %d %s, want %d %q", w.Code, w.Body, status, code)
		}
	}
	post(device.ID, "", http.StatusBadRequest, "receipt_required")
	post("other-device", token, http.StatusBadRequest, "invalid_receipt")
	post(device.ID, token, http.StatusOK, "")
	post(device.ID, token, http.StatusOK, "")
	if entryImpressions != 1 {
		t.Fatalf("recorded %d entry impressions, want 1", entryImpressions)
	}
}

func TestVelaBootstrapRevalidatesCachedRowIDs(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Now().Truncate(time.Second)
	clock := func() time.Time { return now }
	active := func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id, Username: "viewer"}, nil
	}
	receipts, err := experience.NewReceipts(experience.ReceiptOptions{DB: db, TTL: 30 * time.Minute, Now: clock, MaxPerDevice: 500, Active: active,
		Allowed: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject) bool {
			return true
		},
		AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject, frontend.RowInteractionKind) bool {
			return true
		},
		Record: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject, frontend.RowInteractionKind) error {
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	views, err := experience.NewRowViewService(experience.RowViewOptions{DB: db, TTL: 15 * time.Minute, Now: clock, Active: active, Receipts: receipts,
		Build: func(ctx context.Context, q frontend.RowViewRequest) ([]experience.RowViewSnapshot, error) {
			watch, err := experience.ReadWatchRevision(ctx, db, q.Viewer.ID, 0)
			snap := experience.RowViewSnapshot{Placement: q.Placement, Revision: fmt.Sprint(watch.Persisted),
				Row: frontend.Row{ID: "new", Kind: "trending", Title: "New & Noteworthy", Purpose: frontend.RowRecommendation}}
			for n := int64(1); n <= 10; n++ {
				snap.Entries = append(snap.Entries, core.NeutralEntryRef{Kind: "title", ID: core.MovieKey(n).String()})
			}
			return []experience.RowViewSnapshot{snap}, err
		},
		ValidRow: func(ctx context.Context, v *core.User, _ core.Device, _ core.Protocol, snap experience.RowViewSnapshot) bool {
			watch, err := experience.ReadWatchRevision(ctx, db, v.ID, 0)
			return err == nil && snap.Revision == fmt.Sprint(watch.Persisted)
		},
		ResolveEntry: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, ref core.NeutralEntryRef) (frontend.RowEntry, error) {
			key, err := core.ParseRatingKey(ref.ID)
			return frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: key, Title: fmt.Sprint(key)}}, err
		}})
	if err != nil {
		t.Fatal(err)
	}
	source := &watchBootstrapExperience{idleBootstrapExperience{RowViewService: views, db: db}}
	mounted, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{Identity: identityFake{}, Experience: source, Sessions: frontendtest.Sessions{}, ImageGrants: idleBootstrapImages{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	get := func(path, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/vela/v0/"+path, nil)
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Vela-Device-Id", "device")
		req.Header.Set("If-None-Match", etag)
		out := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(out, req)
		return out
	}
	home := func(etag, previous string) (id, tag string) {
		t.Helper()
		out := get("bootstrap", etag)
		if out.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d, want 200", out.Code)
		}
		var wire struct{ Rows []struct{ ID string } }
		if err := json.Unmarshal(out.Body.Bytes(), &wire); err != nil || len(wire.Rows) != 1 || wire.Rows[0].ID == "" || wire.Rows[0].ID == previous {
			t.Fatalf("bootstrap did not publish a new row id: %v", err)
		}
		id, tag = wire.Rows[0].ID, out.Header().Get("ETag")
		if tag == "" || tag == etag {
			t.Fatal("bootstrap did not publish a new ETag")
		}
		if row := get("rows/"+id, ""); row.Code != http.StatusOK {
			t.Fatalf("published row status = %d, want 200", row.Code)
		}
		return id, tag
	}
	rejected := func(id string) {
		t.Helper()
		out := get("rows/"+id, "")
		if out.Code != http.StatusConflict || !strings.Contains(out.Body.String(), `"code":"cursor_expired"`) {
			t.Fatalf("old row status = %d, want 409 cursor_expired", out.Code)
		}
	}

	id, tag := home("", "")
	now = now.Add(12 * time.Minute)
	watch := state.New(db, state.Options{Now: clock})
	if err := watch.Scrobble(ctx, 1, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	rejected(id)
	// Library lists the same logical shelf, with its own placement-scoped visit.
	if out := get("rows?placement=library", ""); out.Code != http.StatusOK {
		t.Fatalf("library status = %d", out.Code)
	}
	id, tag = home(tag, id)
	if out := get("bootstrap", tag); out.Code != http.StatusNotModified {
		t.Fatalf("current cached bootstrap status = %d, want 304", out.Code)
	}

	// Advance storage past the visit deadline while the wire cache is still
	// warm, then verify a refresh within the same watch revision too.
	now = now.Add(15 * time.Minute)
	rejected(id)
	id, tag = home(tag, id)
	if _, err := views.ListRowViews(ctx, frontend.RowViewRequest{Viewer: &core.User{ID: 1}, Device: core.Device{ID: "device", Client: "Vela", Product: "Vela"}, Protocol: "vela", Placement: frontend.PlacementHome, Refresh: true}); err != nil {
		t.Fatal(err)
	}
	rejected(id)
	_, tag = home(tag, id)
	if out := get("bootstrap", tag); out.Code != http.StatusNotModified {
		t.Fatalf("replacement bootstrap status = %d, want 304", out.Code)
	}
}

// An idle bootstrap reuses an immutable, authorized visit and its receipts.
// Exercise real persistence/issuance, stale manifests and hero backfill through
// the mounted HTTP handler; fake only identity, title source and artwork.
func TestVelaIdleBootstrap(t *testing.T) {
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id, Username: "viewer", MaxContentRating: "PG-13"}, nil
	}
	receipts, err := experience.NewReceipts(experience.ReceiptOptions{DB: db, TTL: 30 * time.Minute, MaxPerDevice: 100, Active: active,
		Allowed: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject) bool {
			return true
		},
		AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject, frontend.RowInteractionKind) bool {
			return true
		},
		Record: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject, frontend.RowInteractionKind) error {
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	builds := 0
	valid := true
	ranking := "initial"
	rankedAt := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	firstKey := core.MovieKey(1)
	views, err := experience.NewRowViewService(experience.RowViewOptions{DB: db, TTL: 15 * time.Minute, Active: active, Receipts: receipts,
		PrepareListing: func(ctx context.Context, _ frontend.RowViewRequest) (context.Context, string, error) {
			return ctx, ranking, nil
		},
		Build: func(_ context.Context, q frontend.RowViewRequest) ([]experience.RowViewSnapshot, error) {
			builds++
			snap := experience.RowViewSnapshot{Row: frontend.Row{ID: "trending", Kind: "trending", Title: "Trending", Purpose: frontend.RowRecommendation}, Placement: q.Placement, Situation: core.HomeSituation{Now: rankedAt}}
			snap.Row.Situation = snap.Situation
			snap.Entries = append(snap.Entries, core.NeutralEntryRef{Kind: "title", ID: firstKey.String()})
			for n := 2; n <= 30; n++ {
				snap.Entries = append(snap.Entries, core.NeutralEntryRef{Kind: "title", ID: core.MovieKey(int64(n)).String()})
			}
			return []experience.RowViewSnapshot{snap}, nil
		},
		ValidRow: func(context.Context, *core.User, core.Device, core.Protocol, experience.RowViewSnapshot) bool {
			return valid
		},
		ResolveEntry: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, ref core.NeutralEntryRef) (frontend.RowEntry, error) {
			key, err := core.ParseRatingKey(ref.ID)
			return frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: key, Title: fmt.Sprint(key)}}, err
		}})
	if err != nil {
		t.Fatal(err)
	}
	// A live manifest referencing an expired row used to reject a new listing.
	if _, err = views.ListRowViews(context.Background(), frontend.RowViewRequest{Viewer: &core.User{ID: 1}, Device: core.Device{ID: "device"}, Protocol: "vela", Placement: frontend.PlacementHome}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE experience_row_views SET expires=0`); err != nil {
		t.Fatal(err)
	}
	source := &idleBootstrapExperience{RowViewService: views, db: db, staleBackfill: true, ranking: ranking}
	var freshness frontend.PageFreshness
	churnLayout := false
	var publishedViews []frontend.View
	source.ViewsFunc = func(context.Context, *frontend.Viewer) ([]frontend.View, error) { return publishedViews, nil }
	mounted, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(context.Background(), frontend.Host{
		Identity: restrictedBootstrapIdentity{}, Experience: source, Sessions: frontendtest.Sessions{}, ImageGrants: idleBootstrapImages{},
		PageFreshness: func() frontend.PageFreshness {
			freshness.KindSync++
			if churnLayout {
				freshness.Layout++
			}
			return freshness
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	inst := mounted.(*instance)
	get := func() ([]byte, *store.QueryStats) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Vela-Device-Id", "device")
		ctx, stats := store.WithQueryStats(req.Context())
		w := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(w, req.WithContext(ctx))
		if w.Code != 200 {
			t.Fatalf("bootstrap %d: %s", w.Code, w.Body.String())
		}
		var wire struct{ Heroes []json.RawMessage }
		if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil || len(wire.Heroes) != 6 {
			t.Fatalf("heroes: %s, %v", w.Body, err)
		}
		return append([]byte(nil), w.Body.Bytes()...), stats
	}
	first, _ := get()
	second, warm := get()
	if string(first) != string(second) {
		t.Fatal("idle hero, receipts or cursors changed")
	}
	if warm.Writes() != 0 {
		t.Fatalf("idle writes=%d", warm.Writes())
	}
	reads := source.revisionReads
	validations := 0
	source.validate = func() { validations++ }
	head := httptest.NewRequest(http.MethodHead, "/vela/v0/bootstrap", nil)
	head.Header.Set("Authorization", "Bearer token")
	head.Header.Set("X-Vela-Device-Id", "device")
	response := httptest.NewRecorder()
	headCtx, headStats := store.WithQueryStats(head.Context())
	mounted.Handler().ServeHTTP(response, head.WithContext(headCtx))
	if response.Code != http.StatusOK || response.Header().Get("ETag") == "" || source.revisionReads-reads != 1 || validations == 0 {
		t.Fatalf("restricted warm HEAD status=%d ETag=%q revision reads=%d row validations=%d, want a revalidated cache hit",
			response.Code, response.Header().Get("ETag"), source.revisionReads-reads, validations)
	}
	if headStats.Queries() > 25 || headStats.Writes() != 0 || headStats.WriteTransactions() != 0 {
		t.Fatalf("restricted warm HEAD used %d statements, %d writes and %d write transactions", headStats.Queries(), headStats.Writes(), headStats.WriteTransactions())
	}
	conditional := head.Clone(head.Context())
	conditional.Header.Set("If-None-Match", response.Header().Get("ETag"))
	reads, validations = source.revisionReads, 0
	notModified := httptest.NewRecorder()
	mounted.Handler().ServeHTTP(notModified, conditional)
	if notModified.Code != http.StatusNotModified || source.revisionReads-reads != 1 || validations == 0 {
		t.Fatalf("conditional HEAD status=%d revision reads=%d row validations=%d, want a revalidated 304",
			notModified.Code, source.revisionReads-reads, validations)
	}
	source.validate = nil
	// Wire-grant refresh must also reuse live page receipts rather than fill
	// the device quota. The response can carry newly sealed image/cursor grants.
	inst.bootstrapMu.Lock()
	for _, entry := range inst.bootstraps {
		entry.expires = time.Now().Add(-time.Second)
	}
	inst.bootstrapMu.Unlock()
	_, renewed := get()
	if renewed.Writes() != 0 {
		t.Fatalf("page revisit wrote %d statements", renewed.Writes())
	}
	var count int
	if err = db.QueryRow(`SELECT COUNT(*) FROM experience_receipts`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 21 {
		t.Fatalf("idle receipt count=%d, want 21 for the three visits", count)
	}
	if builds != 2 {
		t.Fatalf("manifest builds=%d want seed and policy-invalidated replacements", builds)
	}

	t.Run("ranking refresh", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("X-Vela-Device-Id", "device")
		first := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(first, request)
		tag := first.Header().Get("ETag")
		if first.Code != http.StatusOK || tag == "" {
			t.Fatalf("initial bootstrap status=%d ETag=%q", first.Code, tag)
		}
		request.Header.Set("If-None-Match", tag)
		rankedAt = rankedAt.Add(time.Hour)
		ranking = "warmed"
		source.ranking = ranking
		rebuilt := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(rebuilt, request)
		if rebuilt.Code != http.StatusNotModified || rebuilt.Header().Get("ETag") != tag || builds != 3 {
			t.Fatalf("identical ranked rows status=%d ETag=%q builds=%d", rebuilt.Code, rebuilt.Header().Get("ETag"), builds)
		}
		ranking = "changed"
		source.ranking = ranking
		firstKey = core.MovieKey(100)
		changed := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(changed, request)
		if changed.Code != http.StatusOK || changed.Header().Get("ETag") == tag || builds != 4 {
			t.Fatalf("changed ranked rows status=%d ETag=%q builds=%d", changed.Code, changed.Header().Get("ETag"), builds)
		}
	})
	t.Run("availability changes during HEAD validation", func(t *testing.T) {
		reads := source.revisionReads
		// The wire was eligible at lookup. A publication during row
		// validation still requires a fresh assembly.
		source.validate = func() {
			source.validate = nil
			freshness.Availability++
		}
		w := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(w, head)
		if w.Code != http.StatusOK || source.revisionReads-reads < 2 {
			t.Fatalf("HEAD reused wire across availability change: status=%d revision reads=%d", w.Code, source.revisionReads-reads)
		}
	})
	// Layout churn exhausts assembly retries. The previous visit is still
	// authorized and its rows remain valid.
	beforeLayout, _ := get()
	churnLayout = true
	fallback, _ := get()
	if !bytes.Equal(beforeLayout, fallback) {
		t.Fatal("layout churn did not return the previous complete visit")
	}
	churnLayout = false

	// A newly published library is structural, even during ongoing item sync.
	publishedViews = []frontend.View{{ID: "38", LibraryID: 38, Name: "Games", PluginID: "game-plugin", KindKey: "games"}}
	freshness.Libraries++
	withLibrary, _ := get()
	if !bytes.Contains(withLibrary, []byte(`"id":"game-plugin/games"`)) {
		t.Fatal("bootstrap omitted the new library")
	}

	// A durable policy change must invalidate even an otherwise live wire body.
	valid = false
	if _, err = db.Exec(`UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("X-Vela-Device-Id", "device")
	denied := httptest.NewRecorder()
	mounted.Handler().ServeHTTP(denied, req)
	// A revoked row is dropped from Home; nothing it carried may be served.
	if body := denied.Body.String(); strings.Contains(body, `"heroes"`) || (denied.Code == 200 && !strings.Contains(body, `"rows":[]`)) {
		t.Fatal("cached Home survived a policy revocation", denied.Code, body)
	}

	// A moving revision is retried locally; continuous churn has a bounded,
	// explicit client retry contract and never publishes a mixed snapshot.
	valid = true
	for _, churn := range []int{2, 100} {
		inst.bootstraps = nil
		source.churn, source.revisionReads = churn, 0
		out := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(out, req)
		if churn == 2 && out.Code != 200 {
			t.Fatalf("settling revision: %d %s", out.Code, out.Body)
		}
		if churn == 100 && (out.Code != 409 || out.Header().Get("Retry-After") != "1" || !strings.Contains(out.Body.String(), `"code":"bootstrap_changed"`) || !strings.Contains(out.Body.String(), `"allowed":true`)) {
			t.Fatalf("continuous revision: %d %s", out.Code, out.Body)
		}
		if source.revisionReads > 2*bootstrapAttempts {
			t.Fatalf("unbounded assembly: %d revision reads", source.revisionReads)
		}
	}
	source.churn = 0

	// Playback on another device moves the viewer's playhead during every
	// assembly. With an unchanged Listing the fresh payload is served but not
	// cached; a moving Listing, or a source without one, is still retried.
	for _, tc := range []struct {
		name, listing string
		churn         bool
		want          int
	}{
		{"playhead only", "listed", false, 200},
		{"listing moves", "", true, 409},
		{"no listing", "", false, 409},
	} {
		inst.bootstraps = nil
		source.playhead, source.listing, source.listingChurn = true, tc.listing, tc.churn
		out := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(out, req)
		if out.Code != tc.want {
			t.Fatalf("%s: %d %s", tc.name, out.Code, out.Body)
		}
		inst.bootstrapMu.Lock()
		for _, entry := range inst.bootstraps {
			if entry.payload != nil {
				inst.bootstrapMu.Unlock()
				t.Fatalf("%s: cached a payload assembled across a revision change", tc.name)
			}
		}
		inst.bootstrapMu.Unlock()
	}
	source.playhead, source.listing, source.listingChurn = false, "", false

	// Unexpected failures must give the owner one useful, sanitized WARN.
	valid = true
	source.revisionErr = fmt.Errorf("bootstrap revision: %w", errors.New("failed https://example.invalid/private?token=hidden token=hidden Bearer token"))
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	failed := httptest.NewRecorder()
	mounted.Handler().ServeHTTP(failed, req)
	if failed.Code != 503 {
		t.Fatalf("unexpected failure status=%d", failed.Code)
	}
	line := logs.String()
	if strings.Count(line, `"level":"WARN"`) != 1 || !strings.Contains(line, `GET /vela/v0/bootstrap`) || !strings.Contains(line, `error_class`) || !strings.Contains(line, `error_chain`) {
		t.Fatalf("missing request warning: %s", line)
	}
	if strings.Contains(line, "https://") || strings.Contains(line, "example.invalid") || strings.Contains(line, "hidden") || strings.Contains(line, "Bearer token") {
		t.Fatalf("unsafe warning: %s", line)
	}
}

func TestVelaBootstrapReportsStoredReadAndSigningFailures(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"database": {errors.New("database read failed"), http.StatusServiceUnavailable},
		"signing":  {frontend.ErrImageGrantSigning, http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			exp := frontendtest.Experience{
				RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
					return nil, tc.err
				},
			}
			mounted, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
				Identity: identityFake{}, Experience: exp, Sessions: frontendtest.Sessions{}, ImageGrants: idleBootstrapImages{},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mounted.Close(ctx) })
			req := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
			req.Header.Set("Authorization", "Bearer token")
			req.Header.Set("X-Vela-Device-Id", "device")
			rec := httptest.NewRecorder()
			mounted.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), "service_unavailable") {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}

type bootstrapCardHeaders struct{ core.Collections }

func (bootstrapCardHeaders) LayoutRow(context.Context, *core.User, core.HubContext, string) (*core.CollectionRow, error) {
	return nil, nil
}

func (bootstrapCardHeaders) FindCollectionCardKeys(context.Context, string, int) ([]core.RatingKey, error) {
	return []core.RatingKey{core.SmartKey(1), core.SmartKey(2)}, nil
}

func (bootstrapCardHeaders) CollectionCardHeaders(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]*core.Collection, error) {
	out := make(map[core.RatingKey]*core.Collection, len(keys))
	for _, key := range keys {
		out[key] = &core.Collection{Key: key, Title: "Services", ChildCount: 2}
	}
	return out, nil
}

func (bootstrapCardHeaders) CollectionCardPage(_ context.Context, _ *core.User, _ core.RatingKey, after int64, _, limit int) ([]core.CollectionCardMember, string, error) {
	members := []core.CollectionCardMember{{Key: core.MovieKey(1), Position: 0}, {Key: core.ShowKey(1), Position: 1}}
	start := int(after + 1)
	return members[start:min(start+limit, len(members))], "revision", nil
}

func (bootstrapCardHeaders) CollectionLayoutMembers(_ context.Context, _ *core.User, key core.RatingKey) (core.Collection, []core.CollectionCardMember, error) {
	// The served page windows "days" against the real clock, so the added
	// dates follow today: the movie is outside a four-day window, the show inside.
	today := time.Now().UTC()
	members := []core.CollectionCardMember{{Key: core.MovieKey(1), CatalogAddedAt: today.AddDate(0, 0, -14)}, {Key: core.ShowKey(1), CatalogAddedAt: today.AddDate(0, 0, -1)}}
	if key == core.SmartKey(1) {
		members = members[:1]
	}
	return core.Collection{Key: key, Title: "Services"}, members, nil
}

type bootstrapCardExperience struct {
	frontendtest.Experience
	service *experience.Service
}

func (s bootstrapCardExperience) OpenCollectionCard(ctx context.Context, viewer *frontend.Viewer, key frontend.RatingKey, after int64, offset, limit int) (frontend.CollectionCardPage, error) {
	return s.service.OpenCollectionCard(ctx, viewer, key, after, offset, limit)
}

func (s bootstrapCardExperience) OpenCollectionLayout(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, key frontend.RatingKey, rowID string) (frontend.CollectionLayout, error) {
	return s.service.OpenCollectionLayout(ctx, viewer, device, key, rowID)
}

type bootstrapCardImages struct {
	frontend.ImageGrants
	source *experience.Service
}

func (s bootstrapCardImages) SignPage(ctx context.Context, q frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
	if !frontend.CollectionCardArtwork(ctx) {
		return nil, nil
	}
	var keys []core.RatingKey
	for _, title := range q.Titles {
		if title.Key == core.SmartKey(3) {
			return nil, frontend.ErrNotAvailable
		}
		keys = append(keys, title.Key)
	}
	headers, err := s.source.PageArtworkSmartCollections(ctx, &core.User{ID: 1}, keys)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.ImageBatchItem, 0, len(headers))
	for key := range headers {
		out = append(out, frontend.ImageBatchItem{Item: key, Images: []frontend.GrantedImage{
			{Image: frontend.Image{Kind: frontend.ImagePoster, Path: "poster"}, Secret: "image-grant"},
		}})
	}
	return out, nil
}

type bootstrapCardCatalog struct {
	core.Catalog
	now time.Time
}

func (c bootstrapCardCatalog) CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return map[core.RatingKey]core.Title{
		core.MovieKey(1): {Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Movie", Released: c.now.AddDate(0, 0, -2)},
		core.ShowKey(1):  {Key: core.ShowKey(1), Type: core.TypeShow, Title: "Show", Released: c.now.AddDate(0, 0, -1)},
	}, nil
}

func TestBootstrapCollectionCardsThroughArtworkPolicy(t *testing.T) {
	db := store.OpenTest(t)
	// The served collection page windows "days" against the real clock, so the
	// fixture dates follow today rather than a fixed day.
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	previewCatalog := bootstrapCardCatalog{Catalog: cat, now: now}
	engine, err := personalize.New(personalize.Options{DB: db, Catalog: previewCatalog, Collections: bootstrapCardHeaders{}, Now: func() time.Time { return now }, Location: time.UTC})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	page, _ := engine.Page(t.Context(), core.PageHome)
	layout := &core.CollectionPageLayout{Rows: []core.CollectionPageRow{
		{Source: core.RowSource{Kind: "collection-recent", Params: map[string]string{"days": "4"}}},
		{Name: "Popular movies", Source: core.RowSource{Kind: "collection-popular", Params: map[string]string{"media": "movie"}}},
		{Name: "Popular series", Source: core.RowSource{Kind: "collection-popular", Params: map[string]string{"media": "show"}}},
		{Name: "Added to Ether", Source: core.RowSource{Kind: "collection-recent", Params: map[string]string{"date": "added", "days": "4"}}},
	}}
	row := core.Row{ID: "rsvclogos", Source: core.RowSource{Kind: personalize.SourceCollectionCards, Params: map[string]string{"match": "Services"}},
		Placement: core.RowPlacement{Mode: core.PlacementAuto}, CollectionPage: layout}
	grid, other := row, row
	grid.ID, grid.CollectionPage = "rgridpage", nil
	other.ID, other.CollectionPage = "rotherrow", &core.CollectionPageLayout{Rows: []core.CollectionPageRow{layout.Rows[2]}}
	page.Rows = []core.Row{row, grid, other}
	if _, err = engine.SavePage(t.Context(), page); err != nil {
		t.Fatal(err)
	}

	preview, err := engine.PreviewPageRow(t.Context(), nil, core.PageHome, core.RowPreviewRequest{
		Row: row, At: now, CollectionPage: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page := preview.CollectionPage; page == nil || page.Name != "Services" || len(page.Rows) != 4 ||
		len(page.Rows[0].Items) != 1 || page.Rows[0].Items[0].Key != core.MovieKey(1) ||
		len(page.Rows[2].Items) != 0 || len(page.Rows[3].Items) != 0 {
		t.Fatalf("expected a populated preview of the first collection, including empty rows: %+v", page)
	}

	get := func(context.Context, *core.User, core.RatingKey) (*core.Title, error) {
		return nil, core.ErrNotFound
	}
	service, err := experience.NewService(experience.ServiceDeps{
		CollectionLayout: engine, Protocol: "vela", Active: func(context.Context, int64) (*core.User, error) { return &core.User{ID: 1}, nil },
		Get: get, Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) { return nil, nil },
		State: state.New(db, state.Options{}), Rows: &experience.RowsService{},
		Search: experience.Search{Catalog: func(context.Context, string, []core.MediaType, int) ([]core.Title, error) { return nil, nil }},
		Visibility: experience.Visibility{
			GetTitle:   func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound },
			SectionFor: func(core.MediaType) (int, bool) { return 1, true },
		},
		CachedGetMany: previewCatalog.CachedGetMany,
		Collections:   personalize.NewDiscovery(db, nil, nil, nil).ReviewCollections(bootstrapCardHeaders{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	keys := []core.RatingKey{core.SmartKey(1), core.SmartKey(2)}
	source := bootstrapCardExperience{service: service, Experience: frontendtest.Experience{RowsFunc: func(_ context.Context, q frontend.RowRequest) ([]frontend.Row, error) {
		if q.HomeFallbackOnly {
			return nil, nil
		}
		row := frontend.Row{ID: "home.rsvclogos", Kind: "collection-cards", Title: "Services", Purpose: frontend.RowCollection}
		for _, key := range keys {
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryCollection, Collection: &core.Collection{Key: key, Title: "Services", ChildCount: 2}})
		}
		broken := row
		broken.ID = "home.rbroken"
		broken.Entries = []frontend.RowEntry{{Kind: frontend.RowEntryCollection, Collection: &core.Collection{Key: core.SmartKey(3)}}}
		return []frontend.Row{broken, row}, nil
	}}}
	mounted, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
		Identity: identityFake{}, Experience: source, Sessions: frontendtest.Sessions{}, ImageGrants: bootstrapCardImages{source: service},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	getPage := func(path string, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/vela/v0/"+path, nil)
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Vela-Device-Id", "device")
		rec := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	var wire struct {
		Rows []struct {
			Role  string
			Items []struct {
				TargetID, Name, Kind string
				Artwork              []json.RawMessage
			}
		}
	}
	getPage("bootstrap", &wire)
	if len(wire.Rows) != 1 || wire.Rows[0].Role != "collection" || len(wire.Rows[0].Items) != len(keys) {
		t.Fatal("bootstrap did not publish the collection shelf")
	}
	for n, item := range wire.Rows[0].Items {
		if item.TargetID != ids.RatingKeyGUID(keys[n]) || item.Kind != "collection" || item.Name != "Services" || len(item.Artwork) != 1 {
			t.Fatalf("collection card %d is missing its target, name or artwork", n)
		}
	}
	var opened struct {
		Collection               struct{ ID string }
		Items                    []struct{ ID string }
		Continuation, NextCursor string
	}
	target := wire.Rows[0].Items[1].TargetID
	path := "collections/" + target + "?limit=1"
	getPage(path, &opened)
	if opened.Collection.ID != target || opened.Continuation != "more" || opened.NextCursor == "" ||
		len(opened.Items) != 1 || opened.Items[0].ID != ids.RatingKeyGUID(core.MovieKey(1)) {
		t.Fatal("collection target did not open at its first item")
	}
	getPage(path+"&cursor="+opened.NextCursor, &opened)
	if opened.Continuation != "exhausted" || len(opened.Items) != 1 || opened.Items[0].ID != ids.RatingKeyGUID(core.ShowKey(1)) {
		t.Fatal("collection did not continue to its show")
	}
	var designed struct {
		Collection struct{ ID string }
		Rows       []struct {
			ID, Name, Continuation string
			Items                  []struct{ ID string }
		}
		SeeAll struct{ Href string }
	}
	pagePath := "collections/" + target + "/page"
	for _, query := range []string{"", "?row=missing", "?row=home.rgridpage"} {
		req := httptest.NewRequest(http.MethodGet, "/vela/v0/"+pagePath+query, nil)
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Vela-Device-Id", "device")
		rec := httptest.NewRecorder()
		mounted.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("page with query %q returned %d, want 404", query, rec.Code)
		}
	}
	getPage(pagePath+"?row=home.rsvclogos", &designed)
	if designed.Collection.ID != target || designed.SeeAll.Href != "/vela/v0/collections/"+target || len(designed.Rows) != 4 {
		t.Fatalf("collection page header or rows = %+v", designed)
	}
	if designed.Rows[0].Name == "" || designed.Rows[0].Continuation != "exhausted" {
		t.Fatalf("collection page rows must use the Home row shape: %+v", designed.Rows[0])
	}
	movies, shows := ids.RatingKeyGUID(core.MovieKey(1)), ids.RatingKeyGUID(core.ShowKey(1))
	recent := designed.Rows[0].Items
	addedItems := designed.Rows[3].Items
	if len(recent) != 2 || recent[0].ID != shows || recent[1].ID != movies || len(addedItems) != 1 || addedItems[0].ID != shows {
		t.Fatalf("release row = %v, added row = %v", recent, addedItems)
	}
	getPage("collections/"+wire.Rows[0].Items[0].TargetID+"/page?row=home.rsvclogos", &designed)
	if len(designed.Rows) != 2 || len(designed.Rows[0].Items) != 1 || designed.Rows[0].Items[0].ID != movies {
		t.Fatalf("the same layout must draw only from the selected collection: %+v", designed.Rows)
	}

	getPage(pagePath+"?row=home.rotherrow", &designed)
	if len(designed.Rows) != 1 || designed.Rows[0].Name != "Popular series" || len(designed.Rows[0].Items) != 1 || designed.Rows[0].Items[0].ID != shows {
		t.Fatalf("the same collection must follow the originating row's layout: %+v", designed.Rows)
	}

}

func TestVelaBootstrapPublishesPlaylistCards(t *testing.T) {
	ctx := t.Context()
	pl := frontend.Playlist{Key: core.PlaylistKey(23), Title: "Favorites"}
	mounted, err := (Frontend{ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
		Identity: identityFake{}, Sessions: frontendtest.Sessions{},
		Experience: frontendtest.Experience{RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.HomeFallbackOnly {
				return nil, nil
			}
			return []frontend.Row{{
				ID: "playlists", Title: "Recent Playlists", Purpose: "playlist",
				Entries: []frontend.RowEntry{{Kind: frontend.RowEntryPlaylist, Playlist: &pl, Handle: "playlist-receipt"}},
			}}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	req := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("X-Vela-Device-Id", "device")
	w := httptest.NewRecorder()
	mounted.Handler().ServeHTTP(w, req)
	var body struct {
		Rows []struct {
			Name  string
			Items []struct{ Kind, Name, ID, TargetID, ReceiptToken string }
		}
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Rows) != 1 || len(body.Rows[0].Items) != 1 {
		t.Fatalf("bootstrap: %d %s", w.Code, w.Body.String())
	}
	row, item := body.Rows[0], body.Rows[0].Items[0]
	if row.Name != "Recent Playlists" || item.Kind != "playlist" || item.Name != pl.Title || item.ID != ids.RatingKeyGUID(pl.Key) || item.TargetID != item.ID || item.ReceiptToken != "playlist-receipt" {
		t.Fatalf("row=%q card=%+v", row.Name, item)
	}
}
