package debrid

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepReadWindow(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, kind := range []string{"torbox", "offcloud"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			p := readAccountFixture(kind, func() time.Time { return now }, func(r *http.Request) (*http.Response, error) { return accountReply(r, 200, "") })
			for i := range 125 {
				if tb, ok := p.(*torBox); ok && i >= 80 {
					if i == 80 {
						if _, err := tb.Account(keep); !errors.Is(err, core.ErrWaitingForSlot) {
							t.Errorf("endpoint cap: %v", err)
						}
					}
					if _, err := tb.keepTorrents(keep); err != nil {
						t.Fatal(i, err)
					}
				} else if a, err := p.Account(keep); err != nil || a.User != "owner" {
					t.Fatal(i, a, err)
				}
			}
			var err error
			if tb, ok := p.(*torBox); ok {
				_, err = tb.keepTorrents(keep)
			} else {
				_, err = p.Account(keep)
			}
			if !errors.Is(err, core.ErrWaitingForSlot) || !core.SourceRetryAt(err).Equal(now.Add(time.Minute)) {
				t.Errorf("total cap: %v", err)
			}
			if a, err := p.Account(play); err != nil || a.User != "owner" {
				t.Fatal(a, err)
			}
			now = now.Add(time.Minute)
			if a, err := p.Account(keep); err != nil || a.User != "owner" {
				t.Fatal(a, err)
			}
		})
	}
}

func TestKeepReadPriority(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, kind := range []string{"torbox", "offcloud"} {
		t.Run(kind, func(t *testing.T) {
			for _, first := range []context.Context{keep, play} {
				var p Provider
				active := false
				p = readAccountFixture(kind, time.Now, func(r *http.Request) (*http.Response, error) {
					if !active {
						active = true
						if _, err := p.Account(keep); !errors.Is(err, core.ErrWaitingForSlot) {
							t.Errorf("overlap, Keep first %v: %v", core.KeepWork(first), err)
						}
						if a, err := p.Account(play); err != nil || a.User != "owner" {
							t.Error(a, err)
						}
					}
					return accountReply(r, 200, "")
				})
				if a, err := p.Account(first); err != nil || a.User != "owner" {
					t.Fatal(a, err)
				}
				if a, err := p.Account(keep); err != nil || a.User != "owner" {
					t.Fatal(a, err)
				}
			}
		})
	}
}

func TestKeepReadThrottle(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, tc := range []struct {
		kind, retry string
		seconds     int
	}{
		{"torbox", "", 61}, {"offcloud", "", 60}, {"torbox", "600", 600}, {"offcloud", "120", 120},
	} {
		t.Run(tc.kind+tc.retry, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			status := 429
			p := readAccountFixture(tc.kind, func() time.Time { return now }, func(r *http.Request) (*http.Response, error) { return accountReply(r, status, tc.retry) })
			if _, err := p.Account(keep); !errors.Is(err, ErrRateLimited) {
				t.Fatal(err)
			}
			status = 200
			if a, err := p.Account(play); err != nil || a.User != "owner" {
				t.Errorf("Play after Keep: %v %v", a, err)
			}
			until := now.Add(time.Duration(tc.seconds) * time.Second)
			if _, err := p.Account(keep); !core.SourceRetryAt(err).Equal(until) {
				t.Errorf("want pause until %v, got %v", until, err)
			}
			now = until
			if a, err := p.Account(keep); err != nil || a.User != "owner" || !a.Premium {
				t.Fatal(a, err)
			}
		})
	}
}
