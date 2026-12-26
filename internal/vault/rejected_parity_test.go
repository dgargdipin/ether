package vault

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
)

// Unplayable NZBs: every file too sparse to play, an executable payload, the
// executable's articles under other subjects, and an indexer error page.
const (
	sparseNZB     = `<nzb><file subject="Movie.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">s1@x</segment><segment bytes="500" number="90">s90@x</segment></segments></file></nzb>`
	executableNZB = `<nzb><file subject="Movie.2020.1080p.exe" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e1@x</segment><segment bytes="500" number="2">e2@x</segment></segments></file></nzb>`
	sameArticles  = `<nzb><file subject="Movie.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e1@x</segment><segment bytes="500" number="2">e2@x</segment></segments></file></nzb>`
	errorPage     = `<html><body>Invalid API key</body></html>`
	goodNZB       = `<nzb><file subject="Movie.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">g1@x</segment><segment bytes="500" number="2">g2@x</segment></segments></file></nzb>`
	otherGoodNZB  = `<nzb><file subject="Movie.2020.2160p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="900" number="1">h1@x</segment><segment bytes="900" number="2">h2@x</segment></segments></file></nzb>`
)

type parityStep struct {
	body, indexer, id string
	evictTo           string // instead of a put: cap the vault at this release's payload size
}

// What every reader answers. A vault that kept the unplayable NZBs must
// answer exactly like one that was never offered them (upstream's vault,
// where those puts fail and store nothing).
type parityView struct {
	PutErrs        []string
	Aliases, Names []string
	Kept           []bool
	KeysFor        map[string]Key
	Search, Speed  []Key
	Releases       int
	Bytes          int64
	Rows           map[Key]string // Get, Entry, ReadFrame, Holders per key stored in either vault
	Page           []Key
}

func TestKeptUnplayableNZBsAreInvisibleToEveryReader(t *testing.T) {
	cases := map[string][]parityStep{
		"sparse":                       {{body: sparseNZB, indexer: "ix", id: "s1"}},
		"executable":                   {{body: executableNZB, indexer: "ix", id: "e1"}},
		"replaced by a sparse file":    {{body: goodNZB, indexer: "ix", id: "g1"}, {body: sparseNZB, indexer: "ix", id: "g1"}},
		"sparse then fixed":            {{body: sparseNZB, indexer: "ix", id: "s1"}, {body: goodNZB, indexer: "ix", id: "s1"}},
		"executable then same posting": {{body: executableNZB, indexer: "ix", id: "e1"}, {body: sameArticles, indexer: "ix2", id: "o1"}},
		"same posting then executable": {{body: sameArticles, indexer: "ix2", id: "o1"}, {body: executableNZB, indexer: "ix", id: "e1"}},
		"error page":                   {{body: errorPage, indexer: "ix", id: "h1"}},
		"two indexers, one sparse post": {
			{body: sparseNZB, indexer: "ix", id: "s1"}, {body: sparseNZB, indexer: "ix2", id: "s2"},
		},
		"cap eviction": {
			{body: goodNZB, indexer: "ix", id: "g1"}, {body: sparseNZB, indexer: "ix", id: "s1"},
			{body: executableNZB, indexer: "ix", id: "e1"}, {body: otherGoodNZB, indexer: "ix", id: "g2"},
			{evictTo: "g2"},
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			kept := runParity(t, steps, true)
			plain := runParity(t, steps, false)
			if !reflect.DeepEqual(kept, plain) {
				t.Fatalf("readers differ when unplayable NZBs are kept\n kept: %+v\nplain: %+v", kept, plain)
			}
		})
	}
}

func runParity(t *testing.T, steps []parityStep, keep bool) parityView {
	t.Helper()
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Unix(1_800_000_000, 0)
	lib, err := Open(ctx, Options{Dir: t.TempDir(), DB: db, Now: func() time.Time { now = now.Add(time.Second); return now }})
	if err != nil {
		t.Fatal(err)
	}
	var view parityView
	var rels []core.Release
	for _, step := range steps {
		if step.evictTo != "" {
			key, _, err := lib.ByAlias(ctx, "ix", step.evictTo)
			if err != nil {
				t.Fatal(err)
			}
			var limit int64
			if err := db.QueryRowContext(ctx, `SELECT len FROM vault_releases WHERE key=?`, key).Scan(&limit); err != nil {
				t.Fatal(err)
			}
			impl := lib.(*library)
			impl.SetCapBytes(limit)
			if err := impl.write(ctx, func(tx *sql.Tx) error { return impl.evict(ctx, tx) }); err != nil {
				t.Fatal(err)
			}
			if err := lib.(ReplicaStore).Compact(ctx); err != nil {
				t.Fatal(err)
			}
			continue
		}
		rel := core.Release{IndexerID: step.indexer, ID: step.id, Name: "Movie.2020.1080p", Size: 1000, ContentID: nzb.ContentID([]byte(step.body))}
		rels = append(rels, rel)
		req := PutRequest{Release: rel, Source: step.indexer, NZB: []byte(step.body)}
		var err error
		if keep {
			_, err = putKeepingRejected(ctx, lib, req)
		} else {
			_, err = lib.Put(ctx, req)
		}
		view.PutErrs = append(view.PutErrs, describeErr(err))
	}
	for _, r := range rels {
		key, _, err := lib.ByAlias(ctx, r.IndexerID, r.ID)
		view.Aliases = append(view.Aliases, string(key)+" "+describeErr(err))
		key, found, err := lib.(NZBIdentityLookup).ByNZBName(ctx, r.Name, r.Size)
		view.Names = append(view.Names, string(key)+" "+describeErr(err)+" "+map[bool]string{true: "found"}[found])
	}
	if view.Kept, err = lib.(Membership).Kept(ctx, rels); err != nil {
		t.Fatal(err)
	}
	if view.KeysFor, err = lib.(AliasResolver).KeysFor(ctx, rels); err != nil {
		t.Fatal(err)
	}
	entries, err := lib.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2020})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		view.Search = append(view.Search, e.Key)
	}
	if view.Speed, err = lib.(ReplicaStore).SpeedSampleKeys(ctx); err != nil {
		t.Fatal(err)
	}
	stats, err := lib.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	view.Releases, view.Bytes = stats.Releases, stats.Bytes
	page, err := lib.(*library).ListPage(ctx, ListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range page.Entries {
		view.Page = append(view.Page, e.Key)
	}
	// Probe every key either vault could hold, playable or not.
	view.Rows = map[Key]string{}
	for _, r := range rels {
		if r.ContentID == "" {
			continue
		}
		for _, k := range []Key{Key(r.ContentID), Key("rejected:" + r.ContentID)} {
			_, getErr := lib.Get(ctx, k)
			_, entryErr := lib.Entry(ctx, k)
			_, frameErr := lib.(ReplicaStore).ReadFrame(ctx, k)
			holders, holdersErr := lib.(ReplicaStore).Holders(ctx, k)
			view.Rows[k] = describeErr(getErr) + "|" + describeErr(entryErr) + "|" + describeErr(frameErr) + "|" + describeErr(holdersErr) + "|" + string(rune('0'+len(holders)))
		}
	}
	return view
}

func describeErr(err error) string {
	if err == nil {
		return "ok"
	}
	s := err.Error()
	for _, target := range []error{ErrNotFound, ErrPayloadMissing, core.ErrNotMediaFile, nzb.ErrTooManyMissingPieces, nzb.ErrInvalid, sql.ErrNoRows} {
		if errors.Is(err, target) {
			s += " [" + target.Error() + "]"
		}
	}
	return s
}
