package safety

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/store"
)

// A policy saved on one node applies on the other after the invalidation.
func TestPolicyChangeReachesOtherNode(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	a, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))
	defer a.Close()
	defer b.Close()
	before := b.Generation()
	if err := a.Put(ctx, 7, Policy{MaxBitrateKbps: 2000, RemoteDisabled: true, BlockedGenres: []string{"Horror"}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for b.Get(7).MaxBitrateKbps != 2000 {
		if time.Now().After(deadline) {
			t.Fatal("node B never saw the policy")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !b.Get(7).RemoteDisabled {
		t.Fatalf("policy %+v", b.Get(7))
	}
	if b.Generation() == before {
		t.Fatal("follower policy changed without advancing the cache generation")
	}
	current := b.Generation()
	if err := b.reload(ctx); err != nil {
		t.Fatal(err)
	}
	if b.Generation() != current {
		t.Fatal("unchanged policy advanced the cache generation")
	}
}
