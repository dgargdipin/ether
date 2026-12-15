// Package openapi validates JSON responses against OpenAPI 3 and Swagger 2 documents.
package openapi

import (
	"cmp"
	"fmt"
	"github.com/braedonsaunders/ether/internal/conform/jsonvalue"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Document struct{ root map[string]any }

func Parse(data []byte) (*Document, error) {
	value, err := jsonvalue.DecodeJSON(data)
	if err != nil {
		return nil, err
	}
	root := obj(value)
	version, _ := root["openapi"].(string)
	swagger, _ := root["swagger"].(string)
	if !strings.HasPrefix(version, "3.") && swagger != "2.0" {
		return nil, fmt.Errorf("unsupported OpenAPI version")
	}
	return &Document{root}, nil
}
func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func (d *Document) is31() bool {
	version, _ := d.root["openapi"].(string)
	return strings.HasPrefix(version, "3.1.")
}

func (d *Document) reference(ref string, seen map[string]bool) (any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("external reference not supported: %s", ref)
	}
	pointer, err := url.PathUnescape(ref[2:])
	if err != nil {
		return nil, fmt.Errorf("invalid reference %s", ref)
	}
	if seen[pointer] {
		return nil, fmt.Errorf("cyclic reference %s", ref)
	}
	seen[pointer] = true
	var value any = d.root
	for _, part := range strings.Split(pointer, "/") {
		part = strings.NewReplacer("~1", "/", "~0", "~").Replace(part)
		if items, ok := value.([]any); ok {
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(items) {
				return nil, fmt.Errorf("missing reference %s", ref)
			}
			value = items[i]
		} else {
			value = obj(value)[part]
		}
		if value == nil {
			return nil, fmt.Errorf("missing reference %s", ref)
		}
	}
	return value, nil
}

func (d *Document) resolveResponse(value any) (map[string]any, error) {
	seen := make(map[string]bool)
	for {
		m := obj(value)
		if m == nil {
			return nil, fmt.Errorf("expected response object")
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return m, nil
		}
		var err error
		value, err = d.reference(ref, seen)
		if err != nil {
			return nil, err
		}
	}
}

var pathVariable = regexp.MustCompile(`\{[^{}]+\}`)

// segmentMatch ranks literal segments above mixed segments and bare variables.
func segmentMatch(pattern, segment string) (int, bool) {
	variables := pathVariable.FindAllStringIndex(pattern, -1)
	if len(variables) == 0 {
		return 2, pattern == segment
	}
	var expression strings.Builder
	expression.WriteByte('^')
	start, literalBytes := 0, 0
	for _, variable := range variables {
		expression.WriteString(regexp.QuoteMeta(pattern[start:variable[0]]))
		literalBytes += variable[0] - start
		expression.WriteString(".+")
		start = variable[1]
	}
	expression.WriteString(regexp.QuoteMeta(pattern[start:]))
	expression.WriteByte('$')
	if !regexp.MustCompile("(?s)" + expression.String()).MatchString(segment) {
		return 0, false
	}
	if literalBytes+len(pattern)-start > 0 {
		return 1, true
	}
	return 0, true
}

func pathSpecificity(pattern, path string) ([]int, bool) {
	a := strings.Split(strings.Trim(pattern, "/"), "/")
	b := strings.Split(strings.Trim(path, "/"), "/")
	if len(a) != len(b) {
		return nil, false
	}
	ranks := make([]int, len(a))
	for i := range a {
		rank, matches := segmentMatch(a[i], b[i])
		if !matches {
			return nil, false
		}
		ranks[i] = rank
	}
	return ranks, true
}

func mediaType(value string) string {
	name, _, _ := strings.Cut(value, ";")
	return strings.ToLower(strings.TrimSpace(name))
}

func contentEntry(content map[string]any, media string) map[string]any {
	candidates := []string{media}
	if typ, _, ok := strings.Cut(media, "/"); ok {
		candidates = append(candidates, typ+"/*")
	}
	candidates = append(candidates, "*/*")
	for _, candidate := range candidates {
		if entry := obj(content[candidate]); entry != nil {
			return entry
		}
		var entry map[string]any
		for name, value := range content {
			if mediaType(name) == candidate && obj(value) != nil {
				if entry != nil {
					return nil
				}
				entry = obj(value)
			}
		}
		if entry != nil {
			return entry
		}
	}
	return nil
}

// Validate checks status and JSON schema. HLS routes are deliberately excluded.
func (d *Document) Validate(method, requestPath string, status int, contentType string, body []byte) error {
	schema, err := d.responseSchema(method, requestPath, status, contentType, body)
	if err != nil || schema == nil {
		return err
	}
	value, err := jsonvalue.DecodeJSON(body)
	if err != nil {
		return fmt.Errorf("response JSON: %w", err)
	}
	return d.evaluate(schema, value, "$", 0, nil, nil, nil)
}

// responseSchema selects the concrete operation and response schema.
func (d *Document) responseSchema(method, requestPath string, status int, contentType string, body []byte) (any, error) {
	u, err := url.Parse(requestPath)
	if err != nil {
		return nil, err
	}
	path := u.Path
	if strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".ts") || strings.HasSuffix(path, ".m4s") {
		return nil, nil
	}
	paths := obj(d.root["paths"])
	var selected map[string]any
	var best []int
	bestLiteral, bestMixed := -1, -1
	ambiguous := false
	for pattern, entry := range paths {
		ranks, matches := pathSpecificity(pattern, path)
		if !matches {
			continue
		}
		literal, mixed := 0, 0
		for _, rank := range ranks {
			switch rank {
			case 2:
				literal++
			case 1:
				mixed++
			}
		}
		comparison := cmp.Compare(literal, bestLiteral)
		if comparison == 0 {
			comparison = cmp.Compare(mixed, bestMixed)
		}
		if comparison == 0 {
			comparison = slices.Compare(ranks, best)
		}
		if comparison > 0 {
			selected, best, bestLiteral, bestMixed, ambiguous = obj(entry), ranks, literal, mixed, false
		} else if comparison == 0 {
			ambiguous = true
		}
	}
	if ambiguous {
		return nil, fmt.Errorf("ambiguous path %s", path)
	}
	operation := obj(selected[strings.ToLower(method)])
	if operation == nil {
		return nil, fmt.Errorf("no specification for %s %s", method, path)
	}
	responses := obj(operation["responses"])
	v := responses[strconv.Itoa(status)]
	if v == nil {
		v = responses[fmt.Sprintf("%dXX", status/100)]
	}
	if v == nil {
		v = responses["default"]
	}
	if v == nil {
		return nil, fmt.Errorf("status %d not documented", status)
	}
	response, err := d.resolveResponse(v)
	if err != nil {
		return nil, err
	}
	schema := response["schema"]
	if content := obj(response["content"]); content != nil {
		media := mediaType(contentType)
		entry := contentEntry(content, media)
		if entry == nil {
			if len(body) == 0 {
				return nil, nil
			}
			return nil, fmt.Errorf("content type %q not documented", media)
		}
		schema = entry["schema"]
	}
	if schema == nil {
		if len(body) != 0 {
			return nil, fmt.Errorf("response has body but no schema")
		}
		return nil, nil
	}
	return schema, nil
}
