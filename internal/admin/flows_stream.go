package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/flows"
)

// FlowChangedEvent is the JSON payload carried by admin.StreamFlowsChanged
// ("flows.changed") console SSE events.
type FlowChangedEvent struct {
	Action        string    `json:"action"` // created | updated | deleted | enabled | disabled | token_rotated | auto_disabled
	FlowID        string    `json:"flowId"`
	Name          string    `json:"name,omitempty"`
	Version       int       `json:"version,omitempty"`
	Enabled       *bool     `json:"enabled,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	CancelledRuns int       `json:"cancelledRuns,omitempty"`
	At            time.Time `json:"at,omitzero"`
}

// FlowRunEvent is the JSON payload carried by admin.StreamFlowRun
// ("flows.run") console SSE events.
type FlowRunEvent struct {
	RunID      string          `json:"runId"`
	FlowID     string          `json:"flowId"`
	FlowName   string          `json:"flowName,omitempty"`
	EventType  string          `json:"eventType,omitempty"`
	Status     flows.RunStatus `json:"status"`
	DryRun     bool            `json:"dryRun,omitempty"`
	StepCount  int             `json:"stepCount,omitempty"`
	Step       *flows.RunStep  `json:"step,omitempty"`
	Error      string          `json:"error,omitempty"`
	StartedAt  time.Time       `json:"startedAt,omitzero"`
	UpdatedAt  time.Time       `json:"updatedAt,omitzero"`
	FinishedAt time.Time       `json:"finishedAt,omitzero"`
}

// flowStreamMeta is the minimal subset extracted from a StreamEvent payload to
// apply optional flowId / runId filters without re-allocating the full struct.
type flowStreamMeta struct {
	FlowID string `json:"flowId"`
	RunID  string `json:"runId"`
}

func matchesFlowStreamFilter(ev StreamEvent, flowID, runID string) bool {
	if ev.Type != StreamFlowsChanged && ev.Type != StreamFlowRun {
		return false
	}
	if runID != "" && ev.Type != StreamFlowRun {
		return false
	}
	if flowID == "" && runID == "" {
		return true
	}
	var meta flowStreamMeta
	if err := json.Unmarshal(ev.Data, &meta); err != nil {
		return false
	}
	if flowID != "" && meta.FlowID != flowID {
		return false
	}
	if runID != "" && meta.RunID != runID {
		return false
	}
	return true
}

// FlowsStreamHandler serves filtered Server-Sent Events for flow definition
// changes (flows.changed) and run progress (flows.run) using the shared admin
// StreamHub patterns: Last-Event-ID resume, retry directive, bounded queue,
// slow-consumer eviction, and periodic heartbeat comments.
func FlowsStreamHandler(hub *StreamHub, defaultFlowID, defaultRunID string) http.Handler {
	return flowsStreamHandlerWithHeartbeat(hub, defaultFlowID, defaultRunID, streamHeartbeat)
}

func flowsStreamHandlerWithHeartbeat(hub *StreamHub, defaultFlowID, defaultRunID string, heartbeat time.Duration) http.Handler {
	return streamHandler(hub, heartbeat, func(r *http.Request) func(StreamEvent) bool {
		flowID := strings.TrimSpace(defaultFlowID)
		if flowID == "" {
			flowID = strings.TrimSpace(r.URL.Query().Get("flowId"))
		}
		runID := strings.TrimSpace(defaultRunID)
		if runID == "" {
			runID = strings.TrimSpace(r.URL.Query().Get("runId"))
		}

		return func(ev StreamEvent) bool {
			return matchesFlowStreamFilter(ev, flowID, runID)
		}
	})
}
