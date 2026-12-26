package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

func TestMountedJellyfinAndroidTVGuide(t *testing.T) {
	const limit = 150
	hour := time.Now().UTC().Truncate(time.Hour)
	now := hour.Add(30 * time.Minute)
	type programme struct {
		ChannelID string
		StartDate time.Time
		EndDate   time.Time
	}
	type result struct {
		Items            []programme
		TotalRecordCount int
	}
	var baseline [2]int64
	for _, channels := range []int{200, 1500} {
		ctx := t.Context()
		a := setupTestAppConfigured(t, true, Options{}, nil)
		local, err := identity.NewLocal(a.db)
		if err != nil {
			t.Fatal(err)
		}
		viewerID, err := local.CreateViewer(ctx, "guide-viewer", "password-1234")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		seedExportGuide(t, a, hour, channels)
		login := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: viewerID}, nil
		}}
		inst, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{
			Identity: login, LiveTV: surfaceLiveTV{app: a, surface: "jellyfin"},
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(ctx) })
		call := func(path string) (result, int64) {
			t.Helper()
			measured, stats := store.WithQueryStats(ctx)
			req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(measured)
			req.Header.Set("X-Emby-Token", "guide-token")
			rec := httptest.NewRecorder()
			inst.Handler().ServeHTTP(rec, req)
			var got result
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
			return got, stats.Queries()
		}
		for n, airing := range []string{"true", "false"} {
			got, queries := call("/LiveTv/Programs/Recommended?enableTotalRecordCount=false&imageTypeLimit=1&limit=150&isAiring=" + airing)
			if len(got.Items) != limit || got.TotalRecordCount != len(got.Items) {
				t.Fatalf("IsAiring=%s, channels=%d: got %d results and total %d", airing, channels, len(got.Items), got.TotalRecordCount)
			}
			for _, p := range got.Items {
				isAiring := !p.StartDate.After(now) && !p.EndDate.Before(now)
				if isAiring != (airing == "true") {
					t.Fatalf("IsAiring=%s: unexpected programme %+v", airing, p)
				}
			}
			t.Logf("IsAiring=%s, channels=%d: %d queries", airing, channels, queries)
			if channels == 200 {
				baseline[n] = queries
				continue
			}
			budget := baseline[n]
			if airing == "true" {
				// Ranking reads the whole on-now lineup. The larger fixture
				// takes more guide batches and one snapshot continuation.
				budget += 8
			}
			if queries > budget {
				perfbudget.Exceeded(t, "IsAiring=%s, channels=%d: used %d queries, budget %d", airing, channels, queries, budget)
			}
		}
		if channels != 200 {
			continue
		}
		first, _ := ids.StringGUID(ids.Channel, "export-0000")
		second, _ := ids.StringGUID(ids.Channel, "export-0001")
		unknown, _ := ids.StringGUID(ids.Channel, "missing-channel")
		dashed := func(id string) string {
			return strings.Join([]string{id[:8], id[8:12], id[12:16], id[16:20], id[20:]}, "-")
		}
		q := url.Values{
			"channelIds":             {dashed(first), dashed(unknown), dashed(second)},
			"enableImages":           {"false"},
			"sortBy":                 {"StartDate"},
			"minEndDate":             {now.Format(time.RFC3339)},
			"maxStartDate":           {hour.Add(time.Hour - time.Second).Format(time.RFC3339)},
			"enableTotalRecordCount": {"true"},
		}
		got, _ := call("/LiveTv/Programs?" + q.Encode())
		if len(got.Items) != 2 || got.TotalRecordCount != 2 ||
			got.Items[0].ChannelID != first || got.Items[1].ChannelID != second {
			t.Fatalf("Android TV guide: %+v", got)
		}
		q["channelIds"] = []string{", " + first + ",," + dashed(unknown) + ","}
		got, _ = call("/LiveTv/Programs?" + q.Encode())
		if len(got.Items) != 1 || got.Items[0].ChannelID != first {
			t.Fatalf("comma-separated channel IDs: %+v", got)
		}
		q["channelIds"] = []string{dashed(unknown)}
		got, _ = call("/LiveTv/Programs?" + q.Encode())
		if len(got.Items) != 0 || got.TotalRecordCount != 0 {
			t.Fatalf("unknown channel widened the guide: %+v", got)
		}
	}
}
