package resolver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryCompactionPreservesLegacyDecision(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Real diagnostics can repeat rule names, reasons and outcomes across
	// the same slate. Keep all of them when the packed decision fits.
	tr := Trace{
		Winner: "winner",
		Candidates: []CandidateTrace{
			{ReleaseID: "winner", Name: "Movie.1080p", Healthy: true},
			{ReleaseID: "other", Rejected: true, Reason: strings.Repeat("Replay preference explanation. ", 60_000)},
		},
	}
	raw, err := json.Marshal(tr)
	if err != nil || len(raw) < historyTraceLimit {
		t.Fatalf("invalid migration fixture: %d bytes, %v", len(raw), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO resolver_history(resolved_at,rating_key,trace) VALUES(1,1,?)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := compactHistoryRange(ctx, tx, "1=1", nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var packed string
	if err := db.QueryRowContext(ctx, "SELECT trace FROM resolver_history").Scan(&packed); err != nil {
		t.Fatal(err)
	}
	var decoded Trace
	if err := DecodeHistoryTrace(packed, &decoded); err != nil || len(packed) > historyTraceLimit {
		t.Fatalf("invalid packed trace: %d bytes, %v", len(packed), err)
	}
	if decoded.Winner != tr.Winner || len(decoded.Candidates) != 2 || decoded.Candidates[1].Reason != tr.Candidates[1].Reason {
		t.Fatal("migration lost the original decision")
	}
}
