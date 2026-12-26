package usenet

import (
	"context"
	"errors"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestCappedDouble(t *testing.T) {
	maxD := time.Duration(math.MaxInt64)
	for _, tc := range []struct {
		name      string
		d, lo, hi time.Duration
		want      time.Duration
	}{
		{"below lo clamps to lo", 10 * time.Millisecond, 100 * time.Millisecond, 400 * time.Millisecond, 100 * time.Millisecond},
		{"normal double", 150 * time.Millisecond, 100 * time.Millisecond, 400 * time.Millisecond, 300 * time.Millisecond},
		{"healthy conn range", time.Second, time.Second, 2 * time.Minute, 2 * time.Second},
		{"healthy auth range", 3 * time.Hour, 15 * time.Minute, 6 * time.Hour, 6 * time.Hour},
		{"non-power-of-two cap", 200 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond, 300 * time.Millisecond},
		{"non-power-of-two below cap", 140 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond, 280 * time.Millisecond},
		{"over half cap", 250 * time.Millisecond, 100 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond},
		{"already over cap", 500 * time.Millisecond, 100 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond},
		{"lo equals hi", 100 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond},
		{"lo over hi collapses to hi", 100 * time.Millisecond, 500 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond},
		{"near max no wrap", maxD - 1, time.Second, maxD, maxD},
		{"over half near max", maxD/2 + 1, time.Second, maxD, maxD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cappedDouble(tc.d, tc.lo, tc.hi); got != tc.want {
				t.Fatalf("cappedDouble(%v, %v, %v) = %v, want %v", tc.d, tc.lo, tc.hi, got, tc.want)
			}
		})
	}

	now := time.Unix(1_800_000_000, 0)
	b := newBreaker(100*time.Millisecond, 400*time.Millisecond, 1, func() time.Time { return now })
	for i, want := range []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond} {
		if got := b.connFailure(errors.New("boom")); got != want {
			t.Fatalf("connFailure %d = %v, want %v", i+1, got, want)
		}
	}

	p := &pool{o: &Options{BackoffMin: 100 * time.Millisecond, BackoffMax: 400 * time.Millisecond}}
	for _, tc := range []struct {
		fails int
		base  time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{4, 400 * time.Millisecond},
	} {
		if got := p.warmBackoff(tc.fails); got < tc.base || got >= tc.base*5/4 {
			t.Fatalf("warmBackoff(%d) = %v, want in [%v, %v)", tc.fails, got, tc.base, tc.base*5/4)
		}
	}
}

func TestBreakerAuthBackoffDoublesToCap(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := newBreaker(time.Second, time.Minute, 1, func() time.Time { return now })
	errAuth := errors.New("481")
	want := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if i == 0 {
			if d := b.authFailure(errAuth); d != w {
				t.Fatalf("first failure backoff %v, want %v", d, w)
			}
			// A concurrent dial failing too must not grow the backoff.
			if d := b.authFailure(errAuth); d != w {
				t.Fatalf("concurrent failure backoff %v, want %v", d, w)
			}
			continue
		}
		if b.authProbeDue() {
			t.Fatalf("probe %d due before its backoff elapsed", i)
		}
		now = now.Add(want[i-1])
		if !b.authProbeDue() {
			t.Fatalf("probe %d not due after %v", i, want[i-1])
		}
		if b.authProbeDue() {
			t.Fatal("second concurrent probe claimed")
		}
		if err := b.allow(); !errors.Is(err, ErrProviderDisabled) {
			t.Fatalf("requests allowed while probing: %v", err)
		}
		if d := b.authFailure(errAuth); d != w {
			t.Fatalf("probe %d failure backoff %v, want %v", i, d, w)
		}
	}
	if st, until, _, _ := b.state(); st != StateAuthFail || !until.Equal(now.Add(6*time.Hour)) {
		t.Fatalf("state %q until %v", st, until)
	}

	// An inconclusive probe retries after the minimum without growing.
	now = now.Add(6 * time.Hour)
	b.authProbeDue()
	b.authProbeInconclusive(errors.New("dial: connection refused"))
	if _, until, _, _ := b.state(); !until.Equal(now.Add(15 * time.Minute)) {
		t.Fatalf("inconclusive retry at %v", until)
	}

	now = now.Add(15 * time.Minute)
	if !b.authProbeDue() {
		t.Fatal("probe not due after inconclusive retry delay")
	}
	b.authRecovered()
	if err := b.allow(); err != nil {
		t.Fatalf("not re-enabled: %v", err)
	}
	// The next failure starts the ladder again.
	if d := b.authFailure(errAuth); d != 15*time.Minute {
		t.Fatalf("backoff after recovery %v", d)
	}
}

