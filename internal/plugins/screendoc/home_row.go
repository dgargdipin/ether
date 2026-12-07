package screendoc

import (
	"encoding/json"
	"strings"
)

// HomeRowEventsGuard reports a root "when" that requires a live event list.
// Layout variants and more complex conditions are evaluated by the client.
func (c *Compiled) HomeRowEventsGuard() string {
	var doc struct {
		Tree struct {
			When []map[string]string `json:"when"`
		} `json:"tree"`
		Layouts json.RawMessage `json:"layouts"`
	}
	if json.Unmarshal(c.body, &doc) != nil || len(doc.Layouts) != 0 || len(doc.Tree.When) != 1 || len(doc.Tree.When[0]) != 1 {
		return ""
	}
	parts := strings.Split(doc.Tree.When[0]["test"], ".")
	if len(parts) != 3 || parts[0] != "src" || parts[2] != "events" || c.Sources[parts[1]].From != FromLiveEvents {
		return ""
	}
	return parts[1]
}
