package builtin

import (
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/livetv"
)

func channelChanged() error {
	return tools.Userf("channel changed; review a fresh proposal")
}

func recordChannelRevision(input map[string]any, revision string) (string, error) {
	if expected, ok := input["expectedRevision"].(string); ok && expected != revision {
		return "", channelChanged()
	}
	input["expectedRevision"] = revision
	return revision, nil
}

// Omitted look fields keep their previous values. Explicit values (including
// false, empty lists and null) replace individual fields.
func patchChannelLook(before *livetv.ChannelLook, raw json.RawMessage) (*livetv.ChannelLook, error) {
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(raw, &patch); err != nil {
		return nil, tools.Userf("invalid channel look")
	}
	if patch == nil {
		return nil, nil
	}
	fields := make(map[string]json.RawMessage)
	if before != nil {
		base, _ := json.Marshal(before)
		_ = json.Unmarshal(base, &fields)
	}
	for field, value := range patch {
		fields[field] = value
	}
	merged, _ := json.Marshal(fields)
	var look livetv.ChannelLook
	if err := json.Unmarshal(merged, &look); err != nil {
		return nil, tools.Userf("invalid channel look")
	}
	return &look, nil
}
