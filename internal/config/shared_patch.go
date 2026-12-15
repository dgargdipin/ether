package config

import (
	"bytes"
	"encoding/json"
	"reflect"
)

func decodeSharedObject(data []byte) (map[string]any, error) {
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	err := decoder.Decode(&doc)
	return doc, err
}

// patchShared applies the changes visible to this version's schema to the
// stored document. In particular, an omitted key in after is a deletion
// only when the typed before document contained it.
func patchShared(plain, before, after []byte) ([]byte, error) {
	if bytes.Equal(before, after) {
		return nil, nil
	}
	raw, err := decodeSharedObject(plain)
	if err != nil {
		return nil, err
	}
	old, err := decodeSharedObject(before)
	if err != nil {
		return nil, err
	}
	next, err := decodeSharedObject(after)
	if err != nil {
		return nil, err
	}
	return json.Marshal(patchSharedValue(raw, old, next))
}

func patchSharedValue(raw, before, after any) any {
	switch next := after.(type) {
	case map[string]any:
		stored, _ := raw.(map[string]any)
		if stored == nil {
			// A setting inherited from defaults has no raw siblings to
			// merge. Write its full typed value when first setting it.
			return next
		}
		old, _ := before.(map[string]any)
		for key := range old {
			if _, keep := next[key]; !keep {
				delete(stored, key)
			}
		}
		for key, value := range next {
			prev, present := old[key]
			if !present || !reflect.DeepEqual(prev, value) {
				stored[key] = patchSharedValue(stored[key], prev, value)
			}
		}
		return stored
	case []any:
		stored, _ := raw.([]any)
		old, _ := before.([]any)
		return patchSharedList(stored, old, next)
	default:
		return after
	}
}

// Match rows by identity across edits and reordering. For unkeyed lists,
// preserve rows that can be matched by their unchanged typed values.
func patchSharedList(raw, before, after []any) []any {
	if len(raw) != len(before) {
		return after
	}
	used := make([]bool, len(before))
	for i, next := range after {
		id := sharedRowID(next)
		for j, prev := range before {
			if used[j] || (id != "" && sharedRowID(prev) != id) ||
				(id == "" && !reflect.DeepEqual(prev, next)) {
				continue
			}
			used[j] = true
			after[i] = patchSharedValue(raw[j], prev, next)
			break
		}
	}
	return after
}

func sharedRowID(row any) string {
	obj, _ := row.(map[string]any)
	if id, _ := obj["id"].(string); id != "" {
		return "id:" + id
	}
	if name, _ := obj["name"].(string); name != "" {
		media, _ := obj["mediaType"].(string)
		return "name:" + media + ":" + name
	}
	return ""
}
