package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderReleaseCooldown(t *testing.T) {
	var taps tapRegistry
	now := time.Unix(100, 0)
	taps.noteProviderRelease("provider/login/primary", false, now)
	for _, tc := range []struct {
		account string
		limit   int
		want    time.Time
	}{
		{"provider/login/primary", 1, now.Add(providerReleaseGrace)},
		{"provider/login/primary", 2, time.Time{}},
		{"provider/login/backup", 1, time.Time{}},
	} {
		if got := taps.providerReleaseAt(tc.account, tc.limit, now); !got.Equal(tc.want) {
			t.Errorf("release for %s with limit %d = %v, want %v", tc.account, tc.limit, got, tc.want)
		}
	}
	taps.noteProviderRelease("provider/login/primary", true, now)
	nextClose := now.Add(time.Second)
	taps.noteProviderRelease("provider/login/primary", false, nextClose)
	if got, want := taps.providerReleaseAt("provider/login/primary", 0, nextClose), nextClose.Add(providerReleaseGrace); !got.Equal(want) {
		t.Fatalf("release after HTTP 509 = %v, want %v", got, want)
	}
}

func TestAdmissionRetriesProvider509OnSameInput(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(509)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	g := &inputGrant{source: "provider", origin: up.URL, headers: http.Header{}}
	g.admitting.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := s.fetchTap(ctx, cancel, g, up.URL, &http.Request{})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || requests.Load() != 2 {
		t.Fatalf("got HTTP %d after %d requests, want HTTP 200 after two requests", res.StatusCode, requests.Load())
	}
}

func TestProviderRefusalEpisodeHasHardCeiling(t *testing.T) {
	for _, status := range []int{403, 509} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var count atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { count.Add(1); w.WriteHeader(status) }))
			defer up.Close()
			s := testService(t, Options{HTTPClient: up.Client()})
			g := &inputGrant{origin: up.URL, headers: http.Header{}}
			for range 40 {
				ctx, cancel := context.WithCancel(context.Background())
				res, _ := s.relayFetch(ctx, cancel, g, up.URL, &http.Request{Header: http.Header{}})
				if res != nil {
					res.Body.Close()
				}
				cancel()
			}
			if count.Load() != 28 {
				t.Fatalf("provider saw %d requests", count.Load())
			}
		})
	}
}
