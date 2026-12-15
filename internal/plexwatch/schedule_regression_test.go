package plexwatch

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestDiscoverPassDeadlineRecordsBackoff(t *testing.T) {
	h := newHarness(t, 42)
	h.connect(t, 2, 42, 2)
	ctx := context.Background()
	acct, err := h.svc.requireMatch(ctx, 2, 42)
	if err != nil {
		t.Fatal(err)
	}
	status, err := h.svc.schedulePassWithTimeout(ctx, acct, 0)
	if !errors.Is(err, context.DeadlineExceeded) || status.Problem != "network" {
		t.Fatalf("deadline status = %+v, %v", status, err)
	}
	var lease, next, allowed int64
	var failures int
	err = h.db.QueryRow(`SELECT import_lease,import_failures,next_import,next_allowed FROM plexwatch_account WHERE user_id=2`).
		Scan(&lease, &failures, &next, &allowed)
	if err != nil || lease != 0 || failures != 1 || allowed != h.clock.Now().Add(time.Minute).UnixNano() || next < allowed {
		t.Fatalf("deadline persisted: lease=%d failures=%d next=%d allowed=%d err=%v", lease, failures, next, allowed, err)
	}
}

type discoverRoundTripFunc func(*http.Request) (*http.Response, error)

func (f discoverRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDiscoverPassDeadlinePreservesRevocation(t *testing.T) {
	h := newHarness(t, 42)
	h.connect(t, 2, 42, 2)
	ctx := context.Background()
	acct, err := h.svc.requireMatch(ctx, 2, 42)
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		var importDone <-chan struct{}
		h.svc.client.http = &http.Client{Transport: discoverRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			importDone = r.Context().Done()
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		})}
		// Let the pass deadline expire after the revocation commits.
		h.svc.onTokenExpired = func(int64, string) { <-importDone }

		status, err := h.svc.schedulePassWithTimeout(ctx, acct, time.Minute)
		if !errors.Is(err, ErrRevoked) || !status.NeedsReconnect {
			t.Fatalf("revocation at deadline = reconnect %v, error %v", status.NeedsReconnect, err)
		}
		var problem string
		if err := h.db.QueryRow("SELECT import_problem FROM plexwatch_account WHERE user_id=?", acct.userID).Scan(&problem); err != nil || problem != "token" {
			t.Fatalf("persisted import problem = %q, %v", problem, err)
		}
	})
}

func TestStepAsideStatusReportsLastScanOutcome(t *testing.T) {
	for _, tc := range []struct {
		capped bool
		want   string
	}{{true, StepAsideStateMatching}, {false, StepAsideStateComplete}} {
		if got := stepAsideStateFrom(1, tc.capped, 0, ""); got != tc.want {
			t.Fatalf("capped=%v: state=%s, want %s", tc.capped, got, tc.want)
		}
	}
}
