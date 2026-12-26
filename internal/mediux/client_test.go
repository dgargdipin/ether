package mediux

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRecordedSetsRetainSpecialsAndCollectionMembers(t *testing.T) {
	show, boxset, export := fixture(t, "show-set.json"), fixture(t, "boxset.json"), fixture(t, "show-set.yaml")
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if !exactHost(r.URL, APIHost) || r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			return nil, ErrInput
		}
		switch r.URL.Path {
		case "/show-set/31718":
			return testResponse(200, show), nil
		case "/show-set/31718.yaml":
			return testResponse(200, export), nil
		case "/boxsets/1269":
			return testResponse(200, boxset), nil
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			return nil, ErrInput
		}
	})}, time.Now)
	ctx := t.Context()
	for _, input := range []string{"https://mediux.io/show-set/31718", "https://api.mediux.io/show-set/31718.yaml", export} {
		set, err := client.Import(ctx, input, "")
		if err != nil {
			t.Fatal(err)
		}
		special, card := false, false
		for _, asset := range set.Assets {
			special = special || asset.Kind == SeasonPoster && asset.Target.Season == 0
			card = card || asset.Kind == TitleCard && asset.Target.Season == 0 && asset.Target.Episode == 1
		}
		if !special || !card {
			t.Fatalf("S00 poster=%t, S00E01 title card=%t", special, card)
		}
	}
	box, err := client.Import(ctx, "1269", Boxset)
	if err != nil || len(box.Members) != 1 || len(box.Members[0].Assets) != 1 ||
		box.Members[0].Assets[0].Target.CollectionID != 23456 || box.Members[0].Assets[0].Target.ProviderID != 19576 {
		t.Fatalf("boxset did not preserve collection membership: %+v, %v", box, err)
	}
}

func TestClientRevalidatesAndPausesAfterThrottle(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	data := fixture(t, "show-set.json")
	calls := 0
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if ua := r.UserAgent(); !strings.HasPrefix(ua, "Ether/") {
			t.Errorf("User-Agent = %q", ua)
		}
		if calls == 1 {
			resp := testResponse(200, data)
			resp.Header.Set("ETag", `W/"revision"`)
			return resp, nil
		}
		if r.Header.Get("If-None-Match") != `W/"revision"` {
			t.Errorf("conditional request header = %q", r.Header.Get("If-None-Match"))
		}
		if calls == 2 {
			return testResponse(304, ""), nil
		}
		resp := testResponse(429, "")
		resp.Header.Set("Retry-After", "120")
		return resp, nil
	})}, func() time.Time { return now })
	ref := Ref{Kind: Show, ID: 31718}
	read := func(ctx context.Context) error {
		_, err := client.Set(ctx, ref)
		return err
	}
	for range 2 {
		if err := read(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := read(t.Context()); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	}
	if calls != 3 {
		t.Fatalf("upstream request count = %d, want 3", calls)
	}
}

func TestClientDiscardsNoStoreAndRejectsUnsolicited304(t *testing.T) {
	calls := 0
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if tag := r.Header.Get("If-None-Match"); tag != "" {
			t.Errorf("unexpected validator %q", tag)
		}
		if calls == 1 {
			resp := testResponse(http.StatusOK, `{"data":[]}`)
			resp.Header.Set("ETag", `"private"`)
			resp.Header.Set("Cache-Control", "public, no-store")
			return resp, nil
		}
		return testResponse(http.StatusNotModified, ""), nil
	})}, time.Now)
	if _, err := client.List(t.Context(), Show, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := client.List(t.Context(), Show, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unsolicited 304 returned %v", err)
	}
}

