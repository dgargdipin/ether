package frontend

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestReleaseMessaging(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	date := now.AddDate(0, 0, 20)
	title := Title{Type: TypeMovie, Title: "Wicked: For Good", Summary: "The story continues.", Released: date}
	host := &Host{}
	summary, future := host.ReleaseSummary(t.Context(), title, now)
	if summary != "Coming 21 Nov 2026 · not playable yet\n\nThe story continues." || !future.Equal(date) {
		t.Fatalf("future release = %q, %v", summary, future)
	}
	err := fmt.Errorf("plan: %w", &UnreleasedError{Title: title.Title, Date: date})
	code, status, message := PlaybackSourceProblem(err, "fr-CA")
	if code != "title_unreleased" || status != http.StatusConflict || message != "Wicked: For Good ne sort que le 21/11/2026" {
		t.Fatalf("playback error = %q, %d, %q", code, status, message)
	}

	title.HomeReleaseChecked, title.HomeReleased = true, now.AddDate(0, 0, -1)
	summary, future = host.ReleaseSummary(t.Context(), title, now)
	if summary != title.Summary || !future.IsZero() {
		t.Fatalf("existing release = %q, %v", summary, future)
	}

	host.AwaitingDigitalRelease = func(context.Context, Title) bool { return true }
	title.Released, title.HomeReleased = now.AddDate(0, 0, -1), date
	summary, future = host.ReleaseSummary(t.Context(), title, now)
	if summary != "Expected for home viewing on 21 Nov 2026 · No playable release confirmed yet\n\nThe story continues." || !future.IsZero() {
		t.Fatalf("digital forecast = %q, %v", summary, future)
	}
}
