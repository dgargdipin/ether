package stream

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	at "github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// postManyMemberAlbum posts a multi-volume RAR5 album shaped like a real one:
// many small members, several member headers inside each volume.
func postManyMemberAlbum(t *testing.T, base string, members, memberSize, volSize, partSize int) *reuseAlbum {
	t.Helper()
	a := &reuseAlbum{f: newFakeFetcher()}
	var rf []at.RARFile
	for i := 0; i < members; i++ {
		name := fmt.Sprintf("%02d-track-%d.flac", i+1, i+1)
		data := flacBytes(uint64(1000+i), memberSize)
		a.names = append(a.names, name)
		a.tracks = append(a.tracks, data)
		rf = append(rf, at.RARFile{Name: name, Data: data})
	}
	vols, err := at.BuildRAR(rf, at.RAROptions{Version: 5, VolumeSize: int64(volSize)})
	if err != nil {
		t.Fatalf("BuildRAR: %v", err)
	}
	a.vols = len(vols)
	var files []postFile
	for i, v := range vols {
		files = append(files, postFile{name: fmt.Sprintf("%s.part%02d.rar", base, i+1), data: v})
	}
	a.raw = post(t, a.f, partSize, files...)
	return a
}

type scanRun struct {
	members  []core.ReleaseMember
	kept     bool
	fetches  int
	fellBack bool
	read     int64 // header requests admitted, including any replay
	left     int64
}

// scanRAR lists a posted RAR album's members with a fresh engine, either with
// the parallel or the original serial volume scan, and a header byte budget.
func scanRAR(t *testing.T, a *reuseAlbum, parallel bool, budget int64) scanRun {
	t.Helper()
	return scanRAROpts(t, a, parallel, budget, Options{})
}

func scanRAROpts(t *testing.T, a *reuseAlbum, parallel bool, budget int64, opts Options) scanRun {
	t.Helper()
	old := archiveListParallelVolumes
	archiveListParallelVolumes = parallel
	defer func() { archiveListParallelVolumes = old }()
	e := newTestEngine(t, a.f, nil, opts)
	rel, err := e.acquire(a.raw)
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	ctx := context.Background()
	b := &builder{e: e, rel: rel, prio: core.PriorityLive}
	var remaining atomic.Int64
	remaining.Store(budget)
	b.budget = &remaining
	b.rarSpeculativeLeft = archiveListParallelCeilingFactor * budget
	var serialBytes int64
	wrap := func(r io.ReaderAt) io.ReaderAt {
		meter := archiveScanReaderFunc(func(p []byte, off int64) (int, error) {
			serialBytes += int64(len(p))
			return r.ReadAt(p, off)
		})
		return budgetReaderAt{r: meter, remaining: &remaining}
	}
	a.f.resetCounts()
	a.f.maxInflight.Store(0)
	ms, _ := b.listRARSetMembers(ctx, rel.files, wrap)
	run := scanRun{fellBack: b.rarFellBack, read: b.rarParallelBytes + serialBytes, left: remaining.Load(), members: ms, fetches: a.f.totalCalls()}
	_, _, run.kept = e.lookupArchiveScan(archiveScanKey(rel.files, rel.doc.Password()), len(rel.files))
	return run
}

func memberNames(ms []core.ReleaseMember) []string {
	var out []string
	for _, m := range ms {
		out = append(out, fmt.Sprintf("%s:%d", m.Path, m.Size))
	}
	return out
}

type archiveScanReaderFunc func([]byte, int64) (int, error)

func (f archiveScanReaderFunc) ReadAt(p []byte, off int64) (int, error) {
	return f(p, off)
}

func TestListRARParallelSameMembersAndFetches(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	par := scanRAR(t, a, true, archiveListMaxBytes)
	if len(par.members) != 24 || !slices.Equal(ser.members, par.members) {
		t.Fatalf("members differ: serial %v, parallel %v", ser.members, par.members)
	}
	if par.fellBack || par.fetches != ser.fetches || par.left != ser.left {
		t.Fatalf("parallel scan fell back: %v, fetches serial/parallel %d/%d, budget left %d/%d",
			par.fellBack, ser.fetches, par.fetches, ser.left, par.left)
	}
	if !ser.kept || !par.kept {
		t.Fatalf("complete scan not kept: serial %v parallel %v", ser.kept, par.kept)
	}
}

// b: a volume that cannot be read ends the prefix there, as in the serial scan.
func TestListRARParallelFailedVolumeKeepsPrefix(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	if a.vols < 6 {
		t.Fatalf("fixture has %d volumes", a.vols)
	}
	doc, err := nzb.Parse(a.raw)
	if err != nil {
		t.Fatal(err)
	}
	vol3 := newRelease(nil, "x", doc).files[3] // volume 4 of 7 (index 3)
	for n := 2; n <= vol3.numSlots(); n++ {
		a.f.setMissing(postID("album.part04.rar", n))
	}
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	par := scanRAR(t, a, true, archiveListMaxBytes)
	if len(ser.members) == 0 || len(ser.members) >= 24 {
		t.Fatalf("serial partial scan listed %d members, want some but not all", len(ser.members))
	}
	if !slices.Equal(memberNames(ser.members), memberNames(par.members)) {
		t.Fatalf("members differ:\nserial   %v\nparallel %v", memberNames(ser.members), memberNames(par.members))
	}
	if par.left != ser.left {
		t.Fatalf("remaining budget after volume failure: parallel %d, serial %d", par.left, ser.left)
	}
	// d: only a complete scan is kept.
	if ser.kept || par.kept {
		t.Fatalf("partial scan was kept: serial %v parallel %v", ser.kept, par.kept)
	}
}

