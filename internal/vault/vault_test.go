package vault

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
)

const fixture = `<nzb><file subject="Movie.2020.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment><segment bytes="510" number="2">bb@b</segment><segment bytes="510" number="2">fill@c</segment></segments></file></nzb>`

func TestQuotaEvictsNeverReplayedNZBBeforeReplayedTorrent(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	lib, err := Open(ctx, Options{
		Dir: t.TempDir(), DB: db,
		PinnedReleases: func(context.Context, *sql.Tx) ([]core.Release, error) {
			return []core.Release{{ID: "pinned"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	put := func(req PutRequest) Key {
		t.Helper()
		k, err := lib.Put(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	torrent := put(PutRequest{Torrent: &Torrent{InfoHash: "0123456789abcdef0123456789abcdef01234567"}})
	if err := lib.Touch(ctx, torrent, true); err != nil {
		t.Fatal(err)
	}
	pinned := put(PutRequest{
		NZB:     []byte(strings.Replace(fixture, "aa@a", "pinned@a", 1)),
		Release: core.Release{ID: "pinned", IndexerID: "indexer"},
	})
	unplayed := put(PutRequest{
		NZB: []byte(fixture), Release: core.Release{ID: "unplayed", IndexerID: "indexer"},
	})
	var limit int64
	if err := db.QueryRowContext(ctx, `SELECT sum(len) FROM vault_releases WHERE key IN (?,?)`, torrent, pinned).Scan(&limit); err != nil {
		t.Fatal(err)
	}
	implementation := lib.(*library)
	implementation.SetCapBytes(limit)
	if err := implementation.write(ctx, func(tx *sql.Tx) error { return implementation.evict(ctx, tx) }); err != nil {
		t.Fatal(err)
	}

	if _, err := lib.Get(ctx, unplayed); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unplayed NZB: got %v, want ErrNotFound", err)
	}
	if key, found, err := lib.ByAlias(ctx, "indexer", "unplayed"); err != nil || found || key != "" {
		t.Fatalf("evicted alias still resolves: key=%q found=%v err=%v", key, found, err)
	}
	for _, k := range []Key{torrent, pinned} {
		if _, err := lib.Get(ctx, k); err != nil {
			t.Fatalf("retained release %s: %v", k, err)
		}
	}
	if stats, err := lib.Stats(ctx); err != nil || stats.Bytes != limit || stats.Releases != 2 {
		t.Fatalf("stats after eviction: %+v, %v", stats, err)
	}
}

func TestQuotaDoesNotEvictJustStoredOrLayoutUpdatedRecord(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	lib, err := Open(ctx, Options{Dir: t.TempDir(), DB: db, CapBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	k1, err := lib.Put(ctx, PutRequest{
		NZB:     []byte(fixture),
		Release: core.Release{ID: "first", IndexerID: "indexer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Entry(ctx, k1); err != nil {
		t.Fatalf("Put self-evicted just-stored record: %v", err)
	}
	if _, err := lib.Get(ctx, k1); err != nil {
		t.Fatalf("Get just-stored record: %v", err)
	}
	if err := lib.SetLayout(ctx, k1, Layout{
		Members:       []Member{{Name: "Movie.2020.mkv", Size: 1022}},
		FirstArticles: map[int][]byte{0: []byte("header-bytes")},
	}); err != nil {
		t.Fatalf("SetLayout: %v", err)
	}
	rec, err := lib.Get(ctx, k1)
	if err != nil {
		t.Fatalf("SetLayout self-evicted record: %v", err)
	}
	if rec.Layout == nil || len(rec.Layout.Members) != 1 {
		t.Fatalf("layout lost after SetLayout: %+v", rec.Layout)
	}

	k2, err := lib.Put(ctx, PutRequest{
		NZB:     []byte(strings.Replace(fixture, "aa@a", "second@a", 1)),
		Release: core.Release{ID: "second", IndexerID: "indexer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Get(ctx, k1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("older idle record should be evicted by second Put: got %v, want ErrNotFound", err)
	}
	if _, err := lib.Get(ctx, k2); err != nil {
		t.Fatalf("second Put self-evicted its own record: %v", err)
	}
}

func TestQuotaRespectsInFlightHold(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	lib, err := Open(ctx, Options{Dir: t.TempDir(), DB: db, CapBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	k1, err := lib.Put(ctx, PutRequest{
		NZB:     []byte(fixture),
		Release: core.Release{ID: "in-flight-rel", IndexerID: "indexer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	release := Hold(lib, "in-flight-rel")
	k2, err := lib.Put(ctx, PutRequest{
		NZB:     []byte(strings.Replace(fixture, "aa@a", "other@a", 1)),
		Release: core.Release{ID: "other-rel", IndexerID: "indexer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Get(ctx, k1); err != nil {
		t.Fatalf("held in-flight NZB was evicted: %v", err)
	}
	if _, err := lib.Get(ctx, k2); err != nil {
		t.Fatalf("newly stored NZB was evicted: %v", err)
	}
	release()
	release() // idempotent

	k3, err := lib.Put(ctx, PutRequest{
		NZB:     []byte(strings.Replace(fixture, "aa@a", "third@a", 1)),
		Release: core.Release{ID: "third-rel", IndexerID: "indexer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Get(ctx, k1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("released NZB should now be evicted: got %v, want ErrNotFound", err)
	}
	if _, err := lib.Get(ctx, k3); err != nil {
		t.Fatalf("third Put self-evicted: %v", err)
	}
}

func TestQuotaResurrectedRecordRefreshesLastUsed(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Unix(1_700_000_000, 0)
	lib, err := Open(ctx, Options{
		Dir: t.TempDir(), DB: db, CapBytes: 1,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	k1, err := lib.Put(ctx, PutRequest{NZB: []byte(fixture), Release: core.Release{ID: "r1", IndexerID: "idx"}})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if _, err := lib.Put(ctx, PutRequest{
		NZB:     []byte(strings.Replace(fixture, "aa@a", "r2@a", 1)),
		Release: core.Release{ID: "r2", IndexerID: "idx"},
	}); err != nil {
		t.Fatal(err)
	}
	// k1 was evicted; re-putting it later must refresh last_used so it is not
	// treated as older than records added after its original timestamp.
	now = now.Add(2 * time.Hour)
	if _, err := lib.Put(ctx, PutRequest{NZB: []byte(fixture), Release: core.Release{ID: "r1", IndexerID: "idx"}}); err != nil {
		t.Fatal(err)
	}
	var lastUsed int64
	if err := db.QueryRowContext(ctx, `SELECT last_used FROM vault_releases WHERE key=?`, k1).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if lastUsed != now.Unix() {
		t.Fatalf("resurrected record last_used=%d, want %d", lastUsed, now.Unix())
	}
}

func TestPackRecovery(t *testing.T) {
	ctx := context.Background()
	o := Options{Dir: t.TempDir(), DB: store.OpenTest(t)}
	s, e := Open(ctx, o)
	if e != nil {
		t.Fatal(e)
	}
	p := PutRequest{NZB: []byte(fixture), Release: core.Release{ID: "first", IndexerID: "a"}}
	k, e := s.Put(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	before, e := s.Stats(ctx)
	if e != nil {
		t.Fatal(e)
	}
	p.Release.IndexerID = "b"
	again, e := s.Put(ctx, p)
	if e != nil || again != k {
		t.Fatal("dedupe", e)
	}
	after, e := s.Stats(ctx)
	if e != nil || before.Bytes != after.Bytes {
		t.Fatal("duplicate payload", e)
	}
	l, e := s.(*library).loc(ctx, o.DB, k)
	if e != nil {
		t.Fatal(e)
	}
	f, e := os.OpenFile(filepath.Join(o.Dir, "packs", l.pack), os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.Write([]byte("EV01\x03"))
	if e != nil {
		t.Fatal(e)
	}
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(ctx, o)
	if e != nil {
		t.Fatal(e)
	}
	alias, ok, e := s.ByAlias(ctx, "b", "first")
	if !ok || alias != k || e != nil {
		t.Fatal("alias", e)
	}
	r, e := s.Get(ctx, k)
	if e != nil {
		t.Fatal(e)
	}
	want, _ := nzb.Parse(p.NZB)
	if !reflect.DeepEqual(want, r.NZB) {
		t.Fatalf("round trip changed document: %#v vs %#v", want, r.NZB)
	}
	if _, e = nzb.Parse(r.XML); e != nil {
		t.Fatal(e)
	}
}

func TestDecodeRefreshesStaleSubjectDerivedName(t *testing.T) {
	raw := []byte(`<nzb><file subject="Some Show Episode Title 4k.mp4 (1/2)" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`)
	doc, err := nzb.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy vault record written before NameFromSubject preserved
	// spaces in unquoted filenames (no SubjectName persisted, stale Name).
	doc.Files[0].Name = "4k.mp4"
	doc.Files[0].SubjectName = ""
	encoded, err := Encode(&Record{Key: "k", Kind: KindUsenet, NZB: doc})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	got := decoded.NZB.Files[0]
	if got.Name != "Some Show Episode Title 4k.mp4" || got.SubjectName != "Some Show Episode Title 4k.mp4" {
		t.Fatalf("decoded file = name=%q subjectName=%q", got.Name, got.SubjectName)
	}
	xmlOut, ok := decoded.NZB.Subset(func(*nzb.File) bool { return true })
	if !ok {
		t.Fatal("Subset failed")
	}
	reparsed, err := nzb.Parse(xmlOut)
	if err != nil {
		t.Fatal(err)
	}
	if reparsed.Files[0].Name != "Some Show Episode Title 4k.mp4" {
		t.Fatalf("re-encoded XML name = %q, want %q", reparsed.Files[0].Name, "Some Show Episode Title 4k.mp4")
	}
}
func TestDecodeRepairsNamesFromSubjectsWithLoneClosingQuote(t *testing.T) {
	const fullName = "Opening Scene [Extended Cut].mp4"
	const staleName = "Cut].mp4"
	const learnedName = "learned.mp4"
	raw := []byte(`<nzb><file subject="` + fullName + `&quot; - yEnc (1/2)" poster="A"><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`)
	for _, name := range []string{staleName, learnedName} {
		t.Run(name, func(t *testing.T) {
			doc, err := nzb.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			file := doc.Files[0]
			file.Name, file.SubjectName = name, staleName
			file.Info, file.Obfuscated = nzb.Classify(name), false
			encoded, err := Encode(&Record{Key: "k", Kind: KindUsenet, NZB: doc})
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := Decode(encoded)
			if err != nil {
				t.Fatal(err)
			}
			wantName := name
			if name == staleName {
				wantName = fullName
			}
			got := decoded.NZB.Files[0]
			if got.Name != wantName || got.SubjectName != fullName || got.StableName() != fullName ||
				got.Info != nzb.Classify(wantName) || got.Obfuscated {
				t.Fatalf("decoded file = %+v, want name %q and subject name %q", got, wantName, fullName)
			}
			xmlOut, ok := decoded.NZB.Subset(func(*nzb.File) bool { return true })
			if !ok {
				t.Fatal("Subset failed")
			}
			reparsed, err := nzb.Parse(xmlOut)
			if err != nil {
				t.Fatal(err)
			}
			if got := reparsed.Files[0]; got.Name != wantName || got.StableName() != fullName {
				t.Fatalf("reparsed file = %+v, want name %q and stable name %q", got, wantName, fullName)
			}
		})
	}
}

func FuzzDecode(f *testing.F) {
	d, _ := nzb.Parse([]byte(fixture))
	b, e := Encode(&Record{Kind: KindUsenet, NZB: d})
	if e != nil {
		f.Fatal(e)
	}
	f.Add(b)
	dec, e := decoder()
	if e != nil {
		f.Fatal(e)
	}
	raw, e := dec.DecodeAll(b, nil)
	if e != nil {
		f.Fatal(e)
	}
	f.Add(raw)
	f.Fuzz(func(t *testing.T, b []byte) { _, _ = Decode(b); _, _ = decodeRaw(b) })
}

func TestEmptyPasswordTagsAllowLaterPassword(t *testing.T) {
	ctx := context.Background()
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, first := range []string{"", "<meta type=\"password\"></meta>"} {
		s, err := Open(ctx, Options{Dir: t.TempDir(), DB: store.OpenTest(t), Sealer: sealer})
		if err != nil {
			t.Fatal(err)
		}
		var key Key
		for _, tags := range []string{first, "<meta type=\"pass\"></meta>", "<meta type=\"password\"></meta><meta type=\"password\">real</meta>", "<meta type=\"pwd\">replacement</meta>"} {
			doc := strings.Replace(fixture, "<nzb>", "<nzb><head>"+tags+"</head>", 1)
			key, err = s.Put(ctx, PutRequest{NZB: []byte(doc)})
			if err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.Get(ctx, key)
		if err != nil || got.NZB.Password() != "real" {
			t.Fatalf("vault did not retain the first non-empty password (Get error: %v)", err)
		}
	}
}

func TestMergePasswordReplacesLegacySealedEmptyTag(t *testing.T) {
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := nzb.Parse([]byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	key := ContentKey(doc)
	label := "vault/" + string(key) + "/pass"
	empty, err := sealer.Seal(label, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc.Meta["pass"] = []string{empty}
	payload, err := Encode(&Record{Key: key, Name: "Test", Kind: KindUsenet, NZB: doc})
	if err != nil {
		t.Fatal(err)
	}
	real, err := sealer.Seal(label, []byte("real"))
	if err != nil {
		t.Fatal(err)
	}
	v := &library{Options: Options{Sealer: sealer}}
	merged, ok := v.mergePasswords(payload, map[string][]string{"pass": {real}})
	if !ok {
		t.Fatal("sealed empty password blocked merge")
	}
	if err := v.passwords(merged, false); err != nil || merged.NZB.Password() != "real" {
		t.Fatalf("merged password did not open (error: %v)", err)
	}
}
