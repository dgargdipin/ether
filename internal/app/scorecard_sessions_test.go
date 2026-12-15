//go:build scorecard && !plexparity

package app

import (
	"context"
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
