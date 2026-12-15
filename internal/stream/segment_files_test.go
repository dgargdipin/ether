package stream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

type segmentGoldenCase struct {
	label string
	seg   *segData
}

// segmentGoldenCases are the records whose cache files the code before
// PutParts wrote into testdata/segment_files.golden: every flag combination
// (the repaired bit selects the ETS5 record), names of 0, 20, 1024 and 1500
// bytes (cut to 1024) and empty, one-byte and article-sized data.
func segmentGoldenCases() []segmentGoldenCase {
	names := []struct{ label, name string }{
		{"noname", ""},
		{"name20", "Some.Show.S01E01.mkv"},
		{"name1024", strings.Repeat("abcdefghijklmnopqrstuvwxyz012345", 32)},
		{"name1500", strings.Repeat("0123456789", 150)},
	}
	var out []segmentGoldenCase
	for flags := 0; flags < 8; flags++ {
		for _, n := range names {
			for _, size := range []int{0, 1, 100000} {
				data := make([]byte, size)
				for i := range data {
					data[i] = byte(i*131 + size + flags)
				}
				out = append(out, segmentGoldenCase{
					label: fmt.Sprintf("flags%d/%s/data%d", flags, n.label, size),
					seg: &segData{
						data:          data,
						begin:         int64(flags)<<33 + int64(size)*7,
						fileSize:      1<<40 + int64(size),
						total:         4000 + flags,
						name:          n.name,
						rangeExact:    flags&1 != 0,
						repairedSpan:  flags&2 != 0,
						untrustedMeta: flags&4 != 0,
					},
				})
			}
		}
	}
	return out
}

type segmentGolden struct {
	recordLen          int
	recordSum, fileSum string
}

func readSegmentGolden(t *testing.T) map[string]segmentGolden {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "segment_files.golden"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]segmentGolden{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		n, err := strconv.Atoi(fields[1])
		if len(fields) != 4 || err != nil {
			t.Fatalf("bad golden line %q", line)
		}
		out[fields[0]] = segmentGolden{n, fields[2], fields[3]}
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

// The engine's cache writes must leave the files the code before PutParts
// wrote, in the local and the shared layout, and hand a cache without
// PutParts the same joined record as before.
func TestPutSegmentMatchesStoredFormat(t *testing.T) {
	golden := readSegmentGolden(t)
	cases := segmentGoldenCases()
	if len(golden) != len(cases) {
		t.Fatalf("golden has %d cases, want %d", len(golden), len(cases))
	}
	for _, c := range cases {
		want, ok := golden[c.label]
		if !ok {
			t.Fatalf("%s: no golden entry", c.label)
		}
		// A plain cache receives the joined record.
		plain := &memSegmentCache{}
		if err := (&Engine{cache: plain}).putSegment("release", 7, c.seg); err != nil {
			t.Fatal(err)
		}
		rec, _ := plain.Get("release", 7)
		if len(rec) != want.recordLen || sha256Hex(rec) != want.recordSum {
			t.Fatalf("%s: plain cache record differs", c.label)
		}

		dir := t.TempDir()
		local, err := segcache.Open(dir, 1<<30, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&Engine{cache: local}).putSegment("release", 7, c.seg); err != nil {
			t.Fatal(err)
		}
		if got := local.ReleaseBytes("release"); got != int64(want.recordLen) {
			t.Fatalf("%s: local release bytes %d, want %d", c.label, got, want.recordLen)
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
		if err := (&Engine{cache: a}).putSegment("release", 7, c.seg); err != nil {
			t.Fatal(err)
		}
		if got, ok := b.Get("release", 7); !ok || len(got) != want.recordLen || sha256Hex(got) != want.recordSum {
			t.Fatalf("%s: other node reads a different record (found=%v)", c.label, ok)
		}
		if got := b.ReleaseBytes("release"); got != int64(want.recordLen) {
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

// One record spelled out: the file header, then the ETS4 header and name,
// then the data.
func TestPutSegmentFileBytes(t *testing.T) {
	want := []byte("ESG1" +
		"\xbb\x29\xd2\x0f" + // CRC-32C (Castagnoli) of the 30-byte record
		"\x1e\x00\x00\x00\x00\x00\x00\x00" + // record length
		"ETS4" +
		"\x01\x00\x00\x00\x00\x00\x00\x00" + // begin
		"\x02\x00\x00\x00\x00\x00\x00\x00" + // file size
		"\x03\x00\x00\x00" + // parts
		"\x01\x00" + // name length
		"\x01" + // flags: range exact
		"a" + "xy")
	dir := t.TempDir()
	c, err := segcache.Open(dir, 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &segData{data: []byte("xy"), begin: 1, fileSize: 2, total: 3, name: "a", rangeExact: true}
	if err := (&Engine{cache: c}).putSegment("release", 0, s); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if got := onlySegmentFile(t, dir); !bytes.Equal(got, want) {
		t.Fatalf("file\n%x\nwant\n%x", got, want)
	}
}
