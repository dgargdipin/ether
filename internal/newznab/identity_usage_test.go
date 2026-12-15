package newznab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestIdentityUsageAndRouteDiagnostics(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const (
		secretKey    = "super-secret-apikey-999"
		secretHeader = "Bearer super-secret-header-888"
		secretCookie = "sid=super-secret-cookie-777"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes"/></searching><categories><category id="2000"/><category id="5000"/></categories></caps>`)
			return
		}
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`)
	}))
	defer srv.Close()

	policy := config.ClientIdentity{
		Rules: []config.IdentityRule{
			{
				ID:        "r-radarr",
				Target:    config.TargetIndexer,
				IndexerID: "ix-direct",
				Profile:   "radarr",
				Headers: []config.KVOverride{
					{Name: "Authorization", Value: secretHeader},
					{Name: "Cookie", Value: secretCookie},
				},
			},
			{
				ID:        "r-prowlarr",
				Target:    config.TargetIndexer,
				IndexerID: "prowlarr-1",
				Scope:     "search",
				Profile:   "sonarr",
			},
			{
				ID:      "r-nzb",
				Target:  config.TargetNZBDownloads,
				Profile: "sabnzbd",
			},
		},
	}

	// 1. Detailed caps test against live httptest server reports profile, requestType=caps, and route=direct.
	capsRep, err := TestCapsDetailedWithOptions(ctx, config.Indexer{
		ID:      "ix-direct",
		Name:    "Direct Geek",
		URL:     srv.URL + "/api",
		APIKey:  secretKey,
		Enabled: true,
	}, Options{
		ClientIdentity: policy,
		testDB:         db,
	})
	if err != nil {
		t.Fatalf("TestCapsDetailed: %v", err)
	}
	if capsRep.Profile != "radarr" || capsRep.RequestType != RequestTypeCaps || capsRep.Route != RouteDirect {
		t.Fatalf("unexpected caps report: %+v", capsRep)
	}

	// 2. Detailed full test against Prowlarr indexer reports profile=sonarr, requestType=test, route=prowlarr.
	fullRep, err := TestDetailedWithOptions(ctx, config.Indexer{
		ID:      "prowlarr-1",
		Name:    "Prowlarr Upstream",
		URL:     srv.URL + "/1/api",
		APIKey:  secretKey,
		Enabled: true,
	}, Options{
		ClientIdentity: policy,
		ProwlarrURL:    srv.URL,
		testDB:         db,
	})
	if err != nil {
		t.Fatalf("TestDetailed: %v", err)
	}
	if fullRep.Profile != "sonarr" || fullRep.RequestType != RequestTypeTest || fullRep.Route != RouteProwlarr {
		t.Fatalf("unexpected prowlarr test report: %+v", fullRep)
	}

	// 3. Search + Prowlarr NZB grab that redirects cross-origin records prowlarr_redirect + sabnzbd.
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "prowlarr.local:9696" && r.URL.Path == "/1/download":
				h := make(http.Header)
				h.Set("Location", "https://cdn.upstream.example/file.nzb?token=secret-dl-token")
				return &http.Response{
					StatusCode: http.StatusFound,
					Status:     "302 Found",
					Header:     h,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			case r.URL.Host == "cdn.upstream.example":
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><nzb><file/></nzb>`)),
					Request:    r,
				}, nil
			case r.URL.Query().Get("t") == "caps":
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`<caps><searching><search available="yes"/><movie-search available="yes" supportedParams="q,imdbid"/></searching><categories><category id="2000"/></categories></caps>`)),
					Request:    r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><rss version="2.0"><channel><item><title>Movie.1999.1080p.BluRay</title><guid>g1</guid><link>http://prowlarr.local:9696/1/download?id=g1</link><enclosure url="http://prowlarr.local:9696/1/download?id=g1" length="1000" type="application/x-nzb"/></item></channel></rss>`)),
					Request:    r,
				}, nil
			}
		}),
	}

	m := NewManager(db, []config.Indexer{
		{ID: "ix-direct", Name: "Direct Geek", URL: "https://indexer.example/api", APIKey: secretKey, Enabled: true},
		{ID: "prowlarr-1", Name: "Prowlarr Upstream", URL: "http://prowlarr.local:9696/1/api", APIKey: secretKey, Enabled: true},
	}, Options{
		ClientIdentity: policy,
		ProwlarrURL:    "http://prowlarr.local:9696",
		Vault:          &testVault{},
	})
	for _, cl := range m.Clients() {
		cl.guarded = hc
	}
	defer m.Close()

	play := core.WithPlaybackDelivery(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
	rels, err := m.Search(play, core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 1999, IDs: core.IDs{IMDB: "tt0133093"}})
	if err != nil || len(rels) == 0 {
		t.Fatalf("Search: %v %v", rels, err)
	}
	var prowlarrRel core.Release
	for _, r := range rels {
		if r.IndexerID == "prowlarr-1" {
			prowlarrRel = r
			break
		}
		for _, fb := range r.Fallbacks {
			if fb.IndexerID == "prowlarr-1" {
				prowlarrRel = fb
				break
			}
		}
	}
	if prowlarrRel.ID == "" {
		t.Fatalf("expected release from prowlarr-1 in %+v", rels)
	}
	if _, err := m.FetchNZB(play, prowlarrRel); err != nil {
		t.Fatalf("FetchNZB: %v", err)
	}

	for _, cl := range m.Clients() {
		cl.identityMu.Lock()
		done := cl.identityDone
		cl.identityMu.Unlock()
		if done != nil {
			<-done
		}
	}
	usage, err := m.Usage(ctx)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	rawJSON, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	body := string(rawJSON)
	for _, forbidden := range []string{
		secretKey,
		secretHeader,
		secretCookie,
		"secret-dl-token",
		"indexer.example",
		"prowlarr.local",
		"cdn.upstream.example",
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("usage JSON leaked %q: %s", forbidden, body)
		}
	}

	byID := map[string]IndexerUsage{}
	for _, ix := range usage.Indexers {
		byID[ix.ID] = ix
	}
	pReqs := map[identityReqKey]int64{}
	for _, r := range byID["prowlarr-1"].Today.Requests {
		pReqs[identityReqKey{reqType: r.RequestType, profile: r.Profile, route: r.Route}] = r.Count
	}
	if pReqs[identityReqKey{reqType: RequestTypeNZBGrab, profile: "sabnzbd", route: RouteProwlarrRedirect}] != 1 {
		t.Fatalf("expected sabnzbd prowlarr_redirect nzb_grab in %+v", pReqs)
	}
	if pReqs[identityReqKey{reqType: RequestTypeSearch, profile: "sonarr", route: RouteProwlarr}] < 1 {
		t.Fatalf("expected sonarr prowlarr search in %+v", pReqs)
	}
	if pReqs[identityReqKey{reqType: RequestTypeTest, profile: "sonarr", route: RouteProwlarr}] != 1 {
		t.Fatalf("expected sonarr prowlarr test in %+v", pReqs)
	}
}
