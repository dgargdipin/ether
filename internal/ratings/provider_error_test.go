package ratings

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestProviderResponseRetry(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	nextDay := nextQuotaDay(now)
	for _, tc := range []struct {
		name, provider string
		status         int
		body           string
		header         http.Header
		code           ProviderErrorCode
		retry          time.Time
	}{
		{"OMDb quota on 401", "omdb", 401, `{"Response":"False","Error":"Request limit reached!"}`, nil, ProviderDailyLimit, nextDay},
		{"OMDb wrong key on 401", "omdb", 401, `{"Response":"False","Error":"Invalid API key!"}`, nil, ProviderKeyRejected, time.Time{}},
		{"MDBList daily quota", "mdblist", 429, `{"error":"Daily API limit exceeded!"}`, nil, ProviderDailyLimit, nextDay},
		{"MDBList quota headers", "mdblist", 429, "", http.Header{"X-Ratelimit-Remaining": {"0"}}, ProviderDailyLimit, nextDay},
		{"429 retry seconds", "mdblist", 429, "", http.Header{"Retry-After": {"60"}}, ProviderSlowDown, now.Add(time.Minute)},
		{"429 retry date", "mdblist", 429, "", http.Header{"Retry-After": {now.Add(time.Hour).Format(http.TimeFormat)}}, ProviderSlowDown, now.Add(time.Hour)},
		{"429 no headers", "omdb", 429, "", nil, ProviderSlowDown, now.Add(retryDelay)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := providerResponseError(tc.provider, &http.Response{StatusCode: tc.status, Header: tc.header}, []byte(tc.body), now)
			if got == nil || got.Code != tc.code || !got.RetryAt.Equal(tc.retry) {
				t.Fatalf("got %+v, want %s at %v", got, tc.code, tc.retry)
			}
		})
	}
}

type quotaTransport func(*http.Request) (*http.Response, error)

func (f quotaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMDBListUsesProviderAllowance(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	reset := now.Add(90 * time.Minute)
	const lastLookup = 1001
	calls := 0
	client := &http.Client{Transport: quotaTransport(func(*http.Request) (*http.Response, error) {
		calls++
		remaining := "5000"
		if calls == lastLookup {
			remaining = "0"
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"X-Ratelimit-Limit":     {"10000"},
				"X-Ratelimit-Remaining": {remaining},
				"X-Ratelimit-Reset":     {strconv.FormatInt(reset.Unix(), 10)},
			},
			Body: io.NopCloser(strings.NewReader(`{"ratings":[{"source":"imdb","value":8.2}]}`)),
		}, nil
	})}
	s := New(db, Options{Client: client, Now: func() time.Time { return now }})
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Provider: "mdblist", APIKey: "key", CacheHours: 24}); err != nil {
		t.Fatal(err)
	}
	refresh := func(id int64) ([]Badge, error) {
		return s.Refresh(ctx, &core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}})
	}
	for id := int64(1); id <= lastLookup; id++ {
		if badges, err := refresh(id); err != nil || len(badges) != 1 {
			t.Fatalf("lookup %d: badges=%v, err=%v", id, badges, err)
		}
	}
	_, err = refresh(lastLookup + 1)
	var failure *ProviderError
	if calls != lastLookup || !errors.As(err, &failure) || failure.Code != ProviderDailyLimit || !failure.RetryAt.Equal(reset) {
		t.Fatalf("expected provider's daily pause: calls=%d, err=%v", calls, err)
	}
	now = reset
	if badges, err := refresh(lastLookup + 1); calls != lastLookup+1 || err != nil || len(badges) != 1 {
		t.Fatalf("expected lookup after reset: calls=%d, badges=%v, err=%v", calls, badges, err)
	}
}
