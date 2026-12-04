package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestPlaybackAlternatesFindsLibrarySourceWithinProfile(t *testing.T) {
	idx := &fakeIndexer{}
	library := &replayVault{entries: []vault.Entry{
		{Key: "lower", Kind: vault.KindUsenet, Name: "The.Signal.1999.720p.WEB-DL.H264-GRP", Size: 4000 << 20, Health: vault.HealthOK},
		{Key: "hd", Kind: vault.KindUsenet, Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8000 << 20, Health: vault.HealthOK},
		{Key: "dead", Kind: vault.KindUsenet, Name: "The.Signal.1999.1080p.BluRay.H264-GRP", Size: 9000 << 20, Health: vault.HealthDead},
	}}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{Vault: library})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	profile := core.QualityProfile{MaxHeight: 1080, MinHeight: 1080, Language: "any", FallbackBelowMin: true}
	primary := &core.Resolution{Release: rel("uhd", "The.Signal.1999.2160p.BluRay.REMUX.HEVC-GRP", 45000)}
	alts := svc.PlaybackAlternates(context.Background(), req, profile, primary)
	if len(alts) != 1 || alts[0].ID != "vault-hd" {
		t.Fatalf("alternates %+v, want only vault-hd", alts)
	}
	if idx.searches.Load() != 0 {
		t.Fatal("alternate lookup performed a live search")
	}
}
