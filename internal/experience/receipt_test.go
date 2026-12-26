package experience

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestReceiptsSharedScopeAndRevocation(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	active := true
	allowed := true
	calls := 0
	opts := ReceiptOptions{AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return true
	}, DB: db, TTL: time.Minute, MaxPerDevice: 2, Now: func() time.Time { return now }, Active: func(_ context.Context, id int64) (*core.User, error) {
		if !active {
			return nil, errors.New("revoked")
		}
		return &core.User{ID: id}, nil
	}, Allowed: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject) bool { return allowed }, Record: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, s ReceiptSubject, _ frontend.RowInteractionKind) error {
		calls++
		if s.ID != "movie" {
			t.Fatal("subject changed")
		}
		return nil
	}}
	a, err := NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1}
	dev := core.Device{ID: "tv"}
	h, err := a.Issue(ctx, viewer, dev, "plex", ReceiptSubject{Kind: "title", ID: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	i := frontend.RowInteraction{Viewer: viewer, Device: dev, Protocol: "plex", Handle: h, Kind: frontend.RowImpression}
	if err = b.Report(ctx, i); err != nil {
		t.Fatal(err)
	}
	if err = a.Report(ctx, i); err != nil || calls != 1 {
		t.Fatalf("duplicate: calls=%d err=%v", calls, err)
	}
	i.Kind = frontend.RowClick
	if err = b.Report(ctx, i); err != nil || calls != 2 {
		t.Fatalf("separate action: %d %v", calls, err)
	}
	i.Protocol = "jellyfin"
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("wrong surface accepted")
	}
	i.Protocol = "plex"
	i.Device.ID = "other"
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("wrong device accepted")
	}
	i.Device = dev
	i.Viewer = &core.User{ID: 2}
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("wrong viewer accepted")
	}
	i.Viewer = viewer
	i.Handle = "invalid"
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("forged receipt accepted")
	}
	i.Handle = h
	allowed = false
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("revoked policy accepted")
	}
	allowed = true
	active = false
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("inactive viewer accepted")
	}
	active = true
	now = now.Add(time.Minute)
	if !errors.Is(b.Report(ctx, i), ErrReceipt) {
		t.Fatal("expired receipt accepted")
	}
}
func TestReceiptCapAndHashStorage(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	s, err := NewReceipts(ReceiptOptions{AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return true
	}, DB: db, TTL: time.Minute, MaxPerDevice: 1, Now: func() time.Time { return now }, Active: func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, Allowed: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject) bool { return true }, Record: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) error {
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 1}
	d := core.Device{ID: "tv"}
	subject := ReceiptSubject{Kind: "row", ID: "r"}
	h, err := s.Issue(ctx, u, d, "plex", subject)
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err = db.QueryRowContext(ctx, `SELECT hash FROM experience_receipts`).Scan(&stored); err != nil || stored == h {
		t.Fatal("raw receipt persisted")
	}
	// Unused authority must yield to a new visit even before expiry.
	replacement, err := s.Issue(ctx, u, d, "plex", subject)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Report(ctx, frontend.RowInteraction{Viewer: u, Device: d, Protocol: "plex", Handle: h, Kind: frontend.RowImpression}); !errors.Is(err, ErrReceipt) {
		t.Fatalf("evicted receipt authorized: %v", err)
	}
	if err = s.Report(ctx, frontend.RowInteraction{Viewer: u, Device: d, Protocol: "plex", Handle: replacement, Kind: frontend.RowImpression}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Issue(ctx, u, d, "plex", subject)
	var capacity *frontend.ReceiptCapacityError
	if !errors.As(err, &capacity) || capacity.RetryAfter != time.Minute {
		t.Fatalf("capacity hint: %v", err)
	}
	var receipts, headers int
	if err = db.QueryRow(`SELECT COUNT(*) FROM experience_receipts`).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT COUNT(*) FROM capability_headers WHERE namespace='experience.receipt'`).Scan(&headers); err != nil || receipts != 1 || headers != 1 {
		t.Fatalf("receipt/header quota %d/%d: %v", receipts, headers, err)
	}
	// A generation change supersedes even claimed authority in this surface.
	s.opts.Generation = func(context.Context, *core.User, core.Device, core.Protocol) (int64, error) { return 1, nil }
	if _, err = s.Issue(ctx, u, d, "plex", subject); err != nil {
		t.Fatalf("superseded quota: %v", err)
	}
	if live, err := s.receiptsLive(ctx, u.ID, d.ID, "plex", []string{replacement}); err != nil || live {
		t.Fatalf("retired cached page remained live: %v %v", live, err)
	}
	now = now.Add(time.Minute)
	if _, err = s.Issue(ctx, u, d, "plex", subject); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptConcurrentDuplicate(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var calls atomic.Int64
	o := ReceiptOptions{AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return true
	}, DB: db, TTL: time.Minute, MaxPerDevice: 8, Active: func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, Allowed: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject) bool { return true }, Record: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) error {
		calls.Add(1)
		return nil
	}}
	a, err := NewReceipts(o)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewReceipts(o)
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 1}
	d := core.Device{ID: "tv"}
	h, err := a.Issue(ctx, u, d, "plex", ReceiptSubject{Kind: "row", ID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	i := frontend.RowInteraction{Viewer: u, Device: d, Protocol: "plex", Handle: h, Kind: frontend.RowImpression}
	errs := make(chan error, 2)
	go func() { errs <- a.Report(ctx, i) }()
	go func() { errs <- b.Report(ctx, i) }()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("recorded %d times", calls.Load())
	}
}

func TestReceiptAuthorizationCanReadSameDB(t *testing.T) {
	db := store.OpenTest(t)
	// A held transaction must block a nested DB read on either backend.
	db.SetMaxOpenConns(1)
	// The first checkout after loading the SQLite image installs session work.
	// Complete fixture setup before timing issuance and reporting.
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatalf("prepare receipt database: %v", err)
	}
	var activeReads, allowedReads int
	check := func(ctx context.Context, authorization string) error {
		var n int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts`).Scan(&n)
		if err != nil {
			t.Errorf("%s authorization read: %v", authorization, err)
		}
		return err
	}
	s, err := NewReceipts(ReceiptOptions{AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return true
	}, DB: db, TTL: time.Minute, MaxPerDevice: 2, Active: func(ctx context.Context, id int64) (*core.User, error) {
		if err := check(ctx, "active viewer"); err != nil {
			return nil, err
		}
		activeReads++
		return &core.User{ID: id}, nil
	}, Allowed: func(ctx context.Context, _ *core.User, _ core.Device, _ core.Protocol, _ ReceiptSubject) bool {
		if check(ctx, "subject policy") != nil {
			return false
		}
		allowedReads++
		return true
	}, Record: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) error {
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 1}
	d := core.Device{ID: "tv"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	h, err := s.Issue(ctx, u, d, "plex", ReceiptSubject{Kind: "row", ID: "r"})
	if err != nil {
		t.Fatalf("issue receipt: %v", err)
	}
	if activeReads != 1 || allowedReads != 1 {
		t.Fatalf("issue authorization reads: active=%d allowed=%d", activeReads, allowedReads)
	}
	if err = s.Report(ctx, frontend.RowInteraction{Viewer: u, Device: d, Protocol: "plex", Handle: h, Kind: frontend.RowClick}); err != nil {
		t.Fatalf("report click: %v", err)
	}
	if activeReads != 2 || allowedReads != 2 {
		t.Fatalf("authorization reads after report: active=%d allowed=%d", activeReads, allowedReads)
	}
}

