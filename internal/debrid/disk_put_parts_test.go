package debrid

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

// partsCache is a memCache that also takes PutParts and counts the
// segments that arrived that way. check, when set, sees each call's two
// parts; fail makes every PutParts fail without storing anything.
type partsCache struct {
	*memCache
	parts atomic.Int64
	check func(seg int, head, payload []byte)
	fail  bool
}

func (c *partsCache) PutParts(id string, seg int, head, payload []byte) error {
	c.parts.Add(1)
	if c.check != nil {
		c.check(seg, head, payload)
	}
	if c.fail {
		return errors.New("disk full")
	}
	return c.memCache.Put(id, seg, append(append([]byte(nil), head...), payload...))
}

// Blocks go to a PutParts cache as tag and block, and a later engine reads
// them back from that cache without asking the CDN again.
func TestDiskPutUsesPutParts(t *testing.T) {
	h := newHarness(t, 1<<20, "realdebrid")
	h.cacheEverywhere(testHash)
	cache := &partsCache{memCache: newMemCache()}
	// The tag and the block arrive as two parts: the eight-byte tag, then
	// the block as the CDN sent it, not a record joined beforehand.
	var badParts atomic.Int64
	cache.check = func(seg int, head, payload []byte) {
		off := seg * testBlock
		if len(head) != 8 || off+len(payload) > len(h.media.data) || !bytes.Equal(payload, h.media.data[off:off+len(payload)]) || len(payload) != testBlock {
			badParts.Add(1)
		}
	}
	rel := torrentRelease("rel-parts")
	pl, err := h.svc.Acquire(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	blocks := int64(len(h.media.data) / testBlock)
	read := func() []byte {
		eng := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: cache, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
		defer eng.Close()
		src, err := eng.Open(context.Background(), rel.ID, pl)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		got := readAll(t, src)
		// Foreground reads can return before their cache writes finish.
		runs, _ := src.(*httpSource).raCtx.Value(seekRunsKey{}).(*seekRuns)
		runs.wait()
		return got
	}
	if got := read(); !bytes.Equal(got, h.media.data) {
		t.Fatal("first read differs from the media")
	}
	if n := badParts.Load(); n != 0 {
		t.Fatalf("%d PutParts calls did not get the tag and the block as two parts", n)
	}
	if n := cache.parts.Load(); n != blocks || cache.puts.Load() != n {
		t.Fatalf("PutParts stored %d of %d blocks (Put calls %d)", n, blocks, cache.puts.Load())
	}
	cache.mu.Lock()
	for key, seg := range cache.segs {
		if len(seg) != 8+testBlock {
			t.Fatalf("segment %s holds %d bytes, want tag and block", key, len(seg))
		}
	}
	cache.mu.Unlock()
	before := h.media.requests.Load()
	if got := read(); !bytes.Equal(got, h.media.data) {
		t.Fatal("second read differs from the media")
	}
	if after := h.media.requests.Load(); after != before {
		t.Fatalf("second engine asked the CDN %d times, want the disk cache only", after-before)
	}
}

type diskPutGoldenCase struct {
	label string
	tag   [8]byte
	idx   int64
	data  []byte
}

// diskPutGoldenCases are the debrid blocks whose cache files the code before
// PutParts wrote into testdata/disk_put_files.golden: three file tags, block
// indexes 0, 7 and 1<<20, and block lengths of 1 byte, a short last block,
// a 64 KiB block and a full and a short 512 KiB block.
func diskPutGoldenCases() []diskPutGoldenCase {
	tags := []struct {
		label string
		tag   [8]byte
	}{
		{"tag0", [8]byte{}},
		{"tag1", [8]byte{1, 2, 3, 4, 5, 6, 7, 8}},
		{"tagff", [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
	}
	var out []diskPutGoldenCase
	for _, tg := range tags {
		for _, idx := range []int64{0, 7, 1 << 20} {
			for _, size := range []int{1, 1000, 64 << 10, 512<<10 - 1, 512 << 10} {
				data := make([]byte, size)
				for i := range data {
					data[i] = byte(i*131 + size + int(tg.tag[0]) + int(idx))
				}
				out = append(out, diskPutGoldenCase{
					label: fmt.Sprintf("%s/block%d/data%d", tg.label, idx, size),
					tag:   tg.tag, idx: idx, data: data,
				})
			}
		}
	}
	return out
}

type diskPutGolden struct {
	recordLen          int
	recordSum, fileSum string
}

func readDiskPutGolden(t *testing.T) map[string]diskPutGolden {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "disk_put_files.golden"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]diskPutGolden{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("bad golden line %q", line)
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil {
			t.Fatalf("bad golden line %q", line)
		}
		out[fields[0]] = diskPutGolden{n, fields[2], fields[3]}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// onlySegmentFile returns the contents of the one segment file under dir.
func onlySegmentFile(t *testing.T, dir string) []byte {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".seg") {
			found = append(found, p)
		}
		return err
	})
	if err != nil || len(found) != 1 {
		t.Fatalf("segment files %v (err %v)", found, err)
	}
	b, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// diskPutFile is the part of a remote file diskPut and diskGet use.
func diskPutFile(cache core.SegmentCache, tag [8]byte, idx int64, n int) *remoteFile {
	return &remoteFile{e: &Engine{cache: cache, block: defaultBlockSize}, id: "file-1", tag: tag,
		stored: map[int64]bool{}, size: idx*defaultBlockSize + int64(n), nblocks: idx + 1}
}

// diskPut must leave the files the code before PutParts wrote, in the local
// and the shared layout, and hand a cache without PutParts the same joined
// record as before.
func TestDiskPutMatchesStoredFormat(t *testing.T) {
	golden := readDiskPutGolden(t)
	cases := diskPutGoldenCases()
	if len(golden) != len(cases) {
		t.Fatalf("golden has %d cases, want %d", len(golden), len(cases))
	}
	for _, c := range cases {
		want, ok := golden[c.label]
		if !ok {
			t.Fatalf("%s: no golden entry", c.label)
		}
		// A plain cache receives the joined record.
		plain := newMemCache()
		diskPutFile(plain, c.tag, c.idx, len(c.data)).diskPut(c.idx, c.data)
		rec, _ := plain.Get("file-1", int(c.idx))
		if len(rec) != want.recordLen || sha256Hex(rec) != want.recordSum {
			t.Fatalf("%s: plain cache record differs", c.label)
		}

		dir := t.TempDir()
		local, err := segcache.Open(dir, 1<<30, nil)
		if err != nil {
			t.Fatal(err)
		}
		f := diskPutFile(local, c.tag, c.idx, len(c.data))
		f.diskPut(c.idx, c.data)
		if !f.stored[c.idx] {
			t.Fatalf("%s: block not marked stored", c.label)
		}
		if got := local.ReleaseBytes("file-1"); got != int64(want.recordLen) {
			t.Fatalf("%s: local release bytes %d, want %d", c.label, got, want.recordLen)
		}
		if got, ok := f.diskGet(t.Context(), c.idx); !ok || !bytes.Equal(got, c.data) {
			t.Fatalf("%s: local read-back differs (found=%v)", c.label, ok)
		}
		if !f.diskHas(t.Context(), c.idx) {
			t.Fatalf("%s: local Peek does not see the block", c.label)
		}
		local.Close()
		if sha256Hex(onlySegmentFile(t, dir)) != want.fileSum {
			t.Fatalf("%s: local file differs", c.label)
		}

		db, err := store.OpenMemory(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		dir = t.TempDir()
		a, err := segcache.OpenShared(dir, 1<<30, db, "node-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := segcache.OpenShared(dir, 1<<30, db, "node-b", nil)
		if err != nil {
			t.Fatal(err)
		}
		diskPutFile(a, c.tag, c.idx, len(c.data)).diskPut(c.idx, c.data)
		if got, ok := diskPutFile(b, c.tag, c.idx, len(c.data)).diskGet(t.Context(), c.idx); !ok || !bytes.Equal(got, c.data) {
			t.Fatalf("%s: other node reads a different block (found=%v)", c.label, ok)
		}
		if got := b.ReleaseBytes("file-1"); got != int64(want.recordLen) {
			t.Fatalf("%s: shared release bytes %d, want %d", c.label, got, want.recordLen)
		}
		a.Close()
		b.Close()
		db.Close()
		if sha256Hex(onlySegmentFile(t, dir)) != want.fileSum {
			t.Fatalf("%s: shared file differs", c.label)
		}
	}
}

// A block whose PutParts fails is not marked stored, and playback goes on
// from the network.
func TestDiskPutPartsErrorLeavesBlockUnstored(t *testing.T) {
	h := newHarness(t, 1<<20, "realdebrid")
	h.cacheEverywhere(testHash)
	cache := &partsCache{memCache: newMemCache(), fail: true}
	rel := torrentRelease("rel-parts-fail")
	pl, err := h.svc.Acquire(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	blocks := int64(len(h.media.data) / testBlock)
	eng := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: cache, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
	defer eng.Close()
	src, err := eng.Open(context.Background(), rel.ID, pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if got := readAll(t, src); !bytes.Equal(got, h.media.data) {
		t.Fatal("read differs from the media")
	}
	s := src.(*httpSource)
	runs, _ := s.raCtx.Value(seekRunsKey{}).(*seekRuns)
	runs.wait()
	if got := cache.parts.Load(); got != blocks {
		t.Fatalf("PutParts attempted %d writes, want %d", got, blocks)
	}
	f := s.f
	f.bmu.Lock()
	stored := len(f.stored)
	f.bmu.Unlock()
	if stored != 0 || cache.puts.Load() != 0 {
		t.Fatalf("%d blocks marked stored and %d stored after failed PutParts calls", stored, cache.puts.Load())
	}
}