// c: a shared header budget is charged in volume order, so at every budget the
// parallel scan lists exactly what the serial scan lists, on every run.
func TestListRARParallelBudgetMatchesSerial(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	full := scanRAR(t, a, false, archiveListMaxBytes)
	want := map[int64]int{1: 0, 200: 0, 600: 8, 1500: 20, 3000: 24}
	for _, budget := range []int64{1, 200, 600, 1000, 1500, 2000, 3000} {
		ser := scanRAR(t, a, false, budget)
		if n, ok := want[budget]; ok && len(ser.members) != n {
			t.Fatalf("budget %d: serial listed %d members, want %d", budget, len(ser.members), n)
		}
		if !slices.Equal(memberNames(ser.members), memberNames(full.members)[:len(ser.members)]) {
			t.Fatalf("budget %d: serial members are not a prefix of the full listing", budget)
		}
		for i := 0; i < 15; i++ {
			par := scanRAR(t, a, true, budget)
			if !slices.Equal(memberNames(par.members), memberNames(ser.members)) {
				t.Fatalf("budget %d run %d: parallel %d members, serial %d", budget, i, len(par.members), len(ser.members))
			}
			if par.left != ser.left {
				t.Fatalf("budget %d: remaining parallel %d, serial %d", budget, par.left, ser.left)
			}
			if par.kept != ser.kept {
				t.Fatalf("budget %d run %d: kept parallel %v serial %v", budget, i, par.kept, ser.kept)
			}
		}
	}
}

type archiveScanFetcher struct {
	*fakeFetcher
	before func(context.Context, string) error
	active atomic.Int64
	peak   atomic.Int64
}

func (f *archiveScanFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	active := f.active.Add(1)
	defer f.active.Add(-1)
	for peak := f.peak.Load(); active > peak && !f.peak.CompareAndSwap(peak, active); peak = f.peak.Load() {
	}
	if err := f.before(ctx, id); err != nil {
		return nil, core.ArticlePart{}, err
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

func TestListRARParallelBrokenVolumeStopsLaterVolumes(t *testing.T) {
	for _, closeEngine := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%v", closeEngine), func(t *testing.T) {
			a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
			started := make(chan struct{})
			stopped := make(chan struct{})
			f := &archiveScanFetcher{fakeFetcher: a.f, before: func(ctx context.Context, id string) error {
				switch {
				case id == postID("album.part03.rar", 1):
					close(started)
					<-ctx.Done()
					close(stopped)
					return ctx.Err()
				case strings.Contains(id, "album.part02.rar") && id != postID("album.part02.rar", 1):
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-started:
						if !closeEngine {
							return core.ErrArticleMissing
						}
					}
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}}
			e := newTestEngine(t, f, nil, Options{OpenParallel: 3})
			done := make(chan error, 1)
			go func() {
				_, err := e.ListArchiveMembers(context.Background(), a.raw)
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("listing returned before reaching the blocked volume: %v", err)
			}
			if !closeEngine {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				select {
				case <-stopped:
				default:
					t.Fatal("listing returned before canceling and joining the later volume")
				}
			}
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stopped:
			default:
				t.Fatal("engine closed before the provider read stopped")
			}
			if closeEngine {
				<-done
			}
		})
	}
}

func TestListArchiveMembersDefaultIsParallel(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	middleReads := make(chan string, 2)
	release := make(chan struct{})
	var first, second atomic.Bool
	f := &archiveScanFetcher{fakeFetcher: a.f, before: func(ctx context.Context, id string) error {
		switch {
		case strings.Contains(id, "album.part01.rar") && id != postID("album.part01.rar", 1) && !first.Swap(true):
		case strings.Contains(id, "album.part02.rar") && id != postID("album.part02.rar", 1) && !second.Swap(true):
		default:
			return nil
		}
		middleReads <- id
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	e := newTestEngine(t, f, nil, Options{OpenParallel: 3})
	type listing struct {
		members []core.ReleaseMember
		err     error
	}
	done := make(chan listing, 1)
	go func() {
		got, err := e.ListArchiveMembers(context.Background(), a.raw)
		done <- listing{members: got[0], err: err}
	}()
	for range 2 {
		select {
		case <-middleReads:
		case result := <-done:
			t.Fatalf("listing returned before the two volumes overlapped: %v", result.err)
		}
	}
	close(release)
	result := <-done
	if peak := f.peak.Load(); peak < 2 || peak > 3 {
		t.Fatalf("peak article reads = %d, want 2..3 (OpenParallel 3)", peak)
	}
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	if result.err != nil || len(result.members) != 24 || !slices.Equal(result.members, ser.members) {
		t.Fatalf("default listing %d members, serial %d: %v", len(result.members), len(ser.members), result.err)
	}
}

// g: when volumes read together would pass twice the budget, the parallel
// attempt is dropped and the serial scan runs once: the listing is serial's and
// the header bytes read stay within three times the budget.
func TestListRARParallelCeilingFallsBackToSerial(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	fell := 0
	for _, budget := range []int64{200, 600, 1000, 1500, 3000} {
		ser := scanRAR(t, a, false, budget)
		for i := 0; i < 10; i++ {
			par := scanRAR(t, a, true, budget)
			if !slices.Equal(memberNames(par.members), memberNames(ser.members)) {
				t.Fatalf("budget %d run %d: parallel %d members, serial %d (fell back %v)", budget, i, len(par.members), len(ser.members), par.fellBack)
			}
			if par.read > 3*budget {
				t.Fatalf("budget %d run %d: %d header bytes read, want at most %d", budget, i, par.read, 3*budget)
			}
			if par.fellBack {
				fell++
			}
		}
	}
	if fell == 0 {
		t.Fatal("no run hit the ceiling: the fallback is untested")
	}
	t.Logf("fallback taken in %d of 50 runs", fell)
}
