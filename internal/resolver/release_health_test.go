package resolver

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

func TestReleaseHealthSkipsBeforeGrabAndFallsBack(t *testing.T) {
	var fetches []string
	ranked := movieReleases()
	ranked[0].Poster = "a"
	ranked[1].Poster = "b"
	ix := &fakeIndexer{releases: ranked}
	high := ranked[0]
	preimage := strings.ToLower(high.Name) + "|" + high.PubDate.UTC().Format(time.DateOnly)
	digest := sha256.Sum256([]byte(preimage))
	blocked := "nd1:" + hex.EncodeToString(digest[:16])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Keys []string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		results := map[string]any{}
		for _, key := range payload.Keys {
			if key == blocked {
				results[key] = map[string]any{"status": "dead", "at": nil}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"complete": true, "results": results})
	}))
	defer server.Close()
	cfg := config.EffectiveReleaseHealth{ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true}, HubURL: server.URL}
	rh := releasehealth.New(func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
		return cfg, []config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
	}, server.Client(), nil)
	defer rh.Close()
	s := New(ix, fakeHealth{}, nil, testCfg(), Options{ReleaseHealth: rh})
	defer s.Close()
	probeFetch := func(_ context.Context, r core.Release) ([]byte, error) {
		fetches = append(fetches, r.ID)
		return []byte("nzb:" + r.ID), nil
	}
	if _, err := s.FetchPlaybackNZB(t.Context(), high, probeFetch); !errors.Is(err, releasehealth.ErrBlocked) || len(fetches) != 0 {
		t.Fatalf("blocked candidate reached the indexer: %v, %v", fetches, err)
	}
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
	if err != nil || res.Release.ID != "hd" {
		t.Fatalf("expected alternate after hub rejection, got %+v, %v", res, err)
	}
}

type releaseHealthPackIndexer struct{ *fakeIndexer }

func (releaseHealthPackIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return []byte(`<nzb>
  <file subject="Show.S01E01.mkv"><segments><segment bytes="3000000" number="1">episode-one@test</segment></segments></file>
  <file subject="Show.S01E02.mkv"><segments><segment bytes="3000000" number="1">episode-two@test</segment></segments></file>
</nzb>`), nil
}

func TestReleaseHealthBlocksOriginalSeasonPackBeforeSlicing(t *testing.T) {
	digest := sha1.Sum([]byte("episode-one@test\nepisode-two@test\n"))
	packKey := "nh1:" + hex.EncodeToString(digest[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Keys []string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		results := map[string]any{}
		for _, key := range payload.Keys {
			if key == packKey {
				results[key] = map[string]any{"status": "unplayable"}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"complete": true, "results": results})
	}))
	defer server.Close()
	cfg := config.EffectiveReleaseHealth{ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true}, HubURL: server.URL}
	rh := releasehealth.New(func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
		return cfg, []config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
	}, server.Client(), nil)
	defer rh.Close()
	ix := debrid.NewIndexer(releaseHealthPackIndexer{&fakeIndexer{}}, nil)
	ix.SetUsenetDescriptorCheck(rh.CheckBlocklist)
	s := New(ix, nil, nil, testCfg(), Options{ReleaseHealth: rh})
	defer s.Close()
	rel := core.Release{ID: "pack", Protocol: core.ProtocolUsenet, Target: &core.ReleaseTarget{Season: 1, Episode: 2}}
	rel.Info.FullSeason = true
	data, err := s.FetchPlaybackNZB(t.Context(), rel, ix.FetchNZB)
	if !errors.Is(err, releasehealth.ErrBlocked) || len(data) != 0 {
		t.Fatalf("hub-rejected pack supplied episode data %q with error %v", data, err)
	}
}