func TestReceiptPersistsTrustedImpressionAcrossNodes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	calls := 0
	opts := ReceiptOptions{AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return true
	}, DB: db, TTL: time.Minute, MaxPerDevice: 10, Active: func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, Allowed: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, s ReceiptSubject) bool {
		return s.Impression != nil && len(s.Impression.Items) == 2
	}, Record: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, s ReceiptSubject, _ frontend.RowInteractionKind) error {
		calls++
		if s.Impression.Items[0] != 11 || s.Impression.Items[1] != 12 || s.Impression.Situation.Daypart != "evening" || s.Impression.Collection != 44 || s.Impression.Item != 45 || s.Impression.ViewID != "2" || len(s.Impression.Entries) != 2 || s.Impression.Entries[1].ID != "channel-a" {
			t.Fatal("snapshot changed")
		}
		return nil
	}}
	a, _ := NewReceipts(opts)
	b, _ := NewReceipts(opts)
	v := &core.User{ID: 1}
	d := core.Device{ID: "tv"}
	imp := &core.NeutralImpression{RowID: "row", Purpose: "recommendation", Rank: 2, Items: []core.RatingKey{11, 12}, Situation: core.HomeSituation{Daypart: "evening"}, Collection: 44, Item: 45, ViewID: "2", Placement: "library", Entries: []core.NeutralEntryRef{{Kind: "title", ID: "11"}, {Kind: "liveChannel", ID: "channel-a"}}}
	h, err := a.Issue(ctx, v, d, "jellyfin", ReceiptSubject{Kind: "row", ID: "row", Purpose: imp.Purpose, Rank: 2, Impression: imp})
	if err != nil {
		t.Fatal(err)
	}
	imp.Items[0] = 99
	event := frontend.RowInteraction{Viewer: v, Device: d, Protocol: "jellyfin", Handle: h, Kind: frontend.RowImpression}
	if err = b.Report(ctx, event); err != nil {
		t.Fatal(err)
	}
	if err = a.Report(ctx, event); err != nil || calls != 1 {
		t.Fatalf("replay: %d %v", calls, err)
	}
}

