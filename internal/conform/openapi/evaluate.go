package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/conform/jsonvalue"
)

// An indeterminate schema must never count as a rejected oneOf branch.
type unsupportedSchema struct{ message string }

func (err unsupportedSchema) Error() string { return err.message }

func unsupported(path, constraint string) error {
	return unsupportedSchema{fmt.Sprintf("%s: unsupported schema constraint %s", path, constraint)}
}

func (d *Document) evaluate(schema, value any, path string, depth int, steps []jsonvalue.Step, selection *fieldSelection, covered map[string]bool) error {
	if depth > 128 {
		return unsupported(path, "nesting exceeds limit")
	}
	var seen map[string]bool
	for {
		if allowed, ok := schema.(bool); ok && d.is31() {
			if !allowed {
				return fmt.Errorf("%s: value disallowed", path)
			}
			break
		}
		s := obj(schema)
		if s == nil {
			return unsupported(path, "expected schema object")
		}
		ref, hasRef := s["$ref"].(string)
		if _, present := s["$ref"]; present && !hasRef {
			return unsupported(path, "$ref")
		}
		if !hasRef || d.is31() {
			if err := d.evaluateSchema(s, value, path, depth, steps, selection, covered); err != nil {
				return err
			}
		}
		if !hasRef {
			break
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		next, err := d.reference(ref, seen)
		if err != nil {
			return unsupportedSchema{fmt.Sprintf("%s: %v", path, err)}
		}
		schema = next
	}
	if covered != nil && len(steps) == 0 {
		covered[path] = true
	}
	return nil
}

func (d *Document) evaluateSchema(s map[string]any, value any, path string, depth int, steps []jsonvalue.Step, selection *fieldSelection, covered map[string]bool) error {
	for keyword := range s {
		switch keyword {
		case "$ref", "$defs", "definitions",
			"type", "nullable", "x-nullable", "enum", "const", "allOf", "anyOf", "oneOf",
			"properties", "required", "additionalProperties", "minProperties", "maxProperties",
			"items", "minItems", "maxItems", "uniqueItems",
			"minLength", "maxLength", "pattern",
			"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf":
			// Evaluated by the checks below or by reference resolution.
		case "$comment", "title", "description", "default", "deprecated", "example", "examples",
			"readOnly", "writeOnly", "format", "contentEncoding", "contentMediaType", "contentSchema",
			"discriminator", "externalDocs", "xml", "patternDescription",
			"x-internal-ref-name", "x-silo-extension-bag":
			// Metadata for documentation, serialization, or branch selection.
			// Response validation checks the JSON value and the composition variants.
		default:
			return unsupported(path, keyword)
		}
	}
	if err := d.checkType(s, value, path); err != nil {
		return err
	}
	if err := d.checkComposition(s, value, path, depth, steps, selection, covered); err != nil {
		return err
	}
	if raw, exists := s["enum"]; exists {
		values, ok := raw.([]any)
		if !ok {
			return unsupported(path, "enum")
		}
		key, found := valueKey(value), false
		for _, item := range values {
			if valueKey(item) == key {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value outside enum", path)
		}
	}
	if constant, ok := s["const"]; ok && valueKey(value) != valueKey(constant) {
		return fmt.Errorf("%s: value differs from const", path)
	}

	switch v := value.(type) {
	case map[string]any:
		return d.checkObject(s, v, path, depth, steps, selection, covered)
	case []any:
		return d.checkArray(s, v, path, depth, steps, selection, covered)
	case string:
		if err := checkLength(s, utf8.RuneCountInString(v), path, "Length", "string too short", "string too long"); err != nil {
			return err
		}
		if raw, exists := s["pattern"]; exists {
			pattern, ok := raw.(string)
			if !ok {
				return unsupported(path, "pattern")
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return unsupported(path, "pattern")
			}
			if !re.MatchString(v) {
				return fmt.Errorf("%s: pattern mismatch", path)
			}
		}
	case json.Number:
		n, ok := number(v)
		if !ok {
			return unsupported(path, "number")
		}
		return d.checkNumber(s, n, path)
	}
	return nil
}

func (d *Document) checkType(s map[string]any, value any, path string) error {
	raw, exists := s["type"]
	if !exists {
		return nil
	}
	var kinds []any
	switch v := raw.(type) {
	case string:
		kinds = []any{v}
	case []any:
		kinds = v
	default:
		return unsupported(path, "type")
	}
	matches := value == nil && !d.is31() && (s["nullable"] == true || s["x-nullable"] == true)
	for _, kind := range kinds {
		switch kind {
		case "null":
			matches = matches || value == nil
		case "object":
			_, ok := value.(map[string]any)
			matches = matches || ok
		case "array":
			_, ok := value.([]any)
			matches = matches || ok
		case "string":
			_, ok := value.(string)
			matches = matches || ok
		case "number":
			_, ok := value.(json.Number)
			matches = matches || ok
		case "integer":
			if raw, ok := value.(json.Number); ok {
				if d.is31() {
					n, ok := number(raw)
					matches = matches || (ok && n.exponent.Sign() >= 0)
				} else {
					matches = matches || !strings.ContainsAny(string(raw), ".eE")
				}
			}
		case "boolean":
			_, ok := value.(bool)
			matches = matches || ok
		default:
			return unsupported(path, fmt.Sprintf("type %v", kind))
		}
	}
	if matches {
		return nil
	}
	if value == nil {
		return fmt.Errorf("%s: null not allowed", path)
	}
	return fmt.Errorf("%s: expected %v", path, raw)
}

func (d *Document) checkComposition(s map[string]any, value any, path string, depth int, steps []jsonvalue.Step, selection *fieldSelection, covered map[string]bool) error {
	for _, kind := range []string{"allOf", "anyOf", "oneOf"} {
		raw, exists := s[kind]
		if !exists {
			continue
		}
		variants, ok := raw.([]any)
		if !ok || len(variants) == 0 {
			return unsupported(path, kind)
		}
		matches := 0
		var indeterminate error
		for _, variant := range variants {
			if kind == "allOf" {
				if err := d.evaluate(variant, value, path, depth+1, steps, selection, covered); err != nil {
					return fmt.Errorf("%s: allOf mismatch: %w", path, err)
				}
				continue
			}
			// Choose alternatives using the complete instance at this node.
			// Required siblings can determine which applies.
			var branchCoverage map[string]bool
			if covered != nil && len(steps) == 0 {
				branchCoverage = make(map[string]bool)
			}
			err := d.evaluate(variant, value, path, depth+1, nil, nil, branchCoverage)
			if err != nil {
				var unknown unsupportedSchema
				if errors.As(err, &unknown) {
					indeterminate = err
				}
				continue
			}
			matches++
			if covered != nil && len(steps) != 0 {
				if err := d.evaluate(variant, value, path, depth+1, steps, selection, covered); err != nil {
					return err
				}
			}
			for key := range branchCoverage {
				covered[key] = true
			}
		}
		if indeterminate != nil && (kind == "oneOf" || matches == 0 || covered != nil) {
			return indeterminate
		}
		if (kind == "anyOf" && matches == 0) || (kind == "oneOf" && matches != 1) {
			return fmt.Errorf("%s: %s mismatch", path, kind)
		}
	}
	return nil
}

func (d *Document) checkObject(s map[string]any, value map[string]any, path string, depth int, steps []jsonvalue.Step, selection *fieldSelection, covered map[string]bool) error {
	if err := checkLength(s, len(value), path, "Properties", "too few properties", "too many properties"); err != nil {
		return err
	}
	validateProperty := func(key string, child any, remaining []jsonvalue.Step) error {
		schema, exists := obj(s["properties"])[key]
		if !exists {
			schema = s["additionalProperties"]
			if schema == false {
				return fmt.Errorf("%s: unexpected %s", path, key)
			}
			if schema == nil || schema == true {
				return nil
			}
		}
		return d.evaluate(schema, child, jsonvalue.AppendKey(path, key), depth+1, remaining, selection, covered)
	}
	if len(steps) > 0 {
		step := steps[0]
		if step.Array {
			return nil
		}
		return validateProperty(step.Key, value[step.Key], steps[1:])
	}
	if raw, exists := s["required"]; exists {
		required, ok := raw.([]any)
		if !ok {
			return unsupported(path, "required")
		}
		for _, key := range required {
			name, ok := key.(string)
			if !ok {
				return unsupported(path, "required")
			}
			if _, ok = value[name]; !ok {
				return fmt.Errorf("%s: missing %s", path, name)
			}
		}
	}
	for key, child := range value {
		if err := validateProperty(key, child, nil); err != nil {
			return err
		}
	}
	return nil
}

func arrayPath(path string, i int) string {
	return path + "/" + strconv.Itoa(i)
}

func (d *Document) checkArray(s map[string]any, value []any, path string, depth int, steps []jsonvalue.Step, selection *fieldSelection, covered map[string]bool) error {
	if err := checkLength(s, len(value), path, "Items", "too few items", "too many items"); err != nil {
		return err
	}
	if raw, exists := s["uniqueItems"]; exists {
		unique, ok := raw.(bool)
		if !ok {
			return unsupported(path, "uniqueItems")
		}
		if unique {
			keys := make(map[string]bool, len(value))
			for _, item := range value {
				key := valueKey(item)
				if keys[key] {
					return fmt.Errorf("%s: duplicate array item", path)
				}
				keys[key] = true
			}
		}
	}
	item, exists := s["items"]
	if !exists {
		return nil
	}
	if len(steps) > 0 {
		step := steps[0]
		if !step.Array {
			return nil
		}
	}
	for i, child := range value {
		childPath := arrayPath(path, i)
		remaining := steps
		if len(steps) > 0 {
			if !selection.branches[childPath] {
				continue
			}
			remaining = steps[1:]
		}
		if err := d.evaluate(item, child, childPath, depth+1, remaining, selection, covered); err != nil {
			return err
		}
	}
	return nil
}

func checkLength(s map[string]any, count int, path, suffix, short, long string) error {
	n, _ := number(json.Number(strconv.Itoa(count)))
	for _, bound := range []struct {
		keyword, message string
		direction        int
	}{
		{"min" + suffix, short, -1},
		{"max" + suffix, long, 1},
	} {
		if value, exists := s[bound.keyword]; exists {
			limit, valid := number(value)
			if !valid || limit.sign < 0 || limit.exponent.Sign() < 0 {
				return unsupported(path, bound.keyword)
			}
			if n.cmp(limit)*bound.direction > 0 {
				return fmt.Errorf("%s: %s", path, bound.message)
			}
		}
	}
	return nil
}
