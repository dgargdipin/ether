package homepublish

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type sampleDocument struct {
	Title string
}

func TestPublicationDecodeMissCanBeOverwritten(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Unix(1234, 567)
	for _, tc := range []struct {
		name, document string
	}{
		{"previous version", `{"version":999,"payload":{"Title":"old"}}`},
		{"pre-envelope data", `"Z29i"`},
		{"bad payload", `{"version":1,"payload":{"Title":19}}`},
		{"broken compression", "gzip:invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, err := Publish(ctx, db, "sample", tc.name, now, sampleDocument{Title: "first"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE home_published SET document=? WHERE kind=? AND scope=?",
				tc.document, "sample", tc.name); err != nil {
				t.Fatal(err)
			}
			value := sampleDocument{Title: "unchanged"}
			stamp, err := Read(ctx, db, "sample", tc.name, 0, &value)
			if err != nil || !stamp.Invalid || stamp.Revision != 0 || value.Title != "unchanged" {
				t.Fatalf("invalid publication mutated the reader: stamp=%+v value=%+v err=%v", stamp, value, err)
			}
			next, err := Publish(ctx, db, "sample", tc.name, now, sampleDocument{Title: "recovered"})
			if err != nil || next <= rev {
				t.Fatalf("replace revision=%d after %d: %v", next, rev, err)
			}
			stamp, err = Read(ctx, db, "sample", tc.name, rev, &value)
			if err != nil || stamp.Invalid || stamp.Revision != next || !stamp.At.Equal(now) || value.Title != "recovered" {
				t.Fatalf("replacement stamp=%+v value=%+v err=%v", stamp, value, err)
			}
		})
	}
}

func TestViewerPurgeRemovesOnlyOwnedArtifactsAndInvalidatesHome(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Unix(1234, 0)
	value := sampleDocument{Title: "stored"}
	rev, err := PublishAll(ctx, db, now,
		Artifact{Kind: "recommendations", Scope: "7", Value: value, ViewerID: 7},
		Artifact{Kind: "taste", Scope: "7", Value: value, ViewerID: 7},
		Artifact{Kind: "recommendations", Scope: "8", Value: value, ViewerID: 8},
		Artifact{Kind: "recommendations", Scope: "-1", Value: value})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.PurgeViewer(ctx, tx, 7); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	current, err := Revision(ctx, db)
	if err != nil || current <= rev {
		t.Fatalf("purge revision=%d after %d: %v", current, rev, err)
	}
	for _, tc := range []struct {
		kind, scope string
		want        uint64
	}{{"recommendations", "7", 0}, {"taste", "7", 0}, {"recommendations", "8", rev}, {"recommendations", "-1", rev}} {
		var decoded sampleDocument
		stamp, err := Read(ctx, db, tc.kind, tc.scope, 0, &decoded)
		if err != nil || stamp.Invalid || stamp.Revision != tc.want {
			t.Fatalf("%s/%s: stamp=%+v, want revision=%d, err=%v", tc.kind, tc.scope, stamp, tc.want, err)
		}
	}
}

// The quick way past the envelope reads what the general one does.
func TestEnvelopeForms(t *testing.T) {
	for document, want := range map[string]string{
		`{"version":1,"payload":{"Title":"as written"}}`:        "as written",
		`{ "version": 1, "payload": {"Title":"spaced"} }`:       "spaced",
		`{"payload":{"Title":"other order"},"version":1}`:       "other order",
		`{"version":1,"payload":{"Title":"more"},"later":true}`: "",
		`{"version":1,"payload":{"Title":"cut"}`:                "",
		`{"version":1,"payload":null}`:                          "",
		`{"version":1,"payload":}`:                              "",
		`{"version":10,"payload":{"Title":"newer"}}`:            "",
	} {
		var got sampleDocument
		if ok := decode(document, &got); ok != (want != "") || got.Title != want {
			t.Errorf("%s: read %t, %q, want %q", document, ok, got.Title, want)
		}
	}
}
