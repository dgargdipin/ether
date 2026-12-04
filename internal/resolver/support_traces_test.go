package resolver

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSupportTraceCapOnlyIncludesMatchingIdentity(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	now := time.Now().Truncate(time.Second)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(tr Trace) {
		t.Helper()
		raw, err := json.Marshal(tr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_history(resolved_at,rating_key,trace) VALUES(?,?,?)`,
			tr.At.Unix(), tr.TitleKey, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	insert(Trace{At: now, TitleKey: core.MovieKey(1), UserID: 42, ClientID: "requested", Winner: "release"})
	insert(Trace{At: now.Add(time.Second), TitleKey: core.MovieKey(2), UserID: 7, Winner: "release"})
	insert(Trace{At: now.Add(time.Second), TitleKey: core.MovieKey(3), UserID: 42, Winner: "release"})
	for i := range maxSupportTraces * 4 {
		insert(Trace{At: now.Add(2 * time.Second), TitleKey: core.MovieKey(int64(i + 4)), UserID: 42, ClientID: "other", Winner: "release"})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got, err := svc.SupportTraces(ctx, now, now.Add(time.Minute), 42, "requested")
	if err != nil || len(got) != 2 || got[0].Trace.TitleKey != core.MovieKey(1) || got[1].Trace.TitleKey != core.MovieKey(3) {
		t.Fatalf("support traces = %+v, %v", got, err)
	}
}

func TestSupportTracesDeduplicatesCompactedHistory(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	now := time.Now()
	tr := Trace{
		At: now, TitleKey: core.MovieKey(1), UserID: 42, ClientID: "requested",
		Winner: "release", Candidates: make([]CandidateTrace, maxTraceCandidates+1),
	}
	svc.addTrace(tr)
	svc.queueHistory(tr, nil)
	got, err := svc.SupportTraces(t.Context(), now, now, 42, "requested")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d traces, want one: %v", len(got), err)
	}
	if count := len(got[0].Trace.Candidates); count != len(tr.Candidates) {
		t.Fatalf("got %d candidates, want all %d from memory", count, len(tr.Candidates))
	}
}
