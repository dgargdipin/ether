package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

type interruptedStatSample struct {
	*fakeFetcher
	cancel context.CancelFunc
	other  string
}

func (f interruptedStatSample) StatStream(ctx context.Context, ids []string, result func(string, bool) bool) error {
	defer f.cancel()
	if f.other == "present" {
		result(ids[1], true)
	}
	core.ReleaseEvidenceFrom(ctx).NoteAbsent(ids[0], []string{"provider-a", "provider-b"})
	result(ids[0], false)
	if f.other == "transport" {
		return errors.New("provider disconnected")
	}
	return context.Canceled
}

func TestInterruptedHealthSampleRequiresOnlyExplicitAbsence(t *testing.T) {
	for _, other := range []string{"unanswered", "present", "transport", "empty"} {
		t.Run(other, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, _ := core.WithReleaseEvidence(parent)
			f := interruptedStatSample{fakeFetcher: newFakeFetcher(), cancel: cancel, other: other}
			e := newTestEngine(t, f, nil, Options{})
			file := &nzb.File{Name: "movie.mkv", Segments: []nzb.Segment{
				{Number: 1, MessageID: "missing@example.com"},
				{Number: 2, MessageID: "second@example.com"},
			}}
			if other == "empty" {
				file.Segments[1].MessageID = ""
			}
			pf := newPostedFile(0, file, 0, nil)
			out := e.checkProbes(ctx, time.Time{}, []healthProbe{
				{ref: slotRef{pf: pf, slot: 0}},
				{ref: slotRef{pf: pf, slot: 1}},
			})
			if want := other == "unanswered"; out.allObservedAbsent != want {
				t.Fatalf("confirmed absence = %v, want %v (sample: %+v)", out.allObservedAbsent, want, out)
			}
		})
	}
}

type mixedSampleFetcher struct {
	*fakeFetcher
	probes  atomic.Int32
	missing bool
}

func (f *mixedSampleFetcher) CheckBodyPart(ctx context.Context, _ string, _ []string, _ core.Priority, _ core.ArticlePart) error {
	if f.probes.Add(1) == 1 {
		return context.DeadlineExceeded
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(20 * time.Millisecond):
		if f.missing {
			return core.ErrArticleMissing
		}
		return nil
	}
}

func TestConfirmedMissingSampleWinsOverEarlierTransientSample(t *testing.T) {
	for _, missing := range []bool{true, false} {
		f := &mixedSampleFetcher{fakeFetcher: newFakeFetcher(), missing: missing}
		doc := post(t, f.fakeFetcher, 10_000, postFile{name: "movie.mkv", data: mkvBytes(1, 1_000_000)})
		e := newTestEngine(t, f, nil, Options{HealthSamples: 12, HealthParallel: 12})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		ok, err := e.Check(ctx, doc)
		cancel()
		if ok || err == nil {
			t.Fatalf("missing=%v: healthy=%v error=%v", missing, ok, err)
		}
		if missing && !errors.Is(err, core.ErrArticleMissing) {
			t.Fatalf("timeout hid a confirmed missing article: %v", err)
		}
		if !missing && (!errors.Is(err, context.DeadlineExceeded) || errors.Is(err, core.ErrArticleMissing)) {
			t.Fatalf("transient failure became a false missing verdict: %v", err)
		}
	}
}
