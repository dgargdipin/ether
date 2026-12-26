package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/store"
)

// deliveryPayload pairs one outbound message with the queue rows it represents.
type deliveryPayload struct {
	event Event
	ids   []int64
}

func (s *Service) sendDelivery(ctx context.Context, c Channel, payload deliveryPayload) (DeliverResult, error, error) {
	result := DeliverResult{ChannelID: c.ID, Status: "sent"}
	sendErr := s.deliver(ctx, c, payload.event)
	if sendErr != nil {
		result.Status, result.Error = "failed", sendErr.Error()
	}
	args := []any{result.Status, result.Error, s.opts.NodeID}
	for _, id := range payload.ids {
		args = append(args, id)
	}
	ids := strings.Repeat("?,", len(payload.ids)-1) + "?"
	_, err := store.WorkDB(ctx, s.db).ExecContext(ctx, `UPDATE notify_queue SET status=?,error=? WHERE status='sending' AND claimed_by=? AND id IN (`+ids+`)`, args...)
	return result, sendErr, err
}

// renderDelivery takes the longest prefix that fits in one send. A single
// event uses its usual transport rendering, including any single-event limit.
func renderDelivery(kind ChannelKind, events []Event) (Event, int) {
	if len(events) == 0 {
		return Event{}, 0
	}
	event, count := events[0], 1
	if len(events) == 1 || needsIndividualDelivery(kind.ID, event) {
		return event, count
	}
	parts := []string{digestEntry(kind.ID, event)}
	digest := Event{Kind: event.Kind, At: event.At}
	digest.PlaybackFailures = appendPlaybackFailures(nil, event)
	for i := 1; i < len(events); i++ {
		member := events[i]
		if needsIndividualDelivery(kind.ID, member) {
			break
		}
		if member.Kind != digest.Kind {
			digest.Kind = "digest"
		}
		parts = append(parts, digestEntry(kind.ID, member))
		digest.Title = fmt.Sprintf("Ether digest: %d events", i+1)
		digest.Message = strings.Join(parts, "\n")
		digest.Members = events[:i+1]
		digest.PlaybackFailures = appendPlaybackFailures(digest.PlaybackFailures, member)
		if !digestFits(kind, digest) {
			break
		}
		event, count = digest, i+1
	}
	return event, count
}

func appendPlaybackFailures(failures []*PlaybackFailure, e Event) []*PlaybackFailure {
	if e.PlaybackFailure != nil {
		failures = append(failures, e.PlaybackFailure)
	}
	return append(failures, e.PlaybackFailures...)
}

func digestEntry(kind string, e Event) string {
	entry := e.Title + ": " + e.Message
	// These destinations can display each link as part of the message.
	switch kind {
	case "discord", "slack", "telegram", "smtp", "webhook", "mqtt":
		if link := safeHTTPURL(e.LinkURL); link != "" {
			entry += "\n" + link
		}
	}
	return entry
}

func needsIndividualDelivery(kind string, e Event) bool {
	switch kind {
	case "smtp":
		return e.HTML != ""
	case "discord", "slack":
		return hasRichEmbed(e)
	case "gotify", "pushover":
		return e.Priority != 0 || safeHTTPURL(e.LinkURL) != ""
	case "ntfy":
		return e.Priority != 0 || safeHTTPURL(e.LinkURL) != "" || safeHTTPURL(e.PosterURL) != ""
	}
	return false
}

func digestFits(kind ChannelKind, e Event) bool {
	text := e.Message
	switch kind.ID {
	case "discord", "slack", "telegram":
		// A digest uses the plain-text format and has no envelope link.
		text = e.Title + "\n" + text
	case "mqtt":
		raw, err := json.Marshal(e)
		return err == nil && len(raw) <= mqttMaxPayloadBytes
	case "ntfy":
		return len(text) <= ntfyDigestBytes
	}
	return kind.MaxLength <= 0 || utf8.RuneCountInString(text) <= kind.MaxLength
}