func TestClientThrottleWithoutRetryAfterWaitsTenMinutes(t *testing.T) {
	now := time.Now()
	calls := 0
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return testResponse(http.StatusTooManyRequests, ""), nil
		}
		return testResponse(http.StatusOK, `{"data":[]}`), nil
	})}, func() time.Time { return now })
	if _, err := client.List(t.Context(), Show, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	now = now.Add(9 * time.Minute)
	if _, err := client.List(t.Context(), Show, 2); !errors.Is(err, ErrUnavailable) || calls != 1 {
		t.Fatalf("throttle returned %v after %d requests", err, calls)
	}
	now = now.Add(time.Minute)
	if _, err := client.List(t.Context(), Show, 2); err != nil || calls != 2 {
		t.Fatalf("expired throttle returned %v after %d requests", err, calls)
	}
}

func TestClientSharesOnlyConcurrentRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				resp := testResponse(http.StatusOK, `{"data":[{"id":7,"title":"First"}]}`)
				resp.Header.Set("ETag", `W/"one"`)
				return resp, nil
			}
			if tag := r.Header.Get("If-None-Match"); tag != `W/"one"` {
				t.Errorf("revalidation used %q", tag)
			}
			return testResponse(http.StatusNotModified, ""), nil
		})}, time.Now)
		results := make(chan error, 2)
		read := func() {
			list, err := client.List(t.Context(), Show, 1)
			if err == nil && (len(list) != 1 || list[0].ID != 7) {
				t.Errorf("list = %+v", list)
			}
			results <- err
		}
		go read()
		synctest.Wait()
		go read()
		synctest.Wait()
		if calls != 1 {
			t.Errorf("concurrent list used %d requests", calls)
		}
		close(release)
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		read()
		if err := <-results; err != nil || calls != 2 {
			t.Fatalf("sequential list used %d requests, error %v", calls, err)
		}
	})
}

func TestParseRejectsForeignEndpointsAndUnsafeYAML(t *testing.T) {
	for _, input := range []string{
		"https://mediux.io.evil.test/show-set/1", "http://mediux.io/show-set/1",
		"https://name@api.mediux.io/show-set/1", "https://api.mediux.io:444/show-set/1",
		"https://api.mediux.io/show-set/%31", "/shows/1/sets", "/boxsets/0",
	} {
		if _, err := ParseRef(input, ""); !errors.Is(err, ErrInput) {
			t.Errorf("%q: %v", input, err)
		}
	}
	for _, source := range []string{
		"metadata:\n  X: &a {run_definition: movie}\n  Y: *a",
		"metadata:\n  X: {run_definition: movie, run_definition: show}",
		"metadata:\n  X: {run_definition: movie, url_poster: 'http://localhost/image'}",
		fixture(t, "show-set.yaml") + "\n---\nmetadata: {}",
	} {
		if _, err := ParseYAML([]byte(source)); !errors.Is(err, ErrInput) {
			t.Errorf("unsafe YAML: %v", err)
		}
	}
}

func TestTVDBLookupOnlyAcceptsCanonicalAPIPath(t *testing.T) {
	location := "https://api.mediux.io/shows/37854"
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/shows/tvdb/81797" {
			t.Errorf("followed redirect to %s", r.URL)
			return nil, ErrInput
		}
		resp := testResponse(302, "")
		resp.Header.Set("Location", location)
		return resp, nil
	})}, time.Now)
	id, err := client.ShowIDForTVDB(t.Context(), 81797)
	if err != nil || id != 37854 {
		t.Fatalf("show = %d, %v", id, err)
	}
	location = "https://img.mediux.io/shows/37854"
	if _, err := client.ShowIDForTVDB(t.Context(), 81797); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestMediUXThumbURLsKeepTheGridOnCDNRenditions(t *testing.T) {
	for _, useJPEG := range []bool{true, false} {
		art := Art{ID: "01939ed5-056e-7804-9199-2f2bd6380ffe", JPEG: useJPEG, Extension: "jpg"}
		url, err := art.ImageURL(true)
		if err != nil || url != "https://img.mediux.io/assets/w300/01939ed5-056e-7804-9199-2f2bd6380ffe.avif" {
			t.Fatalf("JPEG export=%t: %q, %v", useJPEG, url, err)
		}
	}
}
