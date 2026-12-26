package debrid

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func readAccountFixture(kind string, now func() time.Time, transport roundTripFunc) Provider {
	o := ProviderOptions{BaseURL: "https://provider.invalid", Now: now, HTTPClient: &http.Client{Transport: transport}, paces: &accountPaces{}}
	if kind == "torbox" {
		return newTorBox(testKey, o)
	}
	return newOffcloud(testKey, o)
}

func accountReply(r *http.Request, status int, retry string) (*http.Response, error) {
	body := `{"user_id":"owner","is_premium":true}`
	if r.URL.Path == "/user/me" {
		body = `{"success":true,"data":{"email":"owner","plan":2}}`
	}
	if r.URL.Path == "/torrents/mylist" {
		body = `{"success":true,"data":[]}`
	}
	if status == 429 {
		body = `{"success":false,"error":"RATE_LIMITED"}`
	}
	h := http.Header{}
	if retry != "" {
		h.Set("Retry-After", retry)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestAccountPlaybackParity(t *testing.T) {
	for _, kind := range []string{"torbox", "offcloud"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			status := 200
			p := readAccountFixture(kind, func() time.Time { return now }, func(r *http.Request) (*http.Response, error) { return accountReply(r, status, "120") })
			play := core.WithExplicitPlay(context.Background())
			for range 126 {
				if a, err := p.Account(play); err != nil || a.User != "owner" || !a.Premium {
					t.Fatal(a, err)
				}
			}
			status = 429
			if _, err := p.Account(play); !errors.Is(err, ErrRateLimited) {
				t.Fatal(err)
			}
			status = 200
			if _, err := p.Account(play); !core.SourceRetryAt(err).Equal(now.Add(120 * time.Second)) {
				t.Fatal(err)
			}
			now = now.Add(120 * time.Second)
			if a, err := p.Account(play); err != nil || a.User != "owner" || !a.Premium {
				t.Fatal(a, err)
			}
		})
	}
}
