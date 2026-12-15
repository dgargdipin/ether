package stream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// TestHealthCheckCatchesEarlyGapOverNNTP reproduces WI-5005 over real NNTP:
// a release with a missing article just past the old 12-article head window
// (slot 14, ~10-20 MB into a typical 750 KB/article post) and before the first
// spread sample used to pass Check() and then fail mid-stream on ReadAt with
// core.ErrArticleMissing.
func TestHealthCheckCatchesEarlyGapOverNNTP(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})

	// 4,096 segments so the scaled head covers slot 14 while the first
	// spread sample sits much later.
	const (
		segSize = 8_000
		numSegs = 4096
		gapSlot = 14 // 0-based; part 15
	)
	rel, err := srv.Post(
		map[string][]byte{"Matrix.4K.Remux.mkv": mkvBytes(7, segSize*numSegs)},
		segSize,
		nntptest.PostOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	missingID := strings.Trim(rel.Files[0].Segments[gapSlot].MessageID, "<>")
	srv.SetFault(func(cmd, arg string) nntptest.Fault {
		if (cmd == "STAT" || cmd == "BODY") && strings.Trim(arg, "<>") == missingID {
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})

	quietLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	fetcher := usenet.New([]config.UsenetProvider{srv.Provider("frugal", 4)}, usenet.Options{
		Logger:  quietLog,
		MinIdle: -1,
		Retries: 0,
	})
	t.Cleanup(func() { _ = fetcher.Close() })

	e := newTestEngine(t, fetcher, nil, Options{})
	ctx := context.Background()

	ok, err := e.Check(ctx, rel.NZB)
	if ok || !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("Check(early gap at slot %d/%d) = (%v, %v); want (false, ErrArticleMissing)", gapSlot, numSegs, ok, err)
	}
}

// A 4K RAR can cover the opening segment and still be missing an article
// in the first volume, before the player has filled its startup buffer.
func TestHealthSampleCoversEarlyGapInLargeArchive(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	const slotsPerVolume, volumeCount, gapSlot = 700, 100, 107
	files := make([]*postedFile, volumeCount)
	for i := range files {
		f := &nzb.File{ExpectedSegments: slotsPerVolume}
		f.Segments = make([]nzb.Segment, slotsPerVolume)
		for j := range f.Segments {
			f.Segments[j] = nzb.Segment{Number: j + 1, Bytes: 750 * 1024, MessageID: "article"}
		}
		files[i] = newPostedFile(i, f, 0, nil)
	}
	refs, _ := e.selectHealthSamples(files, 0)
	for _, ref := range refs {
		if ref.pf == files[0] && ref.slot == gapSlot {
			return
		}
	}
	t.Fatalf("health sample missed part %d in the first volume", gapSlot+1)
}

// TestHealthCheckFalsePassRate measures the exact false-pass rate of the
// default health sample selection for a single contiguous gap of size G placed
// at every possible starting offset in releases of realistic sizes.
func TestHealthCheckFalsePassRate(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})

	measure := func(totalSlots int, segBytes int64, gapSizes []int) {
		f := &nzb.File{Name: "release.mkv", ExpectedSegments: totalSlots}
		f.Segments = make([]nzb.Segment, totalSlots)
		for i := 0; i < totalSlots; i++ {
			f.Segments[i] = nzb.Segment{
				Number:    i + 1,
				Bytes:     segBytes,
				MessageID: "seg",
			}
		}
		pf := newPostedFile(0, f, 0, nil)
		refs, _ := e.selectHealthSamples([]*postedFile{pf}, 0)

		sampled := make([]bool, totalSlots)
		for _, r := range refs {
			sampled[r.slot] = true
		}

		// Prefix sums of sampled slots so we can check any [start, start+g) in O(1).
		prefix := make([]int, totalSlots+1)
		for i := 0; i < totalSlots; i++ {
			prefix[i+1] = prefix[i]
			if sampled[i] {
				prefix[i+1]++
			}
		}

		t.Logf("release=%d slots (%.1f GB): %d sampled slots", totalSlots, float64(int64(totalSlots)*segBytes)/(1<<30), len(refs))
		for _, g := range gapSizes {
			if g > totalSlots {
				continue
			}
			positions := totalSlots - g + 1
			missed := 0
			for start := 0; start < positions; start++ {
				if prefix[start+g]-prefix[start] == 0 {
					missed++
				}
			}
			rate := 100.0 * float64(missed) / float64(positions)
			t.Logf("  gap=%4d articles (%6.1f MB): false-pass = %6.2f%% (%d/%d)", g, float64(int64(g)*segBytes)/(1<<20), rate, missed, positions)
		}
	}

	const avgSegBytes = 750 * 1024 // ~750 KiB typical usenet article
	// 2 GB 1080p episode (~2,700 articles)
	measure(2700, avgSegBytes, []int{1, 5, 10, 25, 50, 100, 250})
	// 45 GB 4K remux (~60,000 articles)
	measure(60000, avgSegBytes, []int{1, 5, 10, 25, 50, 100, 250, 500, 1000})
}

