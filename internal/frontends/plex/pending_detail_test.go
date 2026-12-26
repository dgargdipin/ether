package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type pendingDetailCatalog struct {
	core.Catalog
	missing core.RatingKey
	empty   core.RatingKey
	filling bool
}

func (c pendingDetailCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key == c.missing {
		return nil, core.ErrDetailPending
	}
	if key == c.empty && c.filling {
		core.ReportDetailPending(ctx, key, "seasons")
	}
	return c.Catalog.Get(ctx, key)
}

func (c pendingDetailCatalog) Children(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if key == c.empty {
		return nil, nil
	}
	return c.Catalog.Children(ctx, key)
}

type pendingDetailResponse struct {
	MediaContainer struct {
		Size             int  `json:"size"`
		Nocache          bool `json:"nocache"`
		LibrarySectionID int  `json:"librarySectionID"`
		Metadata         []struct {
			RatingKey string `json:"ratingKey"`
			Title     string `json:"title"`
		} `json:"Metadata"`
		Directory []json.RawMessage `json:"Directory"`
	}
}

func readPendingDetailResponse(t *testing.T, rec *httptest.ResponseRecorder) pendingDetailResponse {
	t.Helper()
	return readPendingDetailStatus(t, rec, http.StatusOK)
}

func readPendingDetailStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) pendingDetailResponse {
	t.Helper()
	if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d want=%d cache=%q body=%s", rec.Code, status, rec.Header().Get("Cache-Control"), rec.Body)
	}
	if status == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
		t.Fatal("pending response missing Retry-After")
	}
	var response pendingDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.MediaContainer.Nocache {
		t.Fatal("pending response missing nocache")
	}
	return response
}

func TestMetadataBatchKeepsTitlesAroundPendingDetail(t *testing.T) {
	missing := core.ShowKey(7331)
	f := newFixture(func(d *testServerDeps) {
		d.Catalog = pendingDetailCatalog{Catalog: d.Catalog, missing: missing}
	})
	defer f.srv.Close()

	want := []string{fightClub.Key.String(), alien.Key.String()}
	for _, keys := range [][]string{
		{missing.String(), want[0], want[1]},
		{want[0], missing.String(), want[1]},
	} {
		rec := f.request(t, http.MethodGet, "/library/metadata/"+strings.Join(keys, ","), map[string]string{"Accept": "application/json"})
		mc := readPendingDetailResponse(t, rec).MediaContainer
		var got []string
		for _, item := range mc.Metadata {
			got = append(got, item.RatingKey)
		}
		if mc.Size != len(want) || mc.LibrarySectionID != 1 || !slices.Equal(got, want) {
			t.Fatalf("pending batch %v: keys=%v size=%d section=%d", keys, got, mc.Size, mc.LibrarySectionID)
		}
	}
}

func TestEmptyShowSeasonListIsNotCached(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filling bool
	}{
		{name: "stored summary"},
		{name: "seasons loading", filling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(func(d *testServerDeps) {
				d.Catalog = pendingDetailCatalog{Catalog: d.Catalog, empty: breakingBad.Key, filling: tc.filling}
				d.HomeCache = &testHomeCache{NoProviderWait: core.WithLocalResponse}
			})
			defer f.srv.Close()
			path := "/library/metadata/" + breakingBad.Key.String() + "/children"
			if !tc.filling {
				path += "?excludeAllLeaves=1"
			}
			rec := f.request(t, http.MethodGet, path, map[string]string{"Accept": "application/json"})
			mc := readPendingDetailResponse(t, rec).MediaContainer
			if mc.Size != 0 || len(mc.Metadata) != 0 || len(mc.Directory) != 0 {
				t.Fatalf("expected an empty season list, got %s", rec.Body)
			}
		})
	}
}
