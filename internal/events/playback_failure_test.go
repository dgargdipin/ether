package events

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlaybackFailureReasonFormatsSourceCooldownPlainly(t *testing.T) {
	until := time.Date(2026, 12, 14, 15, 4, 0, 0, time.Local)
	rawErr := fmt.Errorf("Real-Debrid: real-debrid: adds may be temporarily paused for this account: %w: %w",
		errors.New("debrid: transient provider error"),
		&core.DebridThrottleError{Provider: "Real-Debrid", Until: until},
	)
	want := "Real-Debrid asked Ether to slow down until " + until.Local().Format("15:04")

	p := PlaybackSessionFailedPayload{Error: rawErr.Error()}
	p.SetPlaybackFailureReason(rawErr, nil)
	if p.ReasonCode != "source_cooldown" {
		t.Fatalf("ReasonCode = %q, want source_cooldown", p.ReasonCode)
	}
	if p.Reason != want {
		t.Fatalf("Reason = %q, want %q", p.Reason, want)
	}

	outcome := ClassifyAttempt("resolve", rawErr, nil, rawErr.Error())
	if outcome.Code != "source_cooldown" || outcome.Detail != want || !outcome.RetryAt.Equal(until) {
		t.Fatalf("ClassifyAttempt = %+v, want code=source_cooldown detail=%q retryAt=%v", outcome, want, until)
	}
	if strings.Contains(outcome.Detail, "transient provider error") || strings.Contains(outcome.Detail, "real-debrid:") {
		t.Fatalf("internal error chain leaked into outcome detail: %q", outcome.Detail)
	}

	// A throttle error without a deadline keeps the existing download_service_busy wording.
	noUntil := fmt.Errorf("Real-Debrid: %w", &core.DebridThrottleError{Provider: "Real-Debrid"})
	p2 := PlaybackSessionFailedPayload{Error: noUntil.Error()}
	p2.SetPlaybackFailureReason(noUntil, nil)
	if p2.ReasonCode != "download_service_busy" || p2.Reason != "Real-Debrid asked Ether to slow down" {
		t.Fatalf("without deadline: code=%q reason=%q", p2.ReasonCode, p2.Reason)
	}
}

func TestPlaybackFailureReasonForOfflineLocalRoot(t *testing.T) {
	err := errors.Join(core.ErrNoSources, core.ErrLocalRootOffline)
	outcome := ClassifyAttempt("open", err, nil, err.Error())
	if outcome.Code != "local_root_offline" || outcome.Detail != core.LocalRootOfflineMessage || outcome.State != core.AttemptFailed {
		t.Fatalf("local root outage outcome = %+v", outcome)
	}
}
