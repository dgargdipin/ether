package specs

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
)

// Silo's pinned upstream spec predates Ether's additive live playback policy.
// Keep the extension checked in while retaining verification of upstream bytes.
//
//go:embed silo-live-policy.json
var siloLivePolicy json.RawMessage

// Extend adds Ether's protocol fields after the upstream checksum is verified.
func Extend(protocol string, data []byte) ([]byte, error) {
	if protocol == "jellyfin" {
		return extendJellyfinMediaFolders(data)
	}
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

// MediaFolders exposes the same roots as VirtualFolders in Ether. Keep the
// extra field scoped to this response; other BaseItemDto responses are strict.
func extendJellyfinMediaFolders(data []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	schemas := specObject(doc, "components", "schemas")
	itemProperties := specObject(schemas, "BaseItemDto", "properties")
	resultProperties := specObject(schemas, "BaseItemDtoQueryResult", "properties")
	resultItems := specObject(resultProperties, "Items")
	content := specObject(doc, "paths", "/Library/MediaFolders", "get", "responses", "200", "content")
	if itemProperties == nil || resultItems == nil || len(content) == 0 {
		return nil, fmt.Errorf("missing Jellyfin MediaFolders response schema")
	}
	itemProperties = maps.Clone(itemProperties)
	itemProperties["Locations"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	item := maps.Clone(specObject(schemas, "BaseItemDto"))
	item["properties"] = itemProperties

	resultItems = maps.Clone(resultItems)
	resultItems["items"] = item
	resultProperties = maps.Clone(resultProperties)
	resultProperties["Items"] = resultItems
	result := maps.Clone(specObject(schemas, "BaseItemDtoQueryResult"))
	result["properties"] = resultProperties
	for mediaType := range content {
		media := specObject(content, mediaType)
		if media == nil {
			return nil, fmt.Errorf("invalid Jellyfin MediaFolders response for %q", mediaType)
		}
		media["schema"] = result
	}
	return json.Marshal(doc)
}

func specObject(object map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		object, _ = object[key].(map[string]any)
	}
	return object
}
