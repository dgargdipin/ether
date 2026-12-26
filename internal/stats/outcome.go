package stats

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Attempt evidence is stored in stats_plays. played records a start request,
// pictured records the start signal, and watched_ms records measured progress.
// Byte counts can also include a partial response before a start failure.
const (
	confirmedDelivery = "(pictured=1 OR bytes>0)"
	advancedPlayback  = "(watched_ms>0 OR completed=1)"
	adapterDelivery   = "(substr(client_protocol,1,7)='plugin:' AND bytes>0)"
	failedStart       = "(start_failed=1 AND pictured=0 AND NOT " + adapterDelivery + ")"
	summaryPlayFilter = "(attempt_ms IS NULL AND NOT " + failedStart + " AND (" + confirmedDelivery + " OR " + advancedPlayback + "))"

	// Experience treats a measured request that ended without a picture as
	// a failed start even when the client supplied no explicit refusal.
	experienceFailedStart = "(" + failedStart + " OR (ended<>0 AND measured=1 AND played=1 AND pictured=0 AND NOT " + adapterDelivery + "))"

	// An unpictured attempt can fail without a reported reason. Once a
	// picture appeared, History requires a recorded failure or stall.
	historyFailedStart = "((start_failed=1 OR (pictured=0 AND ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) AND NOT " + adapterDelivery + ")"
)

// Match the audio-specific copy rule first. Legacy copy rows have no
// audio_copy value and fall through to direct stream.
var deliveryRules = [...]struct {
	decision     core.DecisionKind
	convertAudio bool
	label        string
}{
	{core.DecisionDirectPlay, false, "direct-play"},
	{core.DecisionRemux, true, "audio-transcode"},
	{core.DecisionRemux, false, "direct-stream"},
	{core.DecisionTranscode, false, "transcode"},
}

var deliveryKind = func() string {
	var sql strings.Builder
	sql.WriteString("CASE")
	for _, rule := range deliveryRules {
		sql.WriteString(" WHEN decision='" + string(rule.decision) + "'")
		if rule.convertAudio {
			sql.WriteString(" AND audio_copy=0")
		}
		sql.WriteString(" THEN '" + rule.label + "'")
	}
	sql.WriteString(" ELSE 'unknown' END")
	return sql.String()
}()

func sessionDeliveryKind(p *core.PlaySession) string {
	for _, rule := range deliveryRules {
		if p.Decision == rule.decision && (!rule.convertAudio || !p.DecisionAudioCopy) {
			return rule.label
		}
	}
	return "unknown"
}

// Prefer an actionable cause over a generic stop. For equally informative
// reasons retain the first observation for the attempt.
func preferPlaybackCause(current, next string) string {
	if playbackCauseRank(next) > playbackCauseRank(current) {
		return next
	}
	return current
}

func playbackCauseRank(reason string) int {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "":
		return 0
	case strings.ToLower(core.AppStoppedWaiting), "session stopped", "playback stopped", "context canceled", "playback failed", "playback failed; see server logs":
		return 1
	default:
		return 2
	}
}