func TestSelectHealthSamplesSmallReleaseCostAndBoundedReservation(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	makePosted := func(name string, slots int) *postedFile {
		f := &nzb.File{Name: name, ExpectedSegments: slots}
		f.Segments = make([]nzb.Segment, slots)
		for i := range slots {
			f.Segments[i] = nzb.Segment{Number: i + 1, Bytes: 750 * 1024, MessageID: "seg"}
		}
		return newPostedFile(0, f, 0, nil)
	}

	// Small 100-article release keeps main's exact 22-sample startup cost.
	smallRefs, _ := e.selectHealthSamples([]*postedFile{makePosted("small.mkv", 100)}, 0)
	if len(smallRefs) != 22 {
		t.Fatalf("100-article release samples = %d, want 22", len(smallRefs))
	}

	// Mid-size 2,700-article (~2 GB) release keeps main's probe count.
	midRefs, _ := e.selectHealthSamples([]*postedFile{makePosted("mid.mkv", 2700)}, 0)
	if len(midRefs) != 23 {
		t.Fatalf("2700-article release samples = %d, want 23", len(midRefs))
	}

	// Bounded 32-probe preflight on a 4,096-article release must stay within
	// 32 probes AND still cover early head slots (including slot 7).
	largePF := makePosted("large.mkv", 4096)
	boundedRefs, _ := e.selectHealthSamples([]*postedFile{largePF}, 32)
	if len(boundedRefs) > 32 {
		t.Fatalf("bounded preflight samples = %d, want <= 32", len(boundedRefs))
	}
	covered := make(map[int]bool, len(boundedRefs))
	for _, r := range boundedRefs {
		covered[r.slot] = true
	}
	for slot := range 12 {
		if !covered[slot] {
			t.Fatalf("bounded 32-probe preflight missed early head slot %d on 4096-article release", slot)
		}
	}

	// Bounded 32-probe preflight on a multi-volume release must cover both the
	// baseline head and every volume's first and last slots within the cap.
	vols := []*postedFile{
		makePosted("vol1.rar", 10000),
		makePosted("vol2.rar", 10000),
		makePosted("vol3.rar", 10000),
		makePosted("vol4.rar", 10000),
	}
	volRefs, _ := e.selectHealthSamples(vols, 32)
	if len(volRefs) > 32 {
		t.Fatalf("multi-volume bounded preflight samples = %d, want <= 32", len(volRefs))
	}
	seenRef := make(map[slotRef]bool, len(volRefs))
	for _, r := range volRefs {
		seenRef[r] = true
	}
	for slot := range 12 {
		if !seenRef[slotRef{vols[0], slot}] {
			t.Fatalf("multi-volume bounded preflight missed head slot %d", slot)
		}
	}
	for i, pf := range vols {
		if !seenRef[slotRef{pf, 0}] || !seenRef[slotRef{pf, pf.numSlots() - 1}] {
			t.Fatalf("multi-volume bounded preflight missed endpoint of volume %d", i)
		}
	}
}
