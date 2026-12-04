package specs

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// Silo's pinned upstream spec predates Ether's additive live playback policy.
// Keep the extension checked in while retaining verification of upstream bytes.
//
//go:embed silo-live-policy.json
var siloLivePolicy json.RawMessage

// Extend adds Ether's protocol fields after the upstream checksum is verified.
func Extend(protocol string, data []byte) ([]byte, error) {
	if protocol != "silo" {
		return data, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	var components, schemas map[string]json.RawMessage
	if err := json.Unmarshal(doc["components"], &components); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(components["schemas"], &schemas); err != nil {
		return nil, err
	}
	// ProfileCollection gained these fields at the client baseline in
	// docs/silo-s1.md, after the repository-wide conformance pin.
	for name, fields := range map[string]map[string]json.RawMessage{
		"PlaybackPlan": {"livePolicy": siloLivePolicy},
		"ProfileCollection": {
			"max_profiles":               json.RawMessage(`{"type":"integer","minimum":1}`),
			"requests_allowed_supported": json.RawMessage(`{"type":"boolean"}`),
		},
	} {
		var schema, properties map[string]json.RawMessage
		if err := json.Unmarshal(schemas[name], &schema); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(schema["properties"], &properties); err != nil {
			return nil, err
		}
		if properties == nil {
			return nil, fmt.Errorf("silo %s has no properties", name)
		}
		for field, definition := range fields {
			properties[field] = definition
		}
		var err error
		if schema["properties"], err = json.Marshal(properties); err != nil {
			return nil, err
		}
		if schemas[name], err = json.Marshal(schema); err != nil {
			return nil, err
		}
	}
	var err error
	if components["schemas"], err = json.Marshal(schemas); err != nil {
		return nil, err
	}
	if doc["components"], err = json.Marshal(components); err != nil {
		return nil, err
	}
	return json.Marshal(doc)
}
