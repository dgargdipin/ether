package resolver

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Kept unplayable NZBs of a title (better-named than the library copy)
// change nothing Play decides: the library replay, the live search count and
// the vault check of the rejected keys are the same as without them.
func TestKeptUnplayableNZBsDoNotChangeLibraryPlay(t *testing.T) {
	const (
		good       = `<nzb><file subject="The.Signal.1999.1080p.WEB-DL.H264-GRP.mkv"><groups><group>g</group></groups><segments><segment bytes="500" number="1">g1@x</segment><segment bytes="500" number="2">g2@x</segment></segments></file></nzb>`
		sparse     = `<nzb><file subject="The.Signal.1999.1080p.BluRay.x264-GRP.mkv"><groups><group>g</group></groups><segments><segment bytes="500" number="1">s1@x</segment><segment bytes="500" number="90">s90@x</segment></segments></file></nzb>`
		executable = `<nzb><file subject="The.Signal.1999.1080p.BluRay.x264-OTHER.exe"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e1@x</segment><segment bytes="500" number="2">e2@x</segment></segments></file></nzb>`
	)
	sparseDoc, err := nzb.ParseKeepingSparse([]byte(sparse))
	if err != nil {
		t.Fatal(err)
	}
	execDoc, err := nzb.Parse([]byte(executable))
	if err != nil {
		t.Fatal(err)
	}
	rejectedKeys := []vault.Key{vault.RejectedKeyPrefix + vault.RejectSparse + ":" + vault.ContentKey(sparseDoc), vault.RejectedKeyPrefix + vault.RejectExecutable + ":" + vault.ContentKey(execDoc)}

	type outcome struct {
		release  string
		searches int64
		checks   [2]string
		kept     []bool
	}
	run := func(keep bool) outcome {
		ctx := context.Background()
		db := store.OpenTest(t)
		lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
		if err != nil {
			t.Fatal(err)
		}
		ids := core.IDs{TMDB: 603, IMDB: "tt0133093"}
		put := func(id, name, body string, keepRejected bool) (vault.Key, error) {
			return lib.Put(ctx, vault.PutRequest{
				Release: core.Release{IndexerID: "ix", ID: id, Name: name, TitleIDs: ids, Size: 8000 << 20},
				Source:  "ix", NZB: []byte(body), KeepRejected: keepRejected,
			})
		}
		key, err := put("good", "The.Signal.1999.1080p.WEB-DL.H264-GRP", good, false)
		if err != nil {
			t.Fatal(err)
		}
		_, sparseErr := put("sparse", "The.Signal.1999.1080p.BluRay.x264-GRP", sparse, keep)
		_, execErr := put("exe", "The.Signal.1999.1080p.BluRay.x264-OTHER", executable, keep)
		if sparseErr == nil || execErr == nil {
			t.Fatalf("unplayable puts succeeded: %v %v", sparseErr, execErr)
		}
		req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
		p := core.QualityProfile{Name: "Library", MaxHeight: 1080, Language: "any"}
		idx := &fakeIndexer{releases: []core.Release{rel("live", "The.Signal.1999.1080p.BluRay.x264.Proper-GRP", 8100)}}
		verifier := &toggleVerifier{}
		verifier.healthy.Store(true)
		s := New(idx, fakeHealth{}, nil, testCfg(), Options{Vault: lib, Verifier: verifier})
		if err := lib.MarkHealth(ctx, key, vault.HealthOK); err != nil {
			t.Fatal(err)
		}
		if err := lib.(vault.Chooser).MarkChosen(ctx, key, ProfileFingerprint(p, wantedAudio(p, req.User, s.catalogLanguage()))); err != nil {
			t.Fatal(err)
		}
		res, err := s.resolve(ctx, req, p, config.Quality{}, profileDecision{})
		if err != nil {
			t.Fatal(err)
		}
		var o outcome
		o.release, o.searches = res.Release.ID, idx.searches.Load()
		for i, k := range rejectedKeys {
			err := s.verifyVault(ctx, k)
			o.checks[i] = "ok"
			if err != nil {
				o.checks[i] = err.Error()
				if errors.Is(err, vault.ErrNotFound) {
					o.checks[i] += " [not found]"
				}
			}
		}
		if o.kept, err = lib.(vault.Membership).Kept(ctx, []core.Release{
			{IndexerID: "ix", ID: "sparse"}, {IndexerID: "ix", ID: "exe"}, {IndexerID: vault.IndexerID, GUID: "vault:" + string(rejectedKeys[0])},
		}); err != nil {
			t.Fatal(err)
		}
		return o
	}
	plain, kept := run(false), run(true)
	if plain.release != "good" || plain.searches != 0 {
		t.Fatalf("the library copy did not replay: %+v", plain)
	}
	if kept.release != plain.release || kept.searches != plain.searches || kept.checks != plain.checks || len(kept.kept) != len(plain.kept) {
		t.Fatalf("kept rejected NZBs changed Play:\n kept: %+v\nplain: %+v", kept, plain)
	}
	for i := range kept.kept {
		if kept.kept[i] != plain.kept[i] {
			t.Fatalf("membership differs at %d:\n kept: %+v\nplain: %+v", i, kept, plain)
		}
	}
}
