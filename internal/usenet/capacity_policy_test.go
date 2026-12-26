package usenet

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Provider reply vocabulary is independent of the status code: the same
// capacity failure is delivered at greeting, AUTHINFO USER, or AUTHINFO PASS.
func TestProviderCapacityPolicy(t *testing.T) {
	t.Run("reply vocabulary", func(t *testing.T) {
		for _, tc := range []struct {
			code int
			msg  string
			want error
		}{
			{481, "Authentication failed: too many connections", ErrConnectionLimit},
			{481, "Authentication failed: connection limit (10) reached", ErrConnectionLimit},
			{481, "Authentication rejected: max connections exceeded", ErrConnectionLimit},
			{481, "Login failed: account already in use", ErrConnectionLimit},
			{481, "Too many connections for this password", ErrConnectionLimit},
			{502, "Authentication failed: max 20 connections", ErrConnectionLimit},
			{481, "Simultaneous connections limit reached", ErrConnectionLimit},
			{481, "Max allowed connections reached", ErrConnectionLimit},
			{481, "Connection slots are full", ErrConnectionLimit},
			{481, "No more connections allowed", ErrConnectionLimit},
			{481, "Too many active connections", ErrConnectionLimit},
			{482, "Too many open connections", ErrConnectionLimit},
			{481, "Too many user connections", ErrConnectionLimit},
			{482, "No available connections", ErrConnectionLimit},
			{481, "Already connected from another IP address", ErrConnectionLimit},
			{481, "Multiple IP addresses not allowed", ErrConnectionLimit},
			{481, "Maximum IP addresses reached", ErrConnectionLimit},
			{482, "IP address limit exceeded", ErrConnectionLimit},
			{481, "Already connected from a different IP address", ErrConnectionLimit},
			{502, "Connection rate limit: max 10 connections", ErrConnectionLimit},
			{502, "Throttled: connection limit (10) reached", ErrConnectionLimit},
			{502, "Throttled: max 10 connections, retry in 60 seconds", ErrConnectionLimit},
			{400, "Throttled: too many connections", ErrConnectionLimit},
			{481, "Connection rate limit exceeded", ErrServiceUnavailable},
			{502, "Connection limit (10) reached, closing connection", ErrConnectionLimit},
			{502, "Too many connections, closing connection", ErrConnectionLimit},
			{481, "Too many connections, closing connection", ErrConnectionLimit},
			{481, "Authentication failed: connection limit (10) reached, closing connection", ErrConnectionLimit},
			{481, "Account already in use, closing connection", ErrConnectionLimit},
			{481, "Too many login attempts, retry in 60 seconds", ErrServiceUnavailable},
			{502, "Rate limit exceeded", ErrServiceUnavailable},
			{502, "Rate limit exceeded for this credential", ErrServiceUnavailable},
			{481, "Authentication failed: rate limit exceeded", ErrServiceUnavailable},
			{481, "Authentication failed, too many login attempts, retry in 60 seconds", ErrServiceUnavailable},
			{502, "Authentication failed: throttled", ErrServiceUnavailable},
			{481, "Too many connection attempts, retry in 60 seconds", ErrServiceUnavailable},
			{481, "Authentication failed", ErrAuthFailed},
			{502, "Invalid username or password", ErrAuthFailed},
			{481, "Authentication failed, closing connection", ErrAuthFailed},
			{481, "Authentication failed: max 3 attempts per connection", ErrAuthFailed},
			{481, "Too many failed login attempts", ErrAuthFailed},
			{502, "Server busy", ErrServiceUnavailable},
			{502, "Access denied", ErrServiceUnavailable},
			{502, "Temporarily offline", ErrServiceUnavailable},
			{502, "", ErrServiceUnavailable},
			{429, "Too many requests", nil},
			{481, "max number of simultaneous connections", ErrConnectionLimit},
			{481, "max number of simultaneous IP addresses reached", ErrConnectionLimit},
			{481, "Too many connections", ErrConnectionLimit},
			{481, "Maximum number of connections exceeded", ErrConnectionLimit},
			{481, "Connection limit reached", ErrConnectionLimit},
			{481, "Too many simultaneous connections", ErrConnectionLimit},
			{481, "Account ALREADY LOGGED IN", ErrConnectionLimit},
			{481, "Account in use", ErrConnectionLimit},
			{481, "Maximum sessions exceeded", ErrConnectionLimit},
			{481, "Simultaneous sessions exceeded", ErrConnectionLimit},
			{481, "Invalid username or password", ErrAuthFailed},
			{481, "Authentication commands issued out of sequence", ErrAuthFailed},
			{482, "max number of simultaneous connections", ErrConnectionLimit},
			{482, "max number of simultaneous IP addresses reached", ErrConnectionLimit},
			{482, "Too many connections", ErrConnectionLimit},
			{482, "Maximum number of connections exceeded", ErrConnectionLimit},
			{482, "Connection limit reached", ErrConnectionLimit},
			{482, "Too many simultaneous connections", ErrConnectionLimit},
			{482, "Account ALREADY LOGGED IN", ErrConnectionLimit},
			{482, "Account in use", ErrConnectionLimit},
			{482, "Maximum sessions exceeded", ErrConnectionLimit},
			{482, "Simultaneous sessions exceeded", ErrConnectionLimit},
			{482, "Authentication failed", ErrAuthFailed},
			{482, "Invalid username or password", ErrAuthFailed},
			{482, "Authentication commands issued out of sequence", ErrAuthFailed},
			{502, "max number of simultaneous connections", ErrConnectionLimit},
			{502, "max number of simultaneous IP addresses reached", ErrConnectionLimit},
			{502, "Too many connections", ErrConnectionLimit},
			{502, "Maximum number of connections exceeded", ErrConnectionLimit},
			{502, "Connection limit reached", ErrConnectionLimit},
			{502, "Too many simultaneous connections", ErrConnectionLimit},
			{502, "Account ALREADY LOGGED IN", ErrConnectionLimit},
			{502, "Account in use", ErrConnectionLimit},
			{502, "Maximum sessions exceeded", ErrConnectionLimit},
			{502, "Simultaneous sessions exceeded", ErrConnectionLimit},
			{502, "Authentication failed", ErrAuthFailed},
			{502, "Authentication commands issued out of sequence", ErrServiceUnavailable},
			{400, "Service temporarily unavailable", ErrServiceUnavailable},
			{400, "Too busy", ErrServiceUnavailable},
			{400, "Try again later", ErrServiceUnavailable},
			{502, "maintenance", ErrServiceUnavailable},
			{502, "disabled", ErrServiceUnavailable},
			{502, "unavailable", ErrServiceUnavailable},
			{502, "shutting down", ErrServiceUnavailable},
			{502, "offline", ErrServiceUnavailable},
			{502, "Server temporarily offline", ErrServiceUnavailable},
			{502, "Permission denied", ErrServiceUnavailable},
			{502, "Overloaded", ErrServiceUnavailable},
			{502, "Too busy", ErrServiceUnavailable},
			{502, "Account expired", ErrServiceUnavailable},
			{502, "Credential required", ErrServiceUnavailable},
			{502, "Maintenance: retry in 60 seconds", ErrServiceUnavailable},
			{481, "All connections are in use", ErrConnectionLimit},
			{481, "All 50 connections are in use", ErrConnectionLimit},
			{481, "All available connections are in use", ErrConnectionLimit},
			{481, "Concurrent connections exceeded", ErrConnectionLimit},
			{481, "Connections exceeded", ErrConnectionLimit},
			{481, "Connection slots full", ErrConnectionLimit},
			{481, "No connections available", ErrConnectionLimit},
			{481, "Connection quota exceeded", ErrConnectionLimit},
			{481, "User already in use", ErrConnectionLimit},
			{481, "Login in use", ErrConnectionLimit},
			{481, "Too many logins", ErrConnectionLimit},
			{481, "Too many users", ErrConnectionLimit},
			{481, "Too many clients", ErrConnectionLimit},
			{481, "Max logins exceeded", ErrConnectionLimit},
			{481, "Max connections exceeded for username/password", ErrConnectionLimit},
			{481, "Authentication failed: max number of simultaneous IP addresses reached", ErrConnectionLimit},
			{481, "Connections limit reached", ErrConnectionLimit},
			{481, "Max active connections", ErrConnectionLimit},
			{481, "Max user connections", ErrConnectionLimit},
			{481, "You have reached your limit of simultaneous connections", ErrConnectionLimit},
			{481, "Connection quota reached", ErrConnectionLimit},
			{481, "Too many IP addresses", ErrConnectionLimit},
			{482, "Already connected from another IP address", ErrConnectionLimit},
			{502, "Service unavailable: too many connections", ErrConnectionLimit},
			{400, "Service temporarily unavailable - connection limit (20) reached", ErrConnectionLimit},
			{502, "Maintenance: too many connections", ErrConnectionLimit},
			{481, "Retry in 60 seconds", ErrServiceUnavailable},
			{481, "Too many connection attempts", ErrServiceUnavailable},
			{502, "Connection closed", ErrServiceUnavailable},
		} {
			err := &ProtocolError{Cmd: "AUTHINFO PASS", Code: tc.code, Msg: tc.msg}
			if got := err.Unwrap(); got != tc.want {
				t.Errorf("%v: got %v, want %v", err, got, tc.want)
			}
		}
	})
	t.Run("simultaneous IP refusal enters backoff without credential lockout", func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pass"})
		s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd == "AUTHINFO" && arg == "PASS pass" {
				return nntptest.Fault{Code: 481, Text: "max number of simultaneous IP addresses reached"}
			}
			return nntptest.Fault{}
		})
		cfg := s.Provider("p", 4)
		f := newFetcher(t, []config.UsenetProvider{cfg}, Options{
			MinIdle: -1,
			limits:  limitTiming{refusalPause: time.Millisecond, backoffMin: time.Millisecond},
		})
		p := poolFor(t, f, "p")
		_, err := p.get(context.Background(), core.PriorityLive)
		if !errors.Is(err, ErrConnectionLimit) || errors.Is(err, ErrAuthFailed) {
			t.Fatalf("unexpected error classification: %v", err)
		}
		st := p.stats()
		if st.State != StateBackoff || !strings.Contains(st.LastError, "simultaneous IP addresses") {
			t.Fatalf("expected backoff state with IP error, got %+v", st)
		}
	})
	t.Run("connection limit with zero established connections enters backoff", func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pass"})
		s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd == "AUTHINFO" && arg == "PASS pass" {
				return nntptest.Fault{Code: 481, Text: "max number of simultaneous connections"}
			}
			return nntptest.Fault{}
		})
		cfg := s.Provider("p", 4)
		f := newFetcher(t, []config.UsenetProvider{cfg}, Options{
			MinIdle: -1,
			limits:  limitTiming{refusalPause: time.Millisecond, backoffMin: time.Millisecond},
		})
		p := poolFor(t, f, "p")
		_, err := p.get(context.Background(), core.PriorityLive)
		if !errors.Is(err, errAtLimit) || errors.Is(err, ErrAuthFailed) {
			t.Fatalf("unexpected error: %v", err)
		}
		st := p.stats()
		if st.State != StateBackoff || st.LiveConnections != 0 {
			t.Fatalf("expected backoff state when 0 connections can be established, got %+v", st)
		}
	})
	t.Run("shrink and recovery", func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pass"})
		cfg := s.Provider("p", 4)
		f := newFetcher(t, []config.UsenetProvider{cfg}, Options{MinIdle: -1, limits: limitTiming{widen: time.Hour}})
		p := poolFor(t, f, "p")
		ctx := context.Background()
		c, err := p.get(ctx, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd == "AUTHINFO" && arg == "PASS pass" {
				return nntptest.Fault{Code: 481, Text: "max number of simultaneous connections"}
			}
			return nntptest.Fault{}
		})
		if err := p.sem.Acquire(ctx, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
		_, err = p.dialNew(ctx, 0)
		p.sem.Release(core.PriorityLive)
		if !errors.Is(err, errAtLimit) || errors.Is(err, ErrAuthFailed) {
			t.Fatalf("capacity dial: %v", err)
		}
		if st := p.stats(); st.State != StateOK || st.MaxConnections != 1 || !st.LimitLearned {
			t.Fatalf("pool did not keep its working connection: %+v", st)
		}
		p.put(c, core.PriorityLive)
		s.SetFault(nil)
		p.mu.Lock()
		p.widenLocked(time.Now().Add(2 * time.Hour))
		p.mu.Unlock()
		p.applySize()
		c, err = p.get(ctx, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		second, err := p.get(ctx, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		p.put(second, core.PriorityLive)
		p.put(c, core.PriorityLive)
		if st := p.stats(); st.State != StateOK || st.MaxConnections != 2 || st.LiveConnections != 2 {
			t.Fatalf("capacity did not recover: %+v", st)
		}
	})
	t.Run("manual test unlocks saved credentials only", func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pass"})
		cfg := s.Provider("p", 2)
		f := newFetcher(t, []config.UsenetProvider{cfg}, Options{MinIdle: -1})
		p := poolFor(t, f, "p")
		p.brk.authFailure(&ProtocolError{Code: 481, Msg: "authentication failed"})
		// Valid draft credentials for another account must not unlock this one.
		s.SetCredentials("draft", "pass")
		draft := cfg
		draft.Username = "draft"
		if err := f.TestProvider(context.Background(), draft); err != nil {
			t.Fatal(err)
		}
		if p.brk.authDisabled() == nil {
			t.Fatal("testing draft credentials unlocked the saved account")
		}
		s.SetCredentials("user", "pass")
		if err := f.TestProvider(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if p.brk.authDisabled() != nil {
			t.Fatal("manual login did not immediately unlock saved credentials")
		}
	})
	// Preserve the existing adaptive-capacity invariants with jitter enabled.
	t.Run("unknown limit recovery", TestUnknownLimitWidensOnePerInterval)
	t.Run("repeated capacity refusals back off", TestRefusedWidenBacksOffExponentially)
	t.Run("credential retry cadence", TestBreakerAuthBackoffDoublesToCap)
}
