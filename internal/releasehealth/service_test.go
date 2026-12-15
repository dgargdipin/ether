package releasehealth

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
)

const (
	wdVector  = "wd1:ae39335293b328c21eb8c3b29f1b13b2"
	nhVector  = "nh1:b49a5e35eeb7830544a1d59fcc69f6de4c08ce0c"
	ndVector  = "nd1:eb87370cf907734e4e5fc6c9a95204fd"
	vectorNZB = `<?xml version="1.0"?><nzb><file date="1728000000"><segments>
		<segment number="1"> &lt;z@example.net&gt; </segment>
		<segment number="1">&lt;A&amp;B@example.net&gt;</segment>
		<segment number="2">a@example.net</segment>
		<segment number="3">z@example.net</segment>
	</segments></file></nzb>`
)

func vectorRelease() core.Release {
	return core.Release{ID: "release", SourceHash: "test", Size: 123456,
		Poster: "  Poster@EXAMPLE.NET ", Name: " Example.Release ",
		PubDate: time.Unix(1728000010, 0), NZBURL: "https://indexer.example/private"}
}

// Independently calculated with Python hashlib from the specified preimages.
// The published interoperability vectors are covered separately.
func TestReleaseDigestVectors(t *testing.T) {
	want := []string{wdVector, ndVector, "nd1:38537b7f81d761ed997771345568b614", "nd1:b01203c53e7c3902f440ba4faba6fc95"}
	if got := searchKeys(vectorRelease(), true); !slices.Equal(got, want) {
		t.Fatalf("lookup digests = %v, want %v", got, want)
	}
	r := vectorRelease()
	r.PubDate = time.Unix(-1, 0)
	if got := searchKeys(r, false)[0]; got != "wd1:485feaa65329eb270a43a43c813873a0" {
		t.Fatalf("pre-epoch day floor: %s", got)
	}
	ids, _, ok := nzb.ReleaseHealthIDs([]byte(vectorNZB))
	if want := []string{"A&B@example.net", "a@example.net", "z@example.net"}; !ok || !slices.Equal(ids, want) || contentKey(ids) != nhVector {
		t.Fatalf("content digest = %q, ids = %v", contentKey(ids), ids)
	}
}

func TestBlocklistFormatsAndScope(t *testing.T) {
	input := fmt.Sprintf("{\"blocklist\":1}\n{\"k\":%q,\"v\":\"defective\",\"n\":2,\"at\":7}\n", nhVector) +
		fmt.Sprintf("{\"warden\":1,\"updated\":7}\n{\"fp\":%q,\"deadAt\":7,\"bk\":[\"news.example.net\"],\"n\":1}\n", wdVector) +
		`{"fp":"wd1:invalid","bk":[]}` + "\n"
	got, err := parseList(strings.NewReader(input))
	if err != nil || len(got) != 2 {
		t.Fatalf("parse %v, %v", got, err)
	}
	providers := []config.UsenetProvider{{Host: "NEWS.EXAMPLE.NET.", Enabled: true}}
	if !got[wdVector][0].covers(providers) || !got[nhVector][0].covers(providers) {
		t.Fatal("valid lists did not cover the provider")
	}
	providers = append(providers, config.UsenetProvider{Host: "news.other.net", Enabled: true})
	if got[wdVector][0].covers(providers) || !got[nhVector][0].covers(providers) {
		t.Fatal("scoped missing record covered an unlisted provider")
	}
	if _, err := parseList(strings.NewReader("{\"blocklist\":1}\ntruncated")); err == nil {
		t.Fatal("malformed refresh could clear an existing subscription")
	}
	if _, err := parseList(strings.NewReader(strings.Repeat("\n", maxBlocklistBytes+1))); err == nil {
		t.Fatal("accepted oversized list")
	}
}

