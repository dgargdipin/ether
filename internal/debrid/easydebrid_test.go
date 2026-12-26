package debrid

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestEasyDebridProviderContract(t *testing.T) {
	var requests, generates atomic.Int32
	cold := strings.Repeat("cd", 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testKey || r.URL.RawQuery != "" {
			t.Error("request did not use header-only authentication")
		}
		if r.URL.Path == "/api/v1"+easyDebridUser {
			if r.Method != http.MethodGet {
				t.Errorf("account method = %s", r.Method)
			}
			fmt.Fprint(w, `{"id":12345,"paid_until":"2027-01-01"}`)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Path {
		case "/api/v1" + easyDebridLookup, "/api/v1" + easyDebridLookupDetails:
			var body easyDebridLookupRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.URLs) == 0 {
				t.Errorf("invalid lookup request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var flags []bool
			var details []json.RawMessage
			for _, magnet := range body.URLs {
				switch magnet {
				case bareMagnet(testHash):
					flags = append(flags, true)
					details = append(details, json.RawMessage(`{"cached":true,"files":[{"name":"Movie.mkv","folder":"Alternate","size":4096},{"name":"Movie.mkv","folder":"Feature","size":4096}]}`))
				case bareMagnet(cold):
					flags = append(flags, false)
					details = append(details, json.RawMessage(`{"cached":false}`))
				default:
					t.Error("lookup sent more than the known hash")
				}
			}
			if r.URL.Path == "/api/v1"+easyDebridLookup {
				_ = json.NewEncoder(w).Encode(map[string][]bool{"cached": flags})
			} else {
				_ = json.NewEncoder(w).Encode(map[string][]json.RawMessage{"result": details})
			}
		case "/api/v1" + easyDebridGenerate:
			var body struct{ URL string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.URL != bareMagnet(testHash) {
				t.Error("generation sent anything but the cached hash")
			}
			fmt.Fprintf(w, `{"files":[{"filename":"Movie.mkv","directory":["Feature"],"size":4096,"url":"https://cdn.example/feature?n=%d"},{"filename":"Movie.mkv","directory":["Alternate"],"size":4096,"url":"https://cdn.example/alternate"}]}`, generates.Add(1))
		default:
			t.Errorf("unexpected account operation: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	pc := config.DebridProvider{ID: "ed", Kind: config.DebridEasyDebrid, Enabled: true, APIKey: testKey}
	cfg := config.Debrid{RemoveUncached: true, Providers: []config.DebridProvider{pc}}
	db := store.OpenTest(t)
	svc := NewService(cfg, Options{DB: db, ProviderOptions: fastOpts(srv.URL + "/api/v1"),
		Now: func() time.Time { return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) }})
	t.Cleanup(svc.Close)
	ctx := t.Context()
	if err := svc.Test(ctx, pc); err != nil {
		t.Fatal(err)
	}
	info, _ := LookupKind(config.DebridEasyDebrid)
	if info.TokenURL != "https://easydebrid.com/dashboard" {
		t.Fatal("console missing EasyDebrid setup")
	}
	if hits, files, complete := svc.CheckCachedFiles(ctx, []string{testHash, cold}); !hits[testHash] || hits[cold] || !complete ||
		len(files[testHash]) != 1 || len(files[testHash][0]) != 2 || files[testHash][0][1].Path != "Feature/Movie.mkv" {
		t.Fatalf("bulk cache and file results: %v %v %t", hits, files, complete)
	}
	index := 1
	rel := core.Release{ID: "ed-movie", Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Movie.mkv", Private: true,
		MagnetURL: bareMagnet(testHash) + "&tr=https%3A%2F%2Ftracker.example%2Fprivate-key%2Fannounce",
		Target:    &core.ReleaseTarget{FileIndex: &index}}
	files, err := svc.ListReleaseFiles(ctx, rel)
	if err != nil || len(files) != 2 || files[0].Path != "Alternate/Movie.mkv" || files[1].Index != index {
		t.Fatalf("picker files: %v %v", files, err)
	}
	raw, err := svc.Acquire(core.WithExplicitPlay(ctx), rel)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(raw)
	if err != nil || p.Path != "Feature/Movie.mkv" || p.TorrentID != "" || p.URL != "https://cdn.example/feature?n=1" ||
		p.Kind != config.DebridEasyDebrid || directKind(p) {
		t.Fatalf("acquired payload: %+v %v", p, err)
	}
	refreshed, err := svc.Refresh(ctx, p, true)
	if err != nil || refreshed.URL != "https://cdn.example/feature?n=2" || refreshed.Path != p.Path {
		t.Fatalf("refreshed payload: %+v %v", refreshed, err)
	}
	coldRel := core.Release{ID: "ed-miss", Protocol: core.ProtocolTorrent, InfoHash: cold, Name: "Cold.mkv"}
	if _, err = svc.QueueDownload(ctx, coldRel); !errors.Is(err, core.ErrDownloadRefused) || errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("cache-only queue result: %v", err)
	}
	before := requests.Load()
	got := svc.ObserveKeepAccounts(ctx, obsClock)
	if len(got) != 1 || got[0].Coverage != CoverageUnsupported || got[0].CanProveAbsence() ||
		!errors.Is(svc.SetKeepAdds(true, config.DebridEasyDebrid), ErrKeepUnmeasured) {
		t.Fatalf("Keep capability: %+v", got)
	}
	provider := svc.active()[0].p
	if id, err := provider.Find(ctx, testHash); id != "" || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("account lookup: %q %v", id, err)
	}
	if err := provider.Remove(ctx, "external-item"); !errors.Is(err, ErrUnsupported) || requests.Load() != before {
		t.Fatalf("account operation sent a request: %v", err)
	}
	var claims int
	if err := db.QueryRow("SELECT COUNT(*) FROM debrid_claims").Scan(&claims); err != nil || claims != 0 || generates.Load() != 2 {
		t.Fatalf("unexpected add claims or generation: %d %d %v", claims, generates.Load(), err)
	}
}

func TestEasyDebridLookupCoverage(t *testing.T) {
	other := strings.Repeat("cd", 20)
	for _, tc := range []struct {
		name, body string
		status     int
		want       map[string]bool
		err        error
	}{
		{"positional", `{"cached":[false,true]}`, 200, map[string]bool{testHash: false, other: true}, nil},
		{"unknown", `{"cached":[null,true]}`, 200, map[string]bool{other: true}, nil},
		{"truncated", `{"cached":[false]}`, 200, nil, ErrTransient},
		{"partial", `{"cached":[false,false]}`, 206, nil, ErrTransient},
		{"route missing", `{"cached":[false,false]}`, 404, nil, ErrTransient},
		{"auth", `{"error":"test-key-123"}`, 401, nil, ErrAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			p := newEasyDebrid(testKey, fastOpts(srv.URL))
			got, err := p.CheckCached(t.Context(), []string{testHash, "invalid", other, strings.ToUpper(other)})
			if !reflect.DeepEqual(got, tc.want) || !errors.Is(err, tc.err) || err != nil && strings.Contains(err.Error(), testKey) {
				t.Fatalf("cache result: %v %v", got, err)
			}
		})
	}
}

func TestEasyDebridRenewalRefusesChangedFile(t *testing.T) {
	for _, tc := range []struct{ name, files string }{
		{"same size, other directory", `{"filename":"movie.mkv","directory":["sample"],"size":123,"url":"https://cdn.example/file"}`},
		{"changed size", `{"filename":"movie.mkv","size":122,"url":"https://cdn.example/file"}`},
		{"user info", `{"filename":"movie.mkv","size":123,"url":"https://user:pass@cdn.example/file"}`},
		{"private IP", `{"filename":"movie.mkv","size":123,"url":"https://127.0.0.1/file"}`},
		{"configured credential", `{"filename":"movie.mkv","size":123,"url":"https://cdn.example/file?token=test%2Dkey%2D123"}`},
		{"conflicting duplicates", `{"filename":"movie.mkv","size":123,"url":"https://cdn.example/good"},{"filename":"movie.mkv","size":122,"url":"https://cdn.example/wrong"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"files":[%s]}`, tc.files)
			}))
			defer srv.Close()
			p := newEasyDebrid(testKey, fastOpts(srv.URL))
			if link, err := p.Link(t.Context(), Handle{InfoHash: testHash, Path: "movie.mkv", Size: 123}); !errors.Is(err, ErrTransient) || link.URL != "" {
				t.Fatalf("renewal accepted unverified file: %+v %v", link, err)
			}
		})
	}
}

func TestEasyDebridCooldownSharedWithAliases(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	now := time.Now()
	opts := fastOpts(srv.URL)
	opts.Now, opts.paces = func() time.Time { return now }, &accountPaces{}
	a, alias := newEasyDebrid(testKey, opts), newEasyDebrid(testKey, opts)
	for _, p := range []*easyDebrid{a, alias} {
		if _, err := p.CheckCached(t.Context(), []string{testHash}); !errors.Is(err, core.ErrDebridThrottled) ||
			!core.SourceRetryAt(err).Equal(now.Add(2*time.Minute)) {
			t.Fatalf("incorrect account retry floor: %v", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("alias bypassed account cooldown: %d requests", requests.Load())
	}
}
