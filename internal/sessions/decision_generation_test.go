package sessions

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A stale node can still hold the old decision in memory. Both its stop and
// its refresh must preserve the newer generation committed by another node.
func TestDecisionGenerationAcrossNodes(t *testing.T) {
	db := store.OpenTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	now := time.Now()
	clock := func() time.Time { return now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := NewDecisionArms(ctx, db, clock, "a", logger, &wg)
	b := NewDecisionArms(ctx, db, clock, "b", logger, &wg)
	old := DecisionOwner{ID: "public-player", UserID: 1, ClientID: "tv", SessionID: "player", Generation: "old-encoder"}
	fresh := old
	fresh.Generation = "new-encoder"
	key := core.MovieKey(1)
	a.Arm(t.Context(), old, key)
	b.Arm(t.Context(), fresh, key)
	if a.Current(old, key) || !a.Current(fresh, key) {
		t.Fatal("stale node failed to read committed generation")
	}
	a.Disarm(t.Context(), old, key)
	a.Refresh(now)
	a.ClearOwn() // A stale refresh must not transfer ownership of the new row.
	if !a.Armed(fresh, key) || !b.Armed(fresh, key) || !a.Current(fresh, key) || a.Stopped(t.Context(), fresh, key) {
		t.Fatal("old stop or refresh revoked new generation")
	}
	b.Disarm(t.Context(), fresh, key)
	a.Refresh(now)
	b.Refresh(now)
	if a.Armed(fresh, key) || b.Armed(fresh, key) {
		t.Fatal("current stop did not revoke its generation")
	}
	if !a.Stopped(t.Context(), fresh, key) || a.Stopped(t.Context(), old, key) {
		t.Fatal("stop not recorded against its own generation only")
	}
	if !a.Armed(fresh, 0) {
		t.Fatal("stop erased the decision-seen latch")
	}
}

func TestDecisionArmPublicationLeavesExpiryCleanupToJanitor(t *testing.T) {
	db := store.OpenTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	now := time.Now()
	clock := func() time.Time { return now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := NewDecisionArms(ctx, db, clock, "a", logger, &wg)
	b := NewDecisionArms(ctx, db, clock, "b", logger, &wg)
	owner := DecisionOwner{ID: "public-player", UserID: 1, ClientID: "tv", SessionID: "player", Generation: "encoder"}
	oldOwner := DecisionOwner{ID: "previous-player", UserID: 1, ClientID: "tv", SessionID: "previous", Generation: "previous-encoder"}
	expired, fresh, probe := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	a.Arm(t.Context(), oldOwner, expired)
	now = now.Add(4 * time.Minute)

	a.Arm(t.Context(), owner, fresh)
	probeOwner := owner
	probeOwner.Probe = true
	a.Arm(t.Context(), probeOwner, probe)
	if !b.Armed(owner, fresh) || b.Armed(oldOwner, expired) || b.Armed(probeOwner, probe) {
		t.Fatal("GET publication, expiry, or HEAD visibility was incorrect on the peer")
	}

	count := func(key core.RatingKey) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM plex_decision_arms WHERE title_key=?`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(expired); n != 1 {
		t.Fatalf("expired rows after publication = %d, want 1 pending janitor cleanup", n)
	}
	a.Refresh(now)
	if n := count(expired); n != 0 || !b.Armed(owner, fresh) || !b.Armed(probeOwner, probe) {
		t.Fatalf("janitor left %d expired rows or failed to refresh peer authorization", n)
	}
}

func TestDecisionHEADLeavesSharedDecisionUnchanged(t *testing.T) {
	db := store.OpenTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	now := time.Now()
	clock := func() time.Time { return now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := NewDecisionArms(ctx, db, clock, "a", logger, &wg)
	b := NewDecisionArms(ctx, db, clock, "b", logger, &wg)
	player := DecisionOwner{ID: "public-player", UserID: 1, ClientID: "tv", SessionID: "player", Generation: "encoder"}
	key := core.MovieKey(1)

	type armRow struct {
		active           int
		expires          int64
		node, generation string
	}
	read := func() armRow {
		t.Helper()
		var row armRow
		err := db.QueryRowContext(t.Context(), `SELECT active,expires,node_id,generation FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND title_key=?`, player.UserID, player.ClientID, player.SessionID, key).
			Scan(&row.active, &row.expires, &row.node, &row.generation)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	get, getSQL := store.WithQueryStats(t.Context())
	a.Arm(get, player, key)
	if getSQL.Writes() != 1 || getSQL.WriteTransactions() != 1 {
		t.Fatalf("decision SQL = %d writes in %d transactions, want 1 in 1", getSQL.Writes(), getSQL.WriteTransactions())
	}
	if !b.Armed(player, key) || !b.Current(player, key) {
		t.Fatal("peer missed authorization before any start or refresh")
	}

	active := read()
	now = now.Add(time.Second)
	head := player
	head.Probe = true
	req, headSQL := store.WithQueryStats(t.Context())
	b.Arm(req, head, key)
	if headSQL.Writes() != 0 || headSQL.WriteTransactions() != 0 {
		t.Fatalf("HEAD SQL = %d writes in %d transactions", headSQL.Writes(), headSQL.WriteTransactions())
	}
	b.Refresh(now)
	if got := read(); got != active {
		t.Fatalf("HEAD changed the current generation's row: got %+v, want %+v", got, active)
	}

	b.Disarm(t.Context(), player, key)
	if a.Armed(player, key) || !a.Stopped(t.Context(), player, key) {
		t.Fatal("a peer's stop before start failed to revoke the shared generation")
	}
	a.Refresh(now)
	stopped := read()
	head.Generation = "different-encoder"
	a.Arm(req, head, key)
	b.Arm(req, head, key)
	a.Refresh(now)
	b.Refresh(now)
	if got := read(); got != stopped {
		t.Fatalf("HEAD or refresh changed the stopped row: got %+v, want %+v", got, stopped)
	}
	if !a.Rearm(t.Context(), player, key) || !b.Armed(player, key) {
		t.Fatal("a decision that completed during a stop could not rearm its own generation")
	}
	b.Disarm(t.Context(), player, key)

	head.Probe = false
	a.Arm(t.Context(), head, key)
	if a.Rearm(t.Context(), player, key) || b.Current(player, key) {
		t.Fatal("rearming the old stopped decision overrode the replacement")
	}
}
