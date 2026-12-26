//go:build scorecard && !plexparity

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestScorecardSessionFailureReportsOnlySanitizedStage(t *testing.T) {
	logs := admin.NewLogBuffer(10)
	a := &App{logs: logs, log: slog.New(logs.Handler())}
	fake := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{}, fmt.Errorf("secret-token /private/path: %w", core.ErrNotAvailable)
	}}
	_, err := scorecardSessions(a, fake).Plan(context.Background(), frontend.PlanRequest{})
	if err == nil {
		t.Fatal("failure lost")
	}
	events := scorecardEvents(logs.Entries(10, "", ""))
	if len(events) != 1 || events[0].Stage != "plan" || events[0].Category != "not_available" {
		t.Fatalf("wrong diagnostic: %+v", events)
	}
}

type scorecardFakeSessions = frontendtest.Sessions

type scorecardAdaptiveGate struct{ scorecardFakeSessions }

func (scorecardAdaptiveGate) AdaptiveHLSUnavailable(context.Context, frontend.SessionAccess, string) (string, error) {
	return "dynamic_range_unavailable", nil
}

func TestScorecardSessionsForwardAdaptiveCheck(t *testing.T) {
	type check interface {
		AdaptiveHLSUnavailable(context.Context, frontend.SessionAccess, string) (string, error)
	}
	wrapped, ok := scorecardSessions(&App{}, scorecardAdaptiveGate{}).(check)
	if !ok {
		t.Fatal("the scorecard wrapper hides the adaptive check")
	}
	if reason, err := wrapped.AdaptiveHLSUnavailable(context.Background(), frontend.SessionAccess{}, "s"); err != nil || reason != "dynamic_range_unavailable" {
		t.Fatalf("forwarded check: %q %v", reason, err)
	}
	if _, err := scorecardSessions(&App{}, frontendtest.Sessions{}).(check).AdaptiveHLSUnavailable(context.Background(), frontend.SessionAccess{}, "s"); err == nil {
		t.Fatal("a session service without the check vouched for adaptive HLS")
	}
}

type scorecardKindRuntime struct {
	scorecardFakeSessions
	frontend.SessionRuntime
	open func(context.Context, *core.Viewer, core.RatingKey) (context.Context, error)
}

func (r scorecardKindRuntime) AwaitKindSource(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (context.Context, error) {
	return r.open(ctx, viewer, key)
}

func TestScorecardSessionsForwardKindSource(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	viewer := &core.Viewer{ID: 42}
	key := core.MovieKey(198)
	underlying := scorecardKindRuntime{open: func(got context.Context, v *core.Viewer, k core.RatingKey) (context.Context, error) {
		if got != t.Context() || v != viewer || k != key {
			t.Fatal("scorecard changed the kind source request")
		}
		return ctx, nil
	}}
	wrapped := scorecardSessions(&App{}, underlying).(frontend.SessionRuntime)
	if opened, err := wrapped.AwaitKindSource(t.Context(), viewer, key); opened != ctx || err != nil {
		t.Fatalf("wrapped kind source returned %v, %v", opened, err)
	}
	withoutRuntime := scorecardSessions(&App{}, frontendtest.Sessions{}).(frontend.SessionRuntime)
	if _, err := withoutRuntime.AwaitKindSource(ctx, viewer, key); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("missing kind source runtime returned %v", err)
	}
}
