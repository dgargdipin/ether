package mediux

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestCreatorCreditsUseVerifiedSetAndAssetIdentities(t *testing.T) {
	const known = "cdb3f291-256a-4d31-8c4d-ca31ec050001"
	const standalone = "cdb3f291-256a-4d31-8c4d-ca31ec050002"
	const removed = "cdb3f291-256a-4d31-8c4d-ca31ec050003"
	ref := Ref{Kind: Movie, ID: 15}
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/movie-set/15":
			return testResponse(http.StatusOK, fmt.Sprintf(`{"data":{"id":15,"kind":"movieSet","creator":{"username":"verified_set"},"movie":{"id":7,"poster":{"id":%q,"extension":"png"}}}}`, known)), nil
		case "/assets/" + standalone:
			return testResponse(http.StatusOK, fmt.Sprintf(`{"data":{"id":%q,"extension":"webp","creator":{"username":"standalone_artist"},"set":null}}`, standalone)), nil
		case "/assets/" + removed:
			return testResponse(http.StatusNotFound, ""), nil
		default:
			t.Errorf("unexpected source request %s", r.URL)
			return nil, ErrInput
		}
	})}, time.Now)
	set := Set{Ref: Ref{Kind: ImportedYAML}, Assets: []Asset{
		{Set: ref, Art: Art{ID: known, JPEG: true}},
		{Set: ref, Art: Art{ID: standalone, JPEG: true}},
		{Set: ref, Art: Art{ID: removed}},
	}}
	client.ResolveCreators(t.Context(), &set)
	if creator := set.Assets[0].Creator; creator == nil || creator.Username != "verified_set" {
		t.Fatalf("verified set artwork creator: %+v", creator)
	}
	if art := set.Assets[1]; art.Creator == nil || art.Creator.Username != "standalone_artist" || art.Set.ID != 0 {
		t.Fatalf("standalone artwork received wrong credit or set: %+v", art)
	}
	if set.Assets[0].Art.OriginalFormat() != "png" || set.Assets[1].Art.OriginalFormat() != "webp" {
		t.Fatalf("YAML aliases lost verified original formats: %+v", set.Assets)
	}
	if art := set.Assets[2]; art.Creator != nil || art.Art.ID != removed {
		t.Fatalf("removed artwork was guessed or discarded: %+v", art)
	}
	box := Set{Ref: Ref{Kind: Boxset, ID: 2}, Header: Header{Creator: Creator{Username: "box_author"}}, Members: []Set{
		{Ref: ref, Assets: []Asset{{Set: ref, Art: Art{ID: known}}}},
	}}
	client.ResolveCreators(t.Context(), &box)
	if creator := box.Members[0].Assets[0].Creator; creator == nil || creator.Username != "verified_set" {
		t.Fatalf("boxset member was not credited to its verified creator: %+v", creator)
	}
}
