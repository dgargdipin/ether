package debrid

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// A caller may retry as soon as its first block fails. No remaining flight
// from that failed run may still be joinable when the caller wakes.
func TestFailedRunRetiresAllFlightsBeforeWakingReaders(t *testing.T) {
	const count = 4096
	f := &remoteFile{flights: make(map[int64]*blockFlight), raSlots: make(chan struct{}, 1)}
	f.raSlots <- struct{}{} // force the cancelled prefetch down its failure path
	fls := make([]*blockFlight, count)
	for i := range fls {
		fls[i] = &blockFlight{done: make(chan struct{})}
		f.flights[int64(i)] = fls[i]
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		f.fetchRun(ctx, 0, fls, fetchPrefetch, false)
	}()
	<-fls[0].done
	f.bmu.Lock()
	remaining := len(f.flights)
	f.bmu.Unlock()
	<-finished
	if remaining != 0 {
		t.Fatalf("first reader woke with %d failed flights still joinable", remaining)
	}
	for i, fl := range fls {
		select {
		case <-fl.done:
		default:
			t.Fatalf("block %d was not notified", i)
		}
		if !errors.Is(fl.err, errRunCancelled) {
			t.Fatalf("block %d error = %v", i, fl.err)
		}
	}
}

// Container-index reads (fetchMetadata / ReadMetadataAtContext) run
// concurrently with player startup and seeks. If a metadata read joins an
// in-flight playback or read-ahead run that is subsequently cancelled by a
// seek, it must retry under its own epoch instead of aborting with
// errRunCancelled.
func TestReadMetadataRetriesCancelledJoinedFlight(t *testing.T) {
	r := newEngineRig(t, 4*testBlock, -1)
	ctx := context.Background()
	raw, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	f := raw.(*httpSource).f

	cancelled := &blockFlight{done: make(chan struct{}), mode: fetchReadAhead, first: 0, err: errRunCancelled}
	close(cancelled.done)

	// Speculative read-ahead must still stop on a cancelled joined flight.
	raEpoch, raCancel := newSeekEpoch(ctx)
	defer raCancel()
	if _, err := f.block(raEpoch, 0, fetchReadAhead, 1, raEpoch, cancelled); !errors.Is(err, errRunCancelled) {
		t.Fatalf("fetchReadAhead err = %v, want errRunCancelled", err)
	}

	// Metadata reads must retry when a joined flight is cancelled while their
	// own epoch is still live.
	epoch, cancel := newSeekEpoch(ctx)
	defer func() {
		cancel()
		runs, _ := epoch.Value(seekRunsKey{}).(*seekRuns)
		runs.wait()
	}()
	got, err := f.block(epoch, 0, fetchMetadata, 1, epoch, cancelled)
	if err != nil {
		t.Fatalf("fetchMetadata failed after joined flight cancellation: %v", err)
	}
	if !bytes.Equal(got, r.media.data[:testBlock]) {
		t.Fatal("fetchMetadata returned mismatched block bytes after retry")
	}
	if reqs := r.media.requests.Load(); reqs == 0 {
		t.Fatal("expected metadata retry to issue a media range request")
	}
}
