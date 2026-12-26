package segcache

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestSMBFloorReservationIsSharedAcrossNodes(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dir := t.TempDir()
	var nodes []*Cache
	for _, id := range []string{"first", "second"} {
		c, err := OpenShared(dir, 1000, db, id, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		nodes = append(nodes, c)
	}

	type result struct {
		lease string
		err   error
	}
	results := make(chan result, len(nodes))
	start := make(chan struct{})
	for _, c := range nodes {
		go func() {
			<-start
			lease, _, _, err := c.shared.claimSMBSegment(60, 0, diskLimit{bytes: 100, valid: true})
			results <- result{lease, err}
		}()
	}
	close(start)
	var reserved int
	for range nodes {
		got := <-results
		switch {
		case got.err == nil && got.lease != "":
			reserved++
		case errors.Is(got.err, ErrPoolFull):
		default:
			t.Errorf("unexpected reservation result: %+v", got)
		}
	}
	if reserved != 1 {
		t.Fatalf("%d writes reserved 60 bytes each against a shared cap of 100", reserved)
	}
}

func TestEvictWholeFilesDefersUnlinkPending(t *testing.T) {
	freed, err := evictWholeFiles(0, func() ([]FileCandidate, error) {
		t.Fatal("candidates called when need <= 0")
		return nil, nil
	})
	if err != nil || freed != 0 {
		t.Fatalf("evictWholeFiles(0) = (%d, %v), want (0, nil)", freed, err)
	}

	now := time.Now()
	freed, err = evictWholeFiles(50, func() ([]FileCandidate, error) {
		return []FileCandidate{
			{LastUsed: now, Deferred: true, Evict: func() (int64, error) { return 0, nil }},
			{LastUsed: now.Add(time.Second), Deferred: true, Evict: func() (int64, error) { return 60, nil }},
		}, nil
	})
	if !errors.Is(err, ErrFileUnlinkPending) || freed != 60 {
		t.Fatalf("evictWholeFiles deferred = (%d, %v), want (60, ErrFileUnlinkPending)", freed, err)
	}
}
