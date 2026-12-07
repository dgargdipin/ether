package screens

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/screendoc"
)

// HomeRowEmpty checks the simple event-list guard shared by live Home surfaces.
// Unknown guards or source failures are left for the client to evaluate.
func (s *Service) HomeRowEmpty(ctx context.Context, viewer *core.User, id string, at time.Time) bool {
	client := ClientInfo{Frontend: "vela", Renderer: int(^uint(0) >> 1)}
	t, err := s.findTarget(ctx, viewer, "surface", id, "", client)
	if err != nil || t.presentation != screendoc.PresentHomeRow {
		return false
	}
	src := t.doc.HomeRowEventsGuard()
	if src == "" {
		return false
	}
	data, err := s.Data(ctx, viewer, DataRequest{Kind: "surface", ID: id, Sources: []string{src}, ClientInfo: client, at: at})
	if err != nil || data.Errors[src].Code != "" {
		return false
	}
	raw, err := json.Marshal(data.Sources[src])
	if err != nil {
		return false
	}
	var result struct {
		Events json.RawMessage `json:"events"`
	}
	return json.Unmarshal(raw, &result) == nil && (string(result.Events) == "[]" || string(result.Events) == "null")
}
