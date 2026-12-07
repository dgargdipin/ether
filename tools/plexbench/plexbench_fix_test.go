package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOriginScopedRedirectStripsTokenCrossOrigin(t *testing.T) {
	var otherToken, otherQueryToken, otherReferer string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherToken = r.Header.Get("X-Plex-Token")
		otherQueryToken = r.URL.Query().Get("X-Plex-Token")
		otherReferer = r.Header.Get("Referer")
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	var sameToken string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			http.Redirect(w, r, other.URL+"/x?X-Plex-Token=secret&keep=1", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/landed", http.StatusFound)
		case "/landed":
			sameToken = r.Header.Get("X-Plex-Token")
		}
	}))
	defer origin.Close()

	client := &http.Client{CheckRedirect: originScopedRedirect(origin.URL)}
	cfg := benchConfig{BaseURL: origin.URL, Token: "secret", Timeout: 5 * time.Second}

	req, _ := plexRequest(context.Background(), cfg, "s", "/cross")
	req.URL.RawQuery = "X-Plex-Token=secret"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if otherToken != "" || otherQueryToken != "" || otherReferer != "" {
		t.Fatalf("token leaked cross-origin: header=%q query=%q referer=%q", otherToken, otherQueryToken, otherReferer)
	}

	req, _ = plexRequest(context.Background(), cfg, "s", "/same")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if sameToken != "secret" {
		t.Fatalf("token dropped on same-origin redirect: %q", sameToken)
	}
}

func TestSameOriginDefaultPorts(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://h", "https://h:443/x", true},
		{"https://h", "http://h/x", false},
		{"http://h:80", "http://h/x", true},
		{"http://h:8080", "http://h:9090", false},
		{"http://a", "http://b", false},
	}
	for _, c := range cases {
		ua, _ := url.Parse(c.a)
		ub, _ := url.Parse(c.b)
		if got := sameOrigin(ua, ub); got != c.want {
			t.Errorf("sameOrigin(%s,%s)=%v want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestPlexRequestRejectsNonPathPartKey(t *testing.T) {
	cfg := benchConfig{BaseURL: "https://plex.example", Token: "secret"}
	if _, err := plexRequest(context.Background(), cfg, "s", "@other.example/media"); err == nil {
		t.Fatal("a malformed part key must not change the request origin")
	}
}

func TestVerifyRangeResponse(t *testing.T) {
	cases := []struct {
		name   string
		status int
		cr     string
		start  int64
		end    int64
		got    int64
		ok     bool
	}{
		{"valid", 206, "bytes 100-199/1000", 100, 199, 100, true},
		{"clamped at EOF", 206, "bytes 900-999/1000", 900, 1099, 100, true},
		{"ignored range 200", 200, "", 100, 199, 1000, false},
		{"missing header", 206, "", 100, 199, 100, false},
		{"wrong start", 206, "bytes 0-99/1000", 100, 199, 100, false},
		{"past end", 206, "bytes 100-299/1000", 100, 199, 200, false},
		{"short non-EOF range", 206, "bytes 100-100/1000", 100, 199, 1, false},
		{"short range reaching EOF", 206, "bytes 950-999/1000", 950, 1049, 50, true},
		{"short range unknown size", 206, "bytes 100-150/*", 100, 199, 51, false},
		{"short body", 206, "bytes 100-199/1000", 100, 199, 50, false},
		{"garbage", 206, "bytes x-y/z", 100, 199, 100, false},
	}
	for _, c := range cases {
		err := verifyRangeResponse(c.status, c.cr, c.start, c.end, c.got)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestRangeReadRejectsServerIgnoringRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 1000))) // 200, no Content-Range
	}))
	defer srv.Close()
	cfg := benchConfig{BaseURL: srv.URL, Token: "t", Timeout: 5 * time.Second}
	_, _, _, status, err := rangeRead(context.Background(), srv.Client(), cfg, "s", "/f", 0, 99)
	if err == nil || status != http.StatusOK {
		t.Fatalf("want error for 200 response, got status=%d err=%v", status, err)
	}
}

func TestAggregateSeekPercentileUsesIndividualSeeks(t *testing.T) {
	// Per-stream medians would be 10, 10, 10 (p95 = 10); the one slow seek
	// must still show up in the aggregate p95/p50 inputs.
	streams := []streamReport{
		{Passed: true, SeeksOK: 3, SeekLatenciesMS: []float64{10, 10, 10}},
		{Passed: true, SeeksOK: 3, SeekLatenciesMS: []float64{10, 10, 5000}},
		{Passed: true, SeeksOK: 3, SeekLatenciesMS: []float64{10, 10, 10}},
	}
	sum := aggregateSummary(benchConfig{}, time.Now(), time.Now().Add(time.Second), streams)
	if sum.SeekP95MS == nil || *sum.SeekP95MS != 5000 {
		t.Fatalf("SeekP95MS = %v, want 5000", seekMetric(sum.SeekP95MS))
	}
	if sum.SeekP50MS == nil || *sum.SeekP50MS != 10 {
		t.Fatalf("SeekP50MS = %v, want 10", seekMetric(sum.SeekP50MS))
	}
}

func TestDiscoverPlayableKeysIsBoundedAndPaged(t *testing.T) {
	var pages [][2]int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"Movies","type":"movie"}]}}`))
		case "/library/sections/1/all":
			var start, size int
			fmt.Sscanf(r.URL.Query().Get("X-Plex-Container-Start"), "%d", &start)
			fmt.Sscanf(r.URL.Query().Get("X-Plex-Container-Size"), "%d", &size)
			pages = append(pages, [2]int{start, size})
			var items []string
			for i := start; i < start+size && i < 1000; i++ {
				if i < 50 {
					items = append(items, `{"type":"movie"}`)
					continue
				}
				items = append(items, fmt.Sprintf(`{"ratingKey":"%d","type":"movie"}`, i))
			}
			fmt.Fprintf(w, `{"MediaContainer":{"totalSize":1000,"Metadata":[%s]}}`, strings.Join(items, ","))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := benchConfig{BaseURL: srv.URL, Token: "t", Timeout: 5 * time.Second, DiscoverLimit: 57}
	keys, err := discoverPlayableKeys(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 7 {
		t.Fatalf("got %d keys, want 7", len(keys))
	}
	if len(pages) != 2 || pages[0] != [2]int{0, 50} || pages[1] != [2]int{50, 7} {
		t.Fatalf("discovery pages (start, size) = %v, want [[0 50] [50 7]]", pages)
	}
}

func TestDiscoverTVRequiresExplicitRatingKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/sections" {
			t.Errorf("unexpected TV discovery request %s", r.URL.String())
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"2","title":"TV","type":"show"}]}}`))
	}))
	defer srv.Close()
	for _, section := range []string{"TV", ""} {
		cfg := benchConfig{BaseURL: srv.URL, Section: section, Timeout: 5 * time.Second}
		keys, err := discoverPlayableKeys(context.Background(), srv.Client(), cfg)
		if len(keys) != 0 || err == nil || !strings.Contains(err.Error(), "-rating-keys") {
			t.Fatalf("section %q returned keys %v and error %v, want guidance to use -rating-keys", section, keys, err)
		}
	}
}