func TestWardenBackboneScopes(t *testing.T) {
	newshosting := config.UsenetProvider{Host: "news.newshosting.com", Enabled: true}
	eweka := config.UsenetProvider{Host: "news.eweka.nl", Backbone: " Eweka:NL ", Enabled: true, Backfill: true}
	override := config.UsenetProvider{Host: newshosting.Host, Backbone: "Base IP", Enabled: true}
	for _, tt := range []struct {
		name      string
		scopes    string
		providers []config.UsenetProvider
		want      bool
	}{
		{"inferred", `"omicron"`, []config.UsenetProvider{newshosting}, true},
		{"region suffix", `"Omicron:US_NL"`, []config.UsenetProvider{newshosting}, true},
		{"mixed backfill", `"omicron"`, []config.UsenetProvider{newshosting, eweka}, false},
		{"both backbones", `"omicron","eweka-internet-services"`, []config.UsenetProvider{newshosting, eweka}, true},
		{"short alias", `"Eweka"`, []config.UsenetProvider{{Host: eweka.Host, Enabled: true}}, true},
		{"host scope", `"host:NEWS.NEWSHOSTING.COM."`, []config.UsenetProvider{override}, true},
		{"host scope is host only", `"host:omicron"`, []config.UsenetProvider{newshosting}, false},
		{"explicit backbone wins", `"omicron"`, []config.UsenetProvider{override}, false},
		{"punctuation", `"base-ip"`, []config.UsenetProvider{override}, true},
		{"domain boundary", `"omicron"`, []config.UsenetProvider{{Host: "news.notnewshosting.com", Enabled: true}}, false},
		{"unknown bonus backbone", `"netnews"`, []config.UsenetProvider{{Host: "bonus.frugalusenet.com", Enabled: true}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := fmt.Sprintf("{\"warden\":1}\n{\"fp\":%q,\"bk\":[%s]}\n", wdVector, tt.scopes)
			got, err := parseList(strings.NewReader(input))
			if err != nil || len(got[wdVector]) != 1 {
				t.Fatalf("parse = %v, %v", got, err)
			}
			if covered := got[wdVector][0].covers(tt.providers); covered != tt.want {
				t.Errorf("covers() = %t, want %t", covered, tt.want)
			}
		})
	}
}

func TestNativeGzipBlocksExactNZB(t *testing.T) {
	var zipped bytes.Buffer
	zip := gzip.NewWriter(&zipped)
	fmt.Fprintf(zip, "{\"blocklist\":1}\n{\"k\":%q,\"v\":\"fake\"}\n", nhVector)
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := config.EffectiveReleaseHealth{BlocklistURLs: []string{"https://lists.example/api/v1/health/blocklist?format=native&gz=true"}}
	payload := zipped.Bytes()
	s := &Service{
		config: func() (config.EffectiveReleaseHealth, []config.UsenetProvider) { return cfg, nil },
		client: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Get("format") != "native" || r.URL.Query().Get("gz") != "true" {
				t.Errorf("feed query = %s", r.URL.RawQuery)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, nil
		})},
	}
	s.lists.Store(&subscriptions{})
	s.refresh(t.Context())
	if err := s.CheckSearch(t.Context(), vectorRelease()); err != nil {
		t.Fatalf("content-only list acted without an NZB: %v", err)
	}
	if err := s.CheckBlocklist(vectorRelease(), []byte(vectorNZB)); !errors.Is(err, ErrBlocked) {
		t.Fatalf("native content digest did not block exact NZB: %v", err)
	}
	if err := s.CheckBlocklist(vectorRelease(), []byte(strings.ReplaceAll(vectorNZB, "z@example.net", "other@example.net"))); err != nil {
		t.Fatalf("native content digest excluded a different NZB: %v", err)
	}
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBlocklistConditionalRefresh(t *testing.T) {
	requests := make(chan http.Header, 4)
	const modified = "Wed, 21 Oct 2015 07:28:00 GMT"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		if r.Header.Get("If-None-Match") == `"list-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"list-v1"`)
		w.Header().Set("Last-Modified", modified)
		fmt.Fprintf(w, "{\"warden\":1}\n{\"fp\":%q}\n", wdVector)
	}))
	defer srv.Close()
	cfg := config.EffectiveReleaseHealth{BlocklistURLs: []string{srv.URL}}
	s := &Service{client: srv.Client(), config: func() (config.EffectiveReleaseHealth, []config.UsenetProvider) { return cfg, nil }}
	s.lists.Store(&subscriptions{})
	s.refresh(t.Context())
	if err := s.CheckSearch(t.Context(), vectorRelease()); !errors.Is(err, ErrBlocked) {
		t.Fatalf("release was not skipped: %v", err)
	}
	s.refresh(t.Context())
	<-requests
	conditional := <-requests
	if conditional.Get("If-None-Match") != `"list-v1"` || conditional.Get("If-Modified-Since") != modified {
		t.Fatalf("validators: %v", conditional)
	}
	if err := s.CheckSearch(t.Context(), vectorRelease()); !errors.Is(err, ErrBlocked) {
		t.Fatalf("304 discarded the current list: %v", err)
	}
	cfg.BlocklistURLs = nil
	if err := s.CheckSearch(t.Context(), vectorRelease()); err != nil {
		t.Fatalf("deleted source still blocking: %v", err)
	}
}

