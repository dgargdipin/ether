package problems

import (
	"testing"
	"time"
)

func TestPollingRecoverySkipsBusyRecorder(t *testing.T) {
	ctx := t.Context()
	svc, _ := newTestService(t, Options{})
	svc.Report(ctx, Occurrence{Type: TypeDiskLow, Subject: Subject{Kind: "disk", ID: "data", Name: "Data"}})
	checkStatus := func(want string) {
		t.Helper()
		var status string
		err := svc.db.QueryRowContext(ctx, `SELECT status FROM problems WHERE type=? AND subject_id=?`, TypeDiskLow, "data").Scan(&status)
		if err != nil || status != want {
			t.Fatalf("problem status = %q, want %q, err = %v", status, want, err)
		}
	}
	svc.recordMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.RecoverOnPoll(ctx, TypeDiskLow, "data")
	}()
	select {
	case <-done:
		svc.recordMu.Unlock()
	case <-time.After(5 * time.Second):
		svc.recordMu.Unlock()
		<-done
		t.Fatal("the disk recovery waited for the recorder lock")
	}
	checkStatus(StatusOpen)
	svc.RecoverOnPoll(ctx, TypeDiskLow, "data")
	checkStatus(StatusResolved)
}

// Start-up recoveries read their kinds' open rows once per process; a row a
// previous run opened, and one this run opens later, still resolve.
func TestStartupRecoveryReadsOpenRowsOnce(t *testing.T) {
	ctx := t.Context()
	first, _ := newTestService(t, Options{})
	first.Report(ctx, Occurrence{Type: TypeOptionalStartup, Subject: Subject{Kind: "integration", ID: "n:a", Name: "A"}})

	svc := New(Options{DB: first.db, Now: first.now})
	svc.Recover(ctx, TypeOptionalStartup, "n:b", "")
	if svc.recoverable == nil || !svc.recoverable[key(TypeOptionalStartup, "n:a")] || len(svc.recoverable) != 1 {
		t.Fatalf("recovery snapshot = %v", svc.recoverable)
	}
	svc.Recover(ctx, TypeOptionalStartup, "n:a", "")
	svc.Report(ctx, Occurrence{Type: TypeOptionalStartup, Subject: Subject{Kind: "integration", ID: "n:c", Name: "C"}})
	svc.Recover(ctx, TypeOptionalStartup, "n:c", "")
	var open int
	if err := svc.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM problems WHERE status=?`, StatusOpen).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open problems = %d, err = %v", open, err)
	}
	if len(svc.recoverable) != 0 {
		t.Fatalf("recovery snapshot after resolving = %v", svc.recoverable)
	}
}
