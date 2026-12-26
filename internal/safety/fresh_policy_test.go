package safety

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestFreshPolicyDoesNotTrustLaggingCache(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writer, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Put(ctx, 1, Policy{RemoteDisabled: true, AllowedHours: []int{9}}); err != nil {
		t.Fatal(err)
	}
	if reader.Get(1).RemoteDisabled {
		t.Fatal("fixture cache unexpectedly refreshed")
	}
	fresh, err := reader.FreshPolicy(ctx, 1)
	if err != nil || !fresh.RemoteDisabled || len(fresh.AllowedHours) != 1 || fresh.AllowedHours[0] != 9 {
		t.Fatalf("fresh=%+v err=%v", fresh, err)
	}
	fresh.AllowedHours[0] = 12
	again, err := reader.FreshPolicy(ctx, 1)
	if err != nil || again.AllowedHours[0] != 9 {
		t.Fatalf("fresh alias=%+v err=%v", again, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE safety_policies SET policy='not-json' WHERE user_id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.FreshPolicy(ctx, 1); err == nil {
		t.Fatal("malformed durable policy accepted")
	}
}

func TestPolicyPatchKeepsCurrentOwnerLimits(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	writer, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	const viewerID = 12
	if err := writer.Put(ctx, viewerID, Policy{RemoteDisabled: true, DailyMinutesSchoolDay: 20, BlockedGenres: []string{"Horror"}}); err != nil {
		t.Fatal(err)
	}
	if stale.Get(viewerID).RemoteDisabled {
		t.Fatal("test service unexpectedly observed the owner write")
	}
	if err := stale.Patch(ctx, viewerID, func(p *Policy) error {
		p.ContentGuideEnabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p, err := stale.FreshPolicy(ctx, viewerID)
	if err != nil || !p.RemoteDisabled || p.DailyMinutesSchoolDay != 20 || len(p.BlockedGenres) != 1 || p.BlockedGenres[0] != "Horror" || !p.ContentGuideEnabled {
		t.Fatalf("edited policy lost existing fields: %+v %v", p, err)
	}
	denied := errors.New("edit denied")
	if err := stale.Patch(ctx, viewerID+1, func(*Policy) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("denied edit returned %v", err)
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM safety_policies WHERE user_id=?)`, viewerID+1).Scan(&exists); err != nil || exists {
		t.Fatalf("denied edit left a policy row: exists=%t, err=%v", exists, err)
	}
}