func TestHubLookupPayloadAndSharedDeadline(t *testing.T) {
	requests := make(chan map[string][]string, 4)
	for _, verdict := range []string{"dead", "incomplete", "unplayable", "ok", "unknown", "slow"} {
		t.Run(verdict, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/health/lookup" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var payload map[string][]string
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				requests <- payload
				if verdict == "slow" {
					select {
					case <-r.Context().Done():
					case <-time.After(400 * time.Millisecond):
					}
					return
				}
				status := verdict
				if verdict == "incomplete" {
					status = "dead"
				}
				fmt.Fprintf(w, `{"complete":%t,"results":{%q:{"status":%q,"at":null,"dead_on":["example"]}}}`, verdict != "incomplete", wdVector, status)
			}))
			defer srv.Close()
			cfg := config.EffectiveReleaseHealth{HubURL: srv.URL, ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true}}
			providers := []config.UsenetProvider{{Host: "NEWS.EXAMPLE.NET.", Enabled: true, Password: "secret"}, {Host: "disabled.invalid"}}
			s := New(func() (config.EffectiveReleaseHealth, []config.UsenetProvider) { return cfg, providers }, srv.Client(), nil)
			defer s.Close()
			ctx := WithLookupBudget(t.Context())
			start := time.Now()
			err := s.CheckSearch(ctx, vectorRelease())
			if blocked := errors.Is(err, ErrBlocked); blocked != (verdict == "dead" || verdict == "unplayable") {
				t.Fatalf("incorrect lookup decision %v", err)
			}
			var sent map[string][]string
			select {
			case sent = <-requests:
			case <-time.After(time.Second):
				t.Fatalf("no hub request: %v", err)
			}
			if len(sent) != 2 || !slices.Equal(sent["hosts"], []string{"news.example.net"}) ||
				!slices.Equal(sent["keys"], searchKeys(vectorRelease(), true)) {
				t.Fatalf("unexpected lookup payload %v", sent)
			}
			if verdict == "slow" {
				if err := s.CheckSearch(ctx, vectorRelease()); err != nil || time.Since(start) > 350*time.Millisecond {
					t.Fatalf("lookup failed to fail open within its shared deadline: %v", err)
				}
				if len(requests) != 0 {
					t.Fatal("exhausted budget still made a request")
				}
			}
		})
	}
}

