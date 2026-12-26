package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	workLimitPartType  = "data-system-notice"
	workLimitKind      = "work-limit"
	workLimitText      = "I paused here because this turn reached its work limit. Say continue and I'll pick up where I left off."
	oldTokenLimitText  = "I stopped because this turn used its token budget. Ask me to continue, or narrow the request."
	oldStepLimitFormat = "I stopped after %d steps without finishing. Ask me to continue and I will pick up from here."
)

func workLimitPart(steps int) part {
	return part{"type": workLimitPartType, "data": map[string]any{
		"kind": workLimitKind, "steps": steps, "text": workLimitText,
	}}
}

// readWorkLimitPart upgrades old notices on read. Older token-limit notices
// never recorded an exact step count, so they carry only the reason.
func readWorkLimitPart(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(oldTokenLimitText)) && !bytes.Contains(raw, []byte("I stopped after ")) {
		return raw
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) < 2 {
		return raw
	}
	var marker, last struct {
		Type       string `json:"type"`
		Text       string `json:"text"`
		TurnStatus string `json:"turnStatus"`
	}
	n := len(parts)
	if json.Unmarshal(parts[n-2], &marker) != nil || marker.Type != "step-start" ||
		json.Unmarshal(parts[n-1], &last) != nil || last.Type != "text" {
		return raw
	}
	var steps int
	switch {
	case last.TurnStatus == "other" && last.Text == oldTokenLimitText:
	case last.TurnStatus == "tool-calls":
		if _, err := fmt.Sscanf(last.Text, oldStepLimitFormat, &steps); err != nil ||
			steps <= 0 || last.Text != fmt.Sprintf(oldStepLimitFormat, steps) {
			return raw
		}
	default:
		return raw
	}
	replacement, _ := json.Marshal(workLimitPart(steps))
	upgraded, err := json.Marshal(append(parts[:n-2], replacement))
	if err != nil {
		return raw
	}
	return upgraded
}