// A provider let back in by its login probe reports the change, as a lockout
// does, so work waiting for the lockout to clear can resume.
func TestBreakerAuthRecoveryReportsTheChange(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := newBreaker(time.Second, time.Minute, 1, func() time.Time { return now })
	changes := 0
	b.onChange = func() { changes++ }
	b.authFailure(errors.New("481"))
	if b.authDisabled() == nil || changes != 1 {
		t.Fatalf("lockout: disabled %v, %d changes", b.authDisabled(), changes)
	}
	now = now.Add(15 * time.Minute)
	if !b.authProbeDue() {
		t.Fatal("probe not due")
	}
	b.authRecovered()
	if b.authDisabled() != nil || changes != 2 {
		t.Fatalf("recovery: disabled %v, %d changes", b.authDisabled(), changes)
	}
}

func TestTransientAuthOutageSelfHeals(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "u", Password: "right"})
	addSeg(t, s, "a@x", []byte("data"))
	p := s.Provider("p", 2)
	f := newFetcher(t, []config.UsenetProvider{p}, Options{
		AuthRetryMin: 100 * time.Millisecond, AuthRetryMax: time.Second,
		KeepAlive: 100 * time.Millisecond, MinIdle: -1,
	})
	// The provider's auth backend rejects valid credentials for a while.
	s.SetCredentials("u", "rotating")
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err == nil {
		t.Fatal("body served during auth outage")
	}
	if st := statsFor(f, "p"); st.State != StateAuthFail {
		t.Fatalf("state %q, want %q", st.State, StateAuthFail)
	}
	// Still failing: probes keep it disabled.
	time.Sleep(300 * time.Millisecond)
	if st := statsFor(f, "p"); st.State != StateAuthFail {
		t.Fatalf("state %q during outage", st.State)
	}
	if s.Stats().AuthFailures < 2 {
		t.Fatalf("auth failures %d: provider was not re-probed", s.Stats().AuthFailures)
	}
	s.SetCredentials("u", "right")
	deadline := time.Now().Add(10 * time.Second)
	for statsFor(f, "p").State != StateOK {
		if time.Now().After(deadline) {
			t.Fatalf("provider never re-enabled: %+v", statsFor(f, "p"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err != nil || string(got) != "data" {
		t.Fatalf("after recovery: %q %v", got, err)
	}
}

func TestDeadProviderRemainsInBackoffUntilReachable(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	var dnsFail atomic.Bool
	dnsFail.Store(true)
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dnsFail.Load() {
			return nil, &net.OpError{
				Op:  "dial",
				Net: network,
				Err: &net.DNSError{Err: "no such host", Name: "news.placeholder.invalid", IsNotFound: true},
			}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	p := s.Provider("dead", 2)
	f := newFetcher(t, []config.UsenetProvider{p}, Options{
		DialContext:   dialer,
		BackoffMin:    40 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		FailThreshold: 2,
		KeepAlive:     100 * time.Millisecond,
		MinIdle:       1,
	})
	deadline := time.Now().Add(2 * time.Second)
	for statsFor(f, "dead").RedialFailures == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("background warm dial never failed: %+v", statsFor(f, "dead"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Even after a single background dial failure (below FailThreshold) and
	// after BackoffMin has elapsed, the provider must remain in StateBackoff
	// rather than reverting to StateOK between janitor sweeps.
	time.Sleep(120 * time.Millisecond)
	st := statsFor(f, "dead")
	if st.State != StateBackoff {
		t.Fatalf("dead provider reported %q, want %q: %+v", st.State, StateBackoff, st)
	}
	if !strings.Contains(st.LastError, "no such host") {
		t.Fatalf("lastError = %q, want DNS failure", st.LastError)
	}

	// Once the host resolves and accepts connections, background warming clears
	// the connect failure and returns the provider to StateOK.
	dnsFail.Store(false)
	deadline = time.Now().Add(2 * time.Second)
	for statsFor(f, "dead").State != StateOK {
		if time.Now().After(deadline) {
			t.Fatalf("provider did not recover after DNS healed: %+v", statsFor(f, "dead"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