func TestHubObservationAndPlayEvent(t *testing.T) {
	received := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/health/observations" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		received <- string(body)
	}))
	defer srv.Close()
	cfg := config.EffectiveReleaseHealth{HubURL: srv.URL, ReleaseHealthDefaults: config.ReleaseHealthDefaults{Report: true, PlayEvents: true}}
	read := func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
		return cfg, []config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
	}
	reg := events.NewBuiltinRegistry()
	bus := events.NewBus(events.BusOptions{Registry: reg})
	defer bus.Close()
	recorder := events.NewRecorder(bus, events.EventReleasePlayOutcome)
	defer recorder.Close()
	s := &Service{config: read, client: srv.Client(), events: bus, queue: make(chan result, 8), checked: make(map[string]checkedProvider)}
	ctx, evidence := core.WithReleaseEvidence(t.Context())
	nzbBytes := []byte(vectorNZB)
	r := vectorRelease()
	evidence.NoteHost("news.example.net")
	s.Observe(ctx, r, searchKeys(r, true), nzbBytes, evidence, nil, true, true, true)
	s.publish(ctx, <-s.queue)
	got := recorder.WaitFor(t, events.EventReleasePlayOutcome, time.Second)
	p, err := events.DecodePayload[events.ReleasePlayOutcomePayload](got)
	if err != nil || p.Outcome != "ok" || p.Host != "news.example.net" || p.Keys[0] != contentKey(p.MessageIDs) || p.Keys[0] != nhVector {
		t.Fatalf("invalid play event %+v (%v)", p, err)
	}
	var req struct {
		Observations []observation
	}
	raw := <-received
	if err := json.Unmarshal([]byte(raw), &req); err != nil || len(req.Observations) != 1 {
		t.Fatalf("invalid observation %s (%v)", raw, err)
	}
	o := req.Observations[0]
	if o.Outcome != "ok" || !slices.Equal(o.Keys, []string{nhVector, wdVector, ndVector}) || !slices.Equal(o.Hosts, []string{"news.example.net"}) || o.At <= 0 {
		t.Fatalf("invalid observation %+v", o)
	}
	for _, private := range []string{"indexer", "poster", "Example.Release", "@example.net", "msgids"} {
		if strings.Contains(raw, private) {
			t.Fatalf("observation leaked %q", private)
		}
	}
	for _, bad := range []error{
		usenet.ErrAuthFailed, usenet.ErrServiceUnavailable, usenet.ErrConnectionLimit,
		context.DeadlineExceeded, core.ErrArticleMissing, stream.ErrIncomplete,
		errors.Join(stream.ErrEncrypted, usenet.ErrAuthFailed),
	} {
		s.Observe(ctx, r, nil, nzbBytes, evidence, bad, false, false, true)
		if len(s.queue) != 0 {
			t.Fatalf("queued inconclusive outcome for %v", bad)
		}
	}
	evidence.NoteAbsent("a@example.net", []string{"news.example.net"})
	evidence.ConfirmMissing("a@example.net")
	r.PubDate = time.Now().Add(-47 * time.Hour)
	s.Observe(ctx, r, nil, nzbBytes, evidence, core.ErrArticleMissing, false, false, true)
	s.publish(ctx, <-s.queue)
	if len(received) != 0 {
		t.Fatal("reported a missing article less than two days old")
	}
	r.PubDate = time.Now().Add(-49 * time.Hour)
	s.Observe(ctx, r, nil, nzbBytes, evidence, core.ErrArticleMissing, false, false, true)
	s.publish(ctx, <-s.queue)
	if raw := <-received; !strings.Contains(raw, `"outcome":"missing"`) {
		t.Fatalf("missing outcome: %s", raw)
	}
	r.Target = &core.ReleaseTarget{MovieTitles: []string{"Example"}}
	s.Observe(ctx, r, nil, nzbBytes, evidence, stream.ErrEncrypted, false, false, true)
	s.publish(ctx, <-s.queue)
	if raw := <-received; !strings.Contains(raw, `"outcome":"defect"`) {
		t.Fatalf("defect outcome: %s", raw)
	}
}

