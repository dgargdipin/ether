package openapi

import "github.com/braedonsaunders/ether/internal/conform/jsonvalue"

// ValidExtra reports whether every actual occurrence of a collapsed JSON path
// is explicitly described by the matched response schema and validates there.
func (d *Document) ValidExtra(method, path string, status int, contentType string, body []byte, field string) bool {
	schema, err := d.responseSchema(method, path, status, contentType, body)
	if err != nil || schema == nil {
		return false
	}
	steps, ok := jsonvalue.ParsePath(field)
	if !ok || len(steps) > 128 {
		return false
	}
	value, err := jsonvalue.DecodeJSON(body)
	if err != nil {
		return false
	}
	selection := fieldSelection{branches: make(map[string]bool), targets: make(map[string]any)}
	selection.collect(value, "$", steps)
	if len(selection.targets) == 0 {
		return false
	}
	covered := make(map[string]bool)
	if d.evaluate(schema, value, "$", 0, steps, &selection, covered) != nil {
		return false
	}
	for path, value := range selection.targets {
		if !fullyCovered(value, path, covered) {
			return false
		}
	}
	return true
}

type fieldSelection struct {
	branches map[string]bool
	targets  map[string]any
}

// collect records actual occurrences and the branches that lead to them.
// An element that omits the field does not participate in validation.
func (f fieldSelection) collect(value any, path string, steps []jsonvalue.Step) bool {
	if len(steps) == 0 {
		f.targets[path] = value
		f.branches[path] = true
		return true
	}
	step := steps[0]
	found := false
	if step.Array {
		items, _ := value.([]any)
		for i, item := range items {
			if f.collect(item, arrayPath(path, i), steps[1:]) {
				found = true
			}
		}
	} else if child, ok := obj(value)[step.Key]; ok {
		found = f.collect(child, jsonvalue.AppendKey(path, step.Key), steps[1:])
	}
	if found {
		f.branches[path] = true
	}
	return found
}

func fullyCovered(value any, path string, covered map[string]bool) bool {
	if !covered[path] {
		return false
	}
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if !fullyCovered(child, jsonvalue.AppendKey(path, key), covered) {
				return false
			}
		}
	case []any:
		for i, child := range v {
			if !fullyCovered(child, arrayPath(path, i), covered) {
				return false
			}
		}
	}
	return true
}
