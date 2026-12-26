package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestVaultReleasesResolvesIndexerNamesAndSortsServerSide(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Indexers = []config.Indexer{
			{ID: "idx-9", Name: "Indexer A", Protocol: "usenet", Enabled: true},
			{ID: "idx-2", Name: "Indexer B", Protocol: "usenet", Enabled: false},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	base := time.Unix(1_700_000_000, 0)
	now := base
	v, err := vault.Open(ctx, vault.Options{
		Dir: t.TempDir(),
		DB:  db,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	const nzbTpl = `<nzb><file subject="Sample.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">TAG@a</segment></segments></file></nzb>`
	put := func(tag, name, source string, size int64, addedAt, lastUsedAt time.Time, uses int, health vault.Health) {
		t.Helper()
		now = addedAt
		doc := strings.Replace(nzbTpl, "TAG", tag, 1)
		k, err := v.Put(ctx, vault.PutRequest{
			NZB:     []byte(doc),
			Source:  source,
			Release: core.Release{ID: "rel-" + tag, IndexerID: source, Name: name, Size: size},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx,
			`UPDATE vault_releases SET added=?, last_used=?, uses=?, health=? WHERE key=?`,
			addedAt.Unix(), lastUsedAt.Unix(), uses, health, k,
		); err != nil {
			t.Fatal(err)
		}
	}

	put("one", "Bravo.2024", "idx-9", 2000, base.Add(1*time.Hour), base.Add(30*time.Hour), 3, vault.HealthOK)
	put("two", "Alpha.2024", "idx-2", 5000, base.Add(2*time.Hour), base.Add(10*time.Hour), 7, vault.HealthDead)
	put("three", "Charlie.2024", "idx-gone", 1000, base.Add(3*time.Hour), base.Add(20*time.Hour), 1, vault.HealthUnknown)
	put("four", "Delta.2024", "owner:upload", 4000, base.Add(4*time.Hour), base.Add(5*time.Hour), 2, vault.HealthOK)
	put("five", "Echo.2024", "import:folder", 3000, base.Add(5*time.Hour), base.Add(25*time.Hour), 4, vault.HealthOK)
	put("six", "Foxtrot.2024", vault.LegacyAliasIndexer, 6000, base.Add(6*time.Hour), base.Add(15*time.Hour), 6, vault.HealthUnknown)

	a := &App{cfg: cfg, vault: v}
	mux := http.NewServeMux()
	a.registerVaultAdmin(mux)

	type row struct {
		Key        string `json:"key"`
		Name       string `json:"name"`
		Source     string `json:"source"`
		SourceName string `json:"sourceName"`
		SourceKind string `json:"sourceKind"`
		Size       int64  `json:"size"`
		Uses       int    `json:"uses"`
	}
	type resp struct {
		Rows       []row  `json:"rows"`
		NextCursor string `json:"nextCursor"`
	}

	get := func(params url.Values) (int, resp) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/vault/releases?"+params.Encode(), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out resp
		if rec.Code == http.StatusOK {
			if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return rec.Code, out
	}

	// Default order: lastUsed DESC (most recent first) and resolved names.
	code, out := get(url.Values{})
	if code != http.StatusOK {
		t.Fatalf("default GET status=%d, want 200", code)
	}
	wantNames := []string{"Bravo.2024", "Echo.2024", "Charlie.2024", "Foxtrot.2024", "Alpha.2024", "Delta.2024"}
	if len(out.Rows) != len(wantNames) {
		t.Fatalf("rows=%d, want %d", len(out.Rows), len(wantNames))
	}
	byName := make(map[string]row, len(out.Rows))
	for i, want := range wantNames {
		if out.Rows[i].Name != want {
			t.Fatalf("default order[%d]=%q, want %q", i, out.Rows[i].Name, want)
		}
		byName[out.Rows[i].Name] = out.Rows[i]
	}

	if got := byName["Bravo.2024"]; got.SourceName != "Indexer A" || got.SourceKind != "indexer" {
		t.Fatalf("active indexer row: %+v", got)
	}
	if got := byName["Alpha.2024"]; got.SourceName != "Indexer B" || got.SourceKind != "indexer" {
		t.Fatalf("disabled indexer row: %+v", got)
	}
	if got := byName["Charlie.2024"]; got.SourceName != "Removed indexer" || got.SourceKind != "removed" {
		t.Fatalf("deleted indexer row: %+v", got)
	}
	if got := byName["Delta.2024"]; got.SourceName != "Uploaded" || got.SourceKind != "upload" {
		t.Fatalf("upload row: %+v", got)
	}
	if got := byName["Echo.2024"]; got.SourceName != "Imported" || got.SourceKind != "import" {
		t.Fatalf("import row: %+v", got)
	}
	if got := byName["Foxtrot.2024"]; got.SourceName != "Legacy cache" || got.SourceKind != "legacy" {
		t.Fatalf("legacy row: %+v", got)
	}

	// Sort by source ascending with server-side cursor pagination (limit=2).
	var pagedSources []string
	cursor := ""
	for {
		p := url.Values{"sort": {"source"}, "dir": {"asc"}, "limit": {"2"}}
		if cursor != "" {
			p.Set("cursor", cursor)
		}
		code, page := get(p)
		if code != http.StatusOK {
			t.Fatalf("paged source sort status=%d", code)
		}
		for _, r := range page.Rows {
			pagedSources = append(pagedSources, r.SourceName)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	wantSources := []string{"Imported", "Indexer A", "Indexer B", "Legacy cache", "Removed indexer", "Uploaded"}
	if strings.Join(pagedSources, ",") != strings.Join(wantSources, ",") {
		t.Fatalf("paged source asc=%v, want %v", pagedSources, wantSources)
	}

	// Sort by name ascending and descending.
	code, nameAsc := get(url.Values{"sort": {"name"}, "dir": {"asc"}})
	if code != http.StatusOK || nameAsc.Rows[0].Name != "Alpha.2024" || nameAsc.Rows[len(nameAsc.Rows)-1].Name != "Foxtrot.2024" {
		t.Fatalf("name asc failed: code=%d rows=%+v", code, nameAsc.Rows)
	}
	code, nameDesc := get(url.Values{"sort": {"name"}, "dir": {"desc"}})
	if code != http.StatusOK || nameDesc.Rows[0].Name != "Foxtrot.2024" || nameDesc.Rows[len(nameDesc.Rows)-1].Name != "Alpha.2024" {
		t.Fatalf("name desc failed: code=%d rows=%+v", code, nameDesc.Rows)
	}

	// Invalid sort, dir, and cursor return 400.
	if code, _ := get(url.Values{"sort": {"bogus"}}); code != http.StatusBadRequest {
		t.Fatalf("invalid sort status=%d, want 400", code)
	}
	if code, _ := get(url.Values{"dir": {"sideways"}}); code != http.StatusBadRequest {
		t.Fatalf("invalid dir status=%d, want 400", code)
	}
	if code, _ := get(url.Values{"cursor": {"not-a-cursor"}}); code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status=%d, want 400", code)
	}
}

func TestVaultFetchesListsTheDownloadRecord(t *testing.T) {
	db := store.OpenTest(t)
	m := newznab.NewManager(db, nil, newznab.Options{})
	t.Cleanup(m.Close)
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixMilli()
	for i, title := range []int64{int64(core.MovieKey(603)), 0} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO newznab_fetches(id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key)
			VALUES(?,?,12,'idx','rel','link:ab','Film.1999',10,?,0,'playback',1,'downloaded',0,'nzb:k')`, fmt.Sprint("f", i), at+int64(i), title); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{indexers: m}
	mux := http.NewServeMux()
	a.registerVaultAdmin(mux)
	get := func(query string) (int, newznab.FetchPage) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/vault/fetches"+query, nil))
		var page newznab.FetchPage
		if rec.Code == http.StatusOK {
			if err := json.NewDecoder(rec.Body).Decode(&page); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, page
	}
	if code, page := get(""); code != 200 || len(page.Fetches) != 2 || page.Fetches[0].ID != "f1" || page.Fetches[1].VaultKey != "nzb:k" {
		t.Fatalf("list %d %+v", code, page)
	}
	if code, page := get(fmt.Sprintf("?title=%d", core.MovieKey(603))); code != 200 || len(page.Fetches) != 1 || page.Fetches[0].ID != "f0" {
		t.Fatalf("title filter %d %+v", code, page)
	}
	code, page := get("?limit=1")
	if code != 200 || len(page.Fetches) != 1 || page.Next == "" {
		t.Fatalf("first page %d %+v", code, page)
	}
	if code, rest := get("?limit=1&cursor=" + url.QueryEscape(page.Next)); code != 200 || len(rest.Fetches) != 1 || rest.Fetches[0].ID != "f0" {
		t.Fatalf("second page %d %+v", code, rest)
	}
	for _, bad := range []string{"?cursor=x", "?limit=0", "?limit=501", "?title=-3"} {
		if code, _ := get(bad); code != http.StatusBadRequest {
			t.Fatalf("%s = %d", bad, code)
		}
	}
}