func TestHubContentLookupAndLinkOnly(t *testing.T) {
	var requests int
	s := &Service{
		config: func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
			return config.EffectiveReleaseHealth{HubURL: "https://hub.example", ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true, Report: true}},
				[]config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
		},
		lookupSlots: make(chan struct{}, 1),
		queue:       make(chan result, 1),
		client: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			body := "{}"
			switch r.URL.Path {
			case "/api/v1/health/lookup":
				var req struct{ Keys []string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !slices.Equal(req.Keys, []string{nhVector}) {
					t.Fatalf("content lookup = %v, %v", req.Keys, err)
				}
				body = fmt.Sprintf(`{"complete":false,"results":{%q:{"status":"unplayable","at":null}}}`, nhVector)
			case "/api/v1/health/observations":
				var req struct{ Observations []map[string]json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Observations) != 1 {
					t.Fatalf("observations = %v, %v", req.Observations, err)
				}
				o := req.Observations[0]
				if requests == 2 && (o["outcome"] != nil || o["hosts"] != nil || o["keys"] == nil) {
					t.Fatalf("link-only observation = %v", o)
				}
				if requests == 3 && (string(o["outcome"]) != `"defect"` || o["hosts"] != nil || string(o["reason"]) != `"encrypted"`) {
					t.Fatalf("hostless defect = %v", o)
				}
			default:
				t.Fatalf("unexpected request %s", r.URL)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	}
	s.lists.Store(&subscriptions{})
	r, data := vectorRelease(), []byte(vectorNZB)
	ctx := WithLookupBudget(t.Context())
	windows := ctx.Value(lookupBudgetKey{}).(*lookupBudget)
	windows.search.once.Do(func() { windows.search.end = time.Now().Add(-time.Second) })
	if err := s.CheckNZB(ctx, r, data); !errors.Is(err, ErrBlocked) {
		t.Fatalf("content lookup should block an unplayable release: %v", err)
	}
	ctx, evidence := core.WithReleaseEvidence(ctx)
	s.Observe(ctx, r, nil, data, evidence, nil, true, false, true)
	s.publish(ctx, <-s.queue)
	s.Observe(ctx, r, nil, data, evidence, stream.ErrEncrypted, false, false, true)
	s.publish(ctx, <-s.queue)
	if requests != 3 {
		t.Fatalf("requests = %d, want 3", requests)
	}
}

func TestOperatorReleaseHealthURLsKeepTheirOwnRoute(t *testing.T) {
	const operatorURL = "https://operator.example/health?token=operator-token"
	const ownerURL = "https://owner.example/health?token=owner-token"
	t.Setenv(config.ReleaseBlocklistURLsEnv, operatorURL)
	t.Setenv(config.ReleaseHealthHubURLEnv, operatorURL)
	t.Setenv("ETHER_OPERATOR_PROXY", "http://operator-proxy.example:3128")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	old := egress.Current()
	t.Cleanup(func() { egress.Set(old) })
	egress.Set(egress.Policy{Enabled: true, Indexers: true, Proxy: &url.URL{Scheme: "http", Host: "owner-proxy.example:3128"}})
	calls := 0
	s := &Service{client: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		want := "owner-proxy.example"
		if r.URL.Query().Get("token") == "operator-token" {
			want = "operator-proxy.example"
		}
		proxy, err := egress.ProxyFunc(egress.CapIndexers)(r)
		if err != nil || proxy == nil || proxy.Hostname() != want {
			t.Fatalf("proxy for %s = %v, %v; want %s", r.URL.Hostname(), proxy, err, want)
		}
		body := "{}"
		if r.Method == http.MethodGet {
			body = "{\"blocklist\":1}\n"
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	for _, endpoint := range []string{operatorURL, ownerURL} {
		s.fetchList(t.Context(), endpoint, subscription{})
		if !s.post(t.Context(), endpoint, "/lookup", nil, nil) {
			t.Fatal("hub request failed")
		}
	}
	if calls != 4 {
		t.Fatalf("expected four requests, got %d", calls)
	}
}
