package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	torrinFixtureHash = "0123456789abcdef0123456789abcdef01234567"
	torrinFixtureCold = "89abcdef0123456789abcdef0123456789abcdef"
	torrinFixtureID   = "9a83bb13-227a-415c-b768-8d3fed033578"
	torrinFixtureKey  = "tr_fixture_key"
)

func readTorrinFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "torrin", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func torrinFixtureProvider(t *testing.T, handler http.HandlerFunc) Provider {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+torrinFixtureKey {
			t.Error("Torrin request lacked bearer authorization")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(ts.Close)
	p, err := NewProvider(config.DebridProvider{Kind: config.DebridTorrin, APIKey: torrinFixtureKey}, ProviderOptions{
		BaseURL: ts.URL, HTTPClient: ts.Client(),
		Now: func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTorrinCachedPackAndLinkRefresh(t *testing.T) {
	availability := readTorrinFixture(t, "availability")
	complete := readTorrinFixture(t, "complete")
	account := readTorrinFixture(t, "account")
	p := torrinFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/availability":
			var body struct {
				Hashes []string `json:"hashes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !slices.Equal(body.Hashes, []string{torrinFixtureHash}) {
				t.Errorf("availability body = %#v, %v", body, err)
			}
			_, _ = w.Write(availability)
		case "POST /api/jobs":
			var body struct {
				Magnet string `json:"magnet"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Magnet != bareMagnet(torrinFixtureHash) {
				t.Errorf("submit body = %#v, %v", body, err)
			}
			_, _ = w.Write(complete)
		case "GET /api/jobs/" + torrinFixtureID:
			_, _ = w.Write(bytes.ReplaceAll(complete, []byte("sig=fixture"), []byte("sig=refreshed")))
		case "GET /api/jobs":
			_, _ = fmt.Fprintf(w, "[%s]", complete)
		case "GET /api/me":
			_, _ = w.Write(account)
		default:
			t.Errorf("unexpected Torrin request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	req := AcquireRequest{InfoHash: torrinFixtureHash, CachedOnly: true, Choose: func(files []File) (File, error) {
		if len(files) != 2 || !files[0].selected || !files[1].selected {
			t.Errorf("pack inventory incomplete: %#v", files)
		}
		return ChooseFile(files, &core.ReleaseTarget{Season: 1, Episode: 2})
	}}
	got, err := p.Acquire(t.Context(), req)
	if err != nil || got == nil || got.direct == nil || got.Added || got.TorrentID != torrinFixtureID || !strings.Contains(got.direct.URL, "episode-2") {
		t.Fatalf("acquire pack: %#v, %v", got, err)
	}
	h := Handle{TorrentID: got.TorrentID, FileID: got.File.ID, Path: got.File.Path, Size: got.File.Size}
	link, err := p.Link(t.Context(), h)
	if err != nil || !strings.Contains(link.URL, "episode-2?expires=1893542400&sig=refreshed") || link.Expires.Unix() != 1893542400 {
		t.Fatalf("refresh link: %#v, %v", link, err)
	}
	if id, err := p.Find(t.Context(), torrinFixtureHash); err != nil || id != torrinFixtureID {
		t.Fatalf("find job: %q, %v", id, err)
	}
	if acct, err := p.Account(t.Context()); err != nil || !acct.Premium || acct.User != "owner@example.test" {
		t.Fatalf("account: %#v, %v", acct, err)
	}
}

func TestTorrinAvailabilityBatchesAndPreservesUnknown(t *testing.T) {
	availability := readTorrinFixture(t, "availability")
	p := torrinFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Hashes []string `json:"hashes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Hashes) > 100 || r.Method != http.MethodPost || r.URL.Path != "/api/availability" {
			t.Errorf("invalid cache request: %s %s %#v, %v", r.Method, r.URL, body, err)
		}
		if slices.Contains(body.Hashes, torrinFixtureHash) {
			_, _ = w.Write(availability)
		} else {
			_, _ = w.Write([]byte("{}"))
		}
	})
	hashes := []string{strings.ToUpper(torrinFixtureHash), torrinFixtureCold}
	for i := range 99 {
		hashes = append(hashes, fmt.Sprintf("%040x", i))
	}
	got, err := p.CheckCached(t.Context(), hashes)
	if err != nil || len(got) != 2 || VerdictOf(got, hashes[0]) != CacheCached || VerdictOf(got, hashes[1]) != CacheNotCached || VerdictOf(got, hashes[100]) != CacheUnknown {
		t.Fatalf("cache verdicts: %v, %v", got, err)
	}
}

func TestTorrinCachedOnlySkipsColdAndUnknown(t *testing.T) {
	availability := readTorrinFixture(t, "availability")
	p := torrinFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/availability" {
			t.Errorf("cache probe attempted a write: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(availability)
	})
	for hash, want := range map[string]error{torrinFixtureCold: core.ErrNotCached, strings.Repeat("f", 40): ErrTransient} {
		_, err := p.Acquire(t.Context(), AcquireRequest{InfoHash: hash, CachedOnly: true})
		if !errors.Is(err, want) {
			t.Errorf("cache probe for %s: wanted %v, got %v", hash, want, err)
		}
	}
}

func TestTorrinPendingOwnership(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addStatus int
		mayRemove bool
		wantID    string
		wantClean bool
	}{
		{"cache evicted during add", http.StatusAccepted, true, "", true},
		{"existing job returned by add", http.StatusOK, true, torrinFixtureID, false},
		{"job leased by another node", http.StatusAccepted, false, torrinFixtureID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			availability := readTorrinFixture(t, "availability")
			queued := readTorrinFixture(t, "pending")
			deletes := make(chan struct{}, 1)
			p := torrinFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /api/availability":
					_, _ = w.Write(availability)
				case "POST /api/jobs":
					w.WriteHeader(tc.addStatus)
					_, _ = w.Write(queued)
				case "DELETE /api/jobs/" + torrinFixtureID:
					select {
					case deletes <- struct{}{}:
					default:
						t.Error("repeated delete")
					}
					_, _ = w.Write([]byte(`{"status":"deleted"}`))
				default:
					t.Errorf("unexpected Torrin request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			req, settle := withClaims(t, AcquireRequest{InfoHash: torrinFixtureHash, CachedOnly: true, RemoveUncached: true}, config.DebridTorrin)
			req.MayRemove = func(_ context.Context, id string) bool { return tc.mayRemove && id == torrinFixtureID }
			acq, err := p.Acquire(t.Context(), req)
			settle(acq, err)
			if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != tc.wantID || (len(deletes) != 0) != tc.wantClean {
				t.Fatalf("pending job: id %q, deleted %d, error %v", pendingTorrent(err), len(deletes), err)
			}
		})
	}
}

func TestTorrinQuotaAndRateLimitAreDifferent(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{401, `{"error":"invalid api key"}`, ErrAuth},
		{403, `{"error":"content blocked by safety policy"}`, ErrBlockedHash},
		{403, `{"error":"seeding private trackers requires a paid plan"}`, core.ErrPrivateUncached},
		{404, `{"error":"job not found"}`, ErrGone},
		{413, `{"error":"torrent exceeds your plan size limit"}`, ErrTooLarge},
		{429, `{"error":"download queue full (10/10)"}`, ErrDownloadLimit},
		{429, `{"error":"monthly download limit reached, resets on the 1st"}`, ErrDownloadLimit},
		{429, `{"error":"rate limit exceeded"}`, ErrRateLimited},
	} {
		t.Run(tc.body, func(t *testing.T) {
			p := torrinFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.want == ErrRateLimited {
					w.Header().Set("Retry-After", "1")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := p.Acquire(t.Context(), AcquireRequest{InfoHash: torrinFixtureHash})
			if !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			cooling := p.(*torrin).api.cooldown() != nil
			if cooling != (tc.want == ErrRateLimited) {
				t.Fatalf("unexpected cooldown state %v for %v", cooling, err)
			}
		})
	}
}