func TestReceiptRejectsActionBeforeClaim(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	allow := false
	calls := 0
	opts := ReceiptOptions{DB: db, TTL: time.Minute, MaxPerDevice: 2, Active: func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, Allowed: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject) bool { return true }, AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return allow
	}, Record: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) error {
		calls++
		return nil
	}}
	s, err := NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	v := &core.User{ID: 1}
	d := core.Device{ID: "tv"}
	h, err := s.Issue(ctx, v, d, "jellyfin", ReceiptSubject{Kind: "title", ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	i := frontend.RowInteraction{Viewer: v, Device: d, Protocol: "jellyfin", Handle: h, Kind: frontend.RowClick}
	if !errors.Is(s.Report(ctx, i), ErrReceipt) {
		t.Fatal("unsupported action accepted")
	}
	allow = true
	if err = s.Report(ctx, i); err != nil || calls != 1 {
		t.Fatalf("denial consumed receipt: %d %v", calls, err)
	}
}

func TestEntryReceiptRequiresMatchingSnapshot(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var got ReceiptSubject
	s, err := NewReceipts(ReceiptOptions{DB: db, TTL: time.Minute, MaxPerDevice: 3, Active: func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, Allowed: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject) bool { return true }, AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
		return true
	}, Record: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, subject ReceiptSubject, _ frontend.RowInteractionKind) error {
		got = subject
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	imp := &core.NeutralImpression{RowID: "row", Purpose: "collection", Rank: 2, Collection: 44, Item: 45, Entries: []core.NeutralEntryRef{{Kind: "title", ID: "123"}}}
	v := &core.User{ID: 1}
	d := core.Device{ID: "tv"}
	if _, err = s.Issue(ctx, v, d, "jellyfin", ReceiptSubject{Kind: "title", ID: "row/title/456", Purpose: imp.Purpose, Rank: 2, Impression: imp}); !errors.Is(err, ErrReceipt) {
		t.Fatal("accepted entry outside snapshot")
	}
	h, err := s.Issue(ctx, v, d, "jellyfin", ReceiptSubject{Kind: "title", ID: "row/title/123", Purpose: imp.Purpose, Rank: 2, Impression: imp})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Report(ctx, frontend.RowInteraction{Viewer: v, Device: d, Protocol: "jellyfin", Handle: h, Kind: frontend.RowClick}); err != nil || got.Impression == nil || got.Impression.Item != 45 || got.Impression.Collection != 44 {
		t.Fatalf("scope lost: %+v %v", got, err)
	}
}
