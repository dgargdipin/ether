package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// Gemini's functionDeclarations[].parameters is an OpenAPI-style Schema,
// not JSON Schema. It rejects the whole request (every agent turn, before
// inference) on any keyword or value it does not accept, so tool schemas
// are translated into that subset here. Tools still validate their real
// input on the server; this only changes what Gemini is shown, and every
// constraint Gemini cannot express moves into the description so the
// model still sees it.
//
// Restrictions handled:
//   - enum: strings only, on type string, never empty strings. Numeric,
//     boolean, mixed and ""-containing enums move to "One of: …".
//   - const becomes a one-value string enum, or "Must be …".
//   - type: one name from string/number/integer/boolean/array/object.
//     Type arrays split into anyOf; "null" becomes nullable.
//   - oneOf becomes anyOf; allOf is merged; local $ref/$defs/definitions
//     are inlined (cycles stop at a depth limit).
//   - format: only enum/date-time (string), float/double (number) and
//     int32/int64 (integer); others move to "Format: …".
//   - additionalProperties, patternProperties, propertyNames, pattern,
//     multipleOf, exclusiveMinimum/Maximum, uniqueItems, default, title,
//     examples, $schema/$id/$comment and every other unknown keyword are
//     dropped, the meaningful ones described.
//   - length, item, property and numeric bounds only on their own type.
//   - objects never carry an empty properties map, required only names
//     declared properties, arrays always have items, and a schema with no
//     type is spelled as anyOf over every type.
//   - a tool that takes no arguments sends no parameters at all.

// geminiKeywords are the Schema fields this translation emits.
var geminiKeywords = map[string]bool{
	"type": true, "format": true, "description": true, "nullable": true,
	"enum": true, "properties": true, "required": true, "items": true,
	"anyOf": true, "minItems": true, "maxItems": true, "minLength": true,
	"maxLength": true, "minimum": true, "maximum": true,
	"minProperties": true, "maxProperties": true,
}

// geminiTypeKeywords limits type-specific keywords to their own type.
var geminiTypeKeywords = map[string]string{
	"minItems": "array", "maxItems": "array", "items": "array",
	"minLength": "string", "maxLength": "string", "enum": "string",
	"properties": "object", "required": "object",
	"minProperties": "object", "maxProperties": "object",
	"minimum": "number", "maximum": "number",
}

var geminiTypes = map[string]bool{"string": true, "number": true, "integer": true, "boolean": true, "array": true, "object": true}

var geminiFormats = map[string]map[string]bool{
	"string":  {"enum": true, "date-time": true},
	"number":  {"float": true, "double": true},
	"integer": {"int32": true, "int64": true},
}

// geminiMaxDepth bounds nesting so recursive $refs terminate.
const geminiMaxDepth = 12

// GeminiSchema translates a tool's JSON Schema into the Schema subset
// Gemini accepts. It returns nil when the tool takes no arguments, so the
// declaration omits parameters.
func GeminiSchema(raw json.RawMessage) json.RawMessage {
	var root any
	if len(raw) == 0 || json.Unmarshal(raw, &root) != nil {
		return nil
	}
	node, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	c := geminiConverter{root: node}
	out := c.convert(node, 0, nil)
	if out["type"] != "object" {
		// Gemini needs an object at the top: alternatives over the whole
		// input (anyOf of required sets, say) stay with server validation.
		out = c.convert(withoutKeys(node, "anyOf", "oneOf"), 0, nil)
	}
	if out["type"] != "object" {
		return nil
	}
	if props, _ := out["properties"].(map[string]any); len(props) == 0 {
		return nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}

type geminiConverter struct{ root map[string]any }

// geminiAny stands for a schema with no type: Gemini needs one, so every
// JSON type is offered.
func geminiAny(description string) map[string]any {
	out := map[string]any{"anyOf": []any{
		map[string]any{"type": "string"},
		map[string]any{"type": "number"},
		map[string]any{"type": "boolean"},
		map[string]any{"type": "object"},
		map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	}}
	if description != "" {
		out["description"] = description
	}
	return out
}

func (c geminiConverter) convertValue(v any, depth int, path []string) (map[string]any, bool) {
	switch t := v.(type) {
	case map[string]any:
		return c.convert(t, depth, path), true
	case bool:
		return geminiAny(""), t // false allows nothing
	default:
		return geminiAny(""), true
	}
}

// convert translates one schema node. path holds the $refs expanded above
// it, so a recursive schema stops at its first repeat.
func (c geminiConverter) convert(node map[string]any, depth int, path []string) map[string]any {
	if depth > geminiMaxDepth {
		return geminiAny(schemaText(node["description"]))
	}
	node, path = c.flatten(node, path)
	var notes []string
	description := schemaText(node["description"])
	if description == "" {
		description = schemaText(node["title"])
	}
	nullable := node["nullable"] == true

	// Unions: oneOf is anyOf for a model; sibling keywords apply to every
	// branch, so they are merged into each one.
	var union []any
	for _, key := range []string{"anyOf", "oneOf"} {
		if list, ok := node[key].([]any); ok {
			union = append(union, list...)
		}
	}
	if len(union) > 0 {
		rest := withoutKeys(node, "anyOf", "oneOf", "description", "title", "nullable", "default", "examples", "example")
		var branches []map[string]any
		for _, b := range union {
			bm, ok := b.(map[string]any)
			if !ok {
				if b == true {
					bm = map[string]any{}
				} else {
					continue
				}
			}
			bm, branchPath := c.flatten(bm, path)
			if isNullSchema(bm) {
				nullable = true
				continue
			}
			branches = append(branches, c.convert(mergeSchemas(rest, bm), depth+1, branchPath))
		}
		return finishUnion(branches, description, nullable, node["default"])
	}

	types, typeNullable := schemaTypes(node["type"])
	nullable = nullable || typeNullable

	values, hasEnum := enumValues(node)
	if hasEnum {
		kept := values[:0:0]
		for _, v := range values {
			if v == nil {
				nullable = true
				continue
			}
			kept = append(kept, v)
		}
		values = kept
	}
	if len(types) == 0 {
		types = inferTypes(node, values)
	}
	if len(types) > 1 {
		rest := withoutKeys(node, "type", "description", "title", "nullable", "default", "examples", "example")
		var branches []map[string]any
		for _, t := range types {
			b := cloneMap(rest)
			b["type"] = t
			branches = append(branches, c.convert(b, depth+1, path))
		}
		return finishUnion(branches, description, nullable, node["default"])
	}
	if len(types) == 0 {
		if hasEnum {
			notes = append(notes, describeValues(values))
		}
		if d, ok := node["default"]; ok {
			notes = append(notes, "Default: "+schemaJSON(d)+".")
		}
		out := geminiAny(joinDescription(description, notes))
		if nullable {
			out["nullable"] = true
		}
		return out
	}

	typ := types[0]
	out := map[string]any{"type": typ}
	if nullable {
		out["nullable"] = true
	}
	if f, ok := node["format"].(string); ok && f != "" {
		if geminiFormats[typ][f] {
			out["format"] = f
		} else {
			notes = append(notes, "Format: "+f+".")
		}
	}
	if hasEnum && len(values) > 0 {
		if typ == "string" && allNonEmptyStrings(values) {
			out["enum"] = values
		} else {
			notes = append(notes, describeValues(values))
		}
	}
	switch typ {
	case "string":
		copyCount(node, out, "minLength", "maxLength")
		if p, ok := node["pattern"].(string); ok && p != "" {
			notes = append(notes, "Must match the pattern "+p+".")
		}
	case "number", "integer":
		copyNumber(node, out, "minimum", "maximum")
		if v, ok := node["exclusiveMinimum"].(float64); ok {
			notes = append(notes, "Greater than "+schemaJSON(v)+".")
		} else if node["exclusiveMinimum"] == true {
			if v, ok := node["minimum"].(float64); ok {
				notes = append(notes, "Greater than "+schemaJSON(v)+".")
			}
		}
		if v, ok := node["exclusiveMaximum"].(float64); ok {
			notes = append(notes, "Less than "+schemaJSON(v)+".")
		} else if node["exclusiveMaximum"] == true {
			if v, ok := node["maximum"].(float64); ok {
				notes = append(notes, "Less than "+schemaJSON(v)+".")
			}
		}
		if v, ok := node["multipleOf"].(float64); ok {
			notes = append(notes, "A multiple of "+schemaJSON(v)+".")
		}
	case "array":
		copyCount(node, out, "minItems", "maxItems")
		out["items"] = c.arrayItems(node, depth, path)
		if node["uniqueItems"] == true {
			notes = append(notes, "Items must be unique.")
		}
	case "object":
		copyCount(node, out, "minProperties", "maxProperties")
		props := map[string]any{}
		if in, ok := node["properties"].(map[string]any); ok {
			for name, v := range in {
				if child, ok := c.convertValue(v, depth+1, path); ok {
					props[name] = child
				}
			}
		}
		if len(props) > 0 {
			out["properties"] = props
			var required []any
			for _, r := range schemaStrings(node["required"]) {
				if _, ok := props[r]; ok && !slices.Contains(required, any(r)) {
					required = append(required, r)
				}
			}
			if len(required) > 0 {
				out["required"] = required
			}
		} else if extra, ok := node["additionalProperties"].(map[string]any); ok {
			value, _ := c.flatten(extra, path)
			notes = append(notes, "Any keys; each value is "+schemaSummary(value)+".")
		}
	}
	if d, ok := node["default"]; ok {
		notes = append(notes, "Default: "+schemaJSON(d)+".")
	}
	if text := joinDescription(description, notes); text != "" {
		out["description"] = text
	}
	return out
}

func (c geminiConverter) arrayItems(node map[string]any, depth int, path []string) map[string]any {
	var tuple []any
	switch items := node["items"].(type) {
	case map[string]any:
		return c.convert(items, depth+1, path)
	case bool:
		return geminiAny("")
	case []any:
		tuple = items
	}
	if prefix, ok := node["prefixItems"].([]any); ok && len(tuple) == 0 {
		tuple = prefix
	}
	switch len(tuple) {
	case 0:
		return geminiAny("")
	case 1:
		item, _ := c.convertValue(tuple[0], depth+1, path)
		return item
	default:
		return c.convert(map[string]any{"anyOf": tuple}, depth+1, path)
	}
}

// flatten inlines local $refs and merges allOf into the node. A $ref
// already expanded on this path is a cycle and is left as "any value".
func (c geminiConverter) flatten(node map[string]any, path []string) (map[string]any, []string) {
	if ref, ok := node["$ref"].(string); ok {
		rest := withoutKeys(node, "$ref")
		target, found := c.resolve(ref)
		if !found || slices.Contains(path, ref) {
			if !found && schemaText(rest["description"]) == "" {
				rest["description"] = "See " + ref + "."
			}
			return c.flatten(rest, path)
		}
		path = append(slices.Clip(path), ref)
		return c.flatten(mergeSchemas(target, rest), path)
	}
	if all, ok := node["allOf"].([]any); ok {
		merged := withoutKeys(node, "allOf")
		for _, part := range all {
			if pm, ok := part.(map[string]any); ok {
				var flat map[string]any
				flat, path = c.flatten(pm, path)
				merged = mergeSchemas(merged, flat)
			}
		}
		return c.flatten(merged, path)
	}
	return node, path
}

// resolve follows a local JSON pointer ("#", "#/$defs/x", "#/definitions/x").
func (c geminiConverter) resolve(ref string) (map[string]any, bool) {
	if !strings.HasPrefix(ref, "#") {
		return nil, false
	}
	var cur any = c.root
	for _, part := range strings.Split(strings.TrimPrefix(strings.TrimPrefix(ref, "#"), "/"), "/") {
		if part == "" {
			continue
		}
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	m, ok := cur.(map[string]any)
	return m, ok
}

func finishUnion(branches []map[string]any, description string, nullable bool, def any) map[string]any {
	var notes []string
	if def != nil {
		notes = append(notes, "Default: "+schemaJSON(def)+".")
	}
	text := joinDescription(description, notes)
	if len(branches) == 0 {
		out := geminiAny(text)
		if nullable {
			out["nullable"] = true
		}
		return out
	}
	if len(branches) == 1 {
		out := branches[0]
		if text != "" {
			out["description"] = joinDescription(text, []string{schemaText(out["description"])})
		}
		if nullable {
			out["nullable"] = true
		}
		return out
	}
	list := make([]any, len(branches))
	for i, b := range branches {
		list[i] = b
	}
	out := map[string]any{"anyOf": list}
	if text != "" {
		out["description"] = text
	}
	if nullable {
		out["nullable"] = true
	}
	return out
}

// mergeSchemas combines two schemas that must both hold (allOf, $ref
// siblings, union branches).
func mergeSchemas(a, b map[string]any) map[string]any {
	out := cloneMap(a)
	for k, v := range b {
		existing, has := out[k]
		if !has {
			out[k] = v
			continue
		}
		switch k {
		case "properties":
			pa, okA := existing.(map[string]any)
			pb, okB := v.(map[string]any)
			if !okA || !okB {
				out[k] = v
				continue
			}
			merged := cloneMap(pa)
			for name, schema := range pb {
				if prev, ok := merged[name].(map[string]any); ok {
					if next, ok := schema.(map[string]any); ok {
						merged[name] = mergeSchemas(prev, next)
						continue
					}
				}
				merged[name] = schema
			}
			out[k] = merged
		case "required":
			req := schemaStrings(existing)
			for _, r := range schemaStrings(v) {
				if !slices.Contains(req, r) {
					req = append(req, r)
				}
			}
			list := make([]any, len(req))
			for i, r := range req {
				list[i] = r
			}
			out[k] = list
		case "description":
			out[k] = joinDescription(schemaText(existing), []string{schemaText(v)})
		case "minimum", "minLength", "minItems", "minProperties":
			if x, ok := v.(float64); ok {
				if y, ok := existing.(float64); !ok || x > y {
					out[k] = x
				}
			}
		case "maximum", "maxLength", "maxItems", "maxProperties":
			if x, ok := v.(float64); ok {
				if y, ok := existing.(float64); !ok || x < y {
					out[k] = x
				}
			}
		case "type":
			ta, nullA := schemaTypes(existing)
			tb, nullB := schemaTypes(v)
			var both []any
			for _, t := range ta {
				if slices.Contains(tb, t) {
					both = append(both, t)
				}
			}
			if nullA && nullB {
				both = append(both, "null")
			}
			if len(both) > 0 {
				out[k] = both
			} else {
				out[k] = v
			}
		case "enum":
			ea, _ := existing.([]any)
			eb, _ := v.([]any)
			var both []any
			for _, x := range ea {
				for _, y := range eb {
					if schemaJSON(x) == schemaJSON(y) {
						both = append(both, x)
						break
					}
				}
			}
			if len(both) > 0 {
				out[k] = both
			} else {
				out[k] = v
			}
		}
	}
	return out
}

func schemaTypes(v any) (types []string, nullable bool) {
	add := func(s string) {
		switch {
		case s == "null":
			nullable = true
		case geminiTypes[s] && !slices.Contains(types, s):
			types = append(types, s)
		}
	}
	switch t := v.(type) {
	case string:
		add(t)
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok {
				add(s)
			}
		}
	case []string:
		for _, s := range t {
			add(s)
		}
	}
	return types, nullable
}

func enumValues(node map[string]any) ([]any, bool) {
	if c, ok := node["const"]; ok {
		return []any{c}, true
	}
	values, ok := node["enum"].([]any)
	return values, ok
}

// inferTypes picks a type for a schema that names none.
func inferTypes(node map[string]any, values []any) []string {
	switch {
	case node["properties"] != nil || node["additionalProperties"] != nil || node["required"] != nil:
		return []string{"object"}
	case node["items"] != nil || node["prefixItems"] != nil || node["minItems"] != nil || node["maxItems"] != nil:
		return []string{"array"}
	case node["minLength"] != nil || node["maxLength"] != nil || node["pattern"] != nil:
		return []string{"string"}
	case node["minimum"] != nil || node["maximum"] != nil || node["multipleOf"] != nil:
		return []string{"number"}
	}
	var types []string
	for _, v := range values {
		var t string
		switch x := v.(type) {
		case string:
			t = "string"
		case bool:
			t = "boolean"
		case float64:
			t = "number"
			if x == math.Trunc(x) {
				t = "integer"
			}
		default:
			return nil
		}
		if !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	if slices.Contains(types, "number") && slices.Contains(types, "integer") {
		types = slices.DeleteFunc(types, func(t string) bool { return t == "integer" })
	}
	if len(types) == 1 {
		return types
	}
	return nil // mixed values: described, not typed
}

func isNullSchema(node map[string]any) bool {
	types, nullable := schemaTypes(node["type"])
	if nullable && len(types) == 0 {
		return true
	}
	if c, ok := node["const"]; ok && c == nil && node["type"] == nil {
		return true
	}
	if values, ok := node["enum"].([]any); ok && len(values) == 1 && values[0] == nil {
		return true
	}
	return false
}

func describeValues(values []any) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = schemaJSON(v)
	}
	if len(parts) == 1 {
		return "Must be " + parts[0] + "."
	}
	return "One of: " + strings.Join(parts, ", ") + "."
}

// schemaSummary names a value schema in a few words for a description.
func schemaSummary(node map[string]any) string {
	types, _ := schemaTypes(node["type"])
	kind := "any value"
	if len(types) > 0 {
		kind = "a " + strings.Join(types, " or ")
		if strings.ContainsAny(types[0][:1], "aeiou") {
			kind = "an " + strings.Join(types, " or ")
		}
	}
	if d := schemaText(node["description"]); d != "" {
		kind += " (" + strings.TrimSuffix(d, ".") + ")"
	}
	return kind
}

func allNonEmptyStrings(values []any) bool {
	for _, v := range values {
		if s, ok := v.(string); !ok || s == "" {
			return false
		}
	}
	return true
}

func copyCount(in, out map[string]any, keys ...string) {
	for _, k := range keys {
		if v, ok := in[k].(float64); ok && v >= 0 && v == math.Trunc(v) {
			out[k] = v
		}
	}
}

func copyNumber(in, out map[string]any, keys ...string) {
	for _, k := range keys {
		if v, ok := in[k].(float64); ok {
			out[k] = v
		}
	}
}

func schemaText(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func schemaStrings(v any) []string {
	var out []string
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, t...)
	}
	return out
}

func schemaJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func joinDescription(description string, notes []string) string {
	parts := []string{}
	if description != "" {
		parts = append(parts, description)
	}
	for _, n := range notes {
		if n = strings.TrimSpace(n); n != "" && !strings.Contains(description, n) {
			parts = append(parts, n)
		}
	}
	if len(parts) > 1 && !strings.HasSuffix(parts[0], ".") && !strings.HasSuffix(parts[0], "?") && !strings.HasSuffix(parts[0], "!") && !strings.HasSuffix(parts[0], ")") {
		parts[0] += "."
	}
	return strings.Join(parts, " ")
}

func withoutKeys(node map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(node))
	for k, v := range node {
		if !slices.Contains(keys, k) {
			out[k] = v
		}
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// GeminiSchemaProblems lists every part of a translated schema Gemini
// would reject. Tests run each registered tool through GeminiSchema and
// this check, so a new tool that breaks Gemini fails before it ships.
func GeminiSchemaProblems(raw json.RawMessage) []string {
	if raw == nil {
		return nil
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return []string{"parameters: not JSON: " + err.Error()}
	}
	var problems []string
	add := func(path, format string, args ...any) {
		problems = append(problems, path+": "+fmt.Sprintf(format, args...))
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		node, ok := v.(map[string]any)
		if !ok {
			add(path, "schema is %T, want an object", v)
			return
		}
		keys := make([]string, 0, len(node))
		for k := range node {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		typ, hasType := node["type"].(string)
		if node["type"] != nil && !hasType {
			add(path, "type %s is not a single name", schemaJSON(node["type"]))
		}
		if hasType && !geminiTypes[typ] {
			add(path, "type %q is not supported", typ)
		}
		_, hasUnion := node["anyOf"]
		if !hasType && !hasUnion {
			add(path, "schema has neither type nor anyOf")
		}
		for _, k := range keys {
			if !geminiKeywords[k] {
				add(path, "keyword %q is not supported", k)
				continue
			}
			want, scoped := geminiTypeKeywords[k]
			if scoped && !(typ == want || (want == "number" && typ == "integer")) {
				add(path, "%s is only allowed on %s, not on %q", k, want, typ)
			}
		}
		if d, ok := node["description"]; ok {
			if _, ok := d.(string); !ok {
				add(path, "description is not text")
			}
		}
		if n, ok := node["nullable"]; ok {
			if _, ok := n.(bool); !ok {
				add(path, "nullable is not true or false")
			}
		}
		if f, ok := node["format"]; ok {
			if s, _ := f.(string); !geminiFormats[typ][s] {
				add(path, "format %s is not supported on %q", schemaJSON(f), typ)
			}
		}
		for _, k := range []string{"minItems", "maxItems", "minLength", "maxLength", "minProperties", "maxProperties"} {
			if x, ok := node[k]; ok {
				if f, ok := x.(float64); !ok || f < 0 || f != math.Trunc(f) {
					add(path, "%s %s is not a whole number", k, schemaJSON(x))
				}
			}
		}
		for _, k := range []string{"minimum", "maximum"} {
			if x, ok := node[k]; ok {
				if _, ok := x.(float64); !ok {
					add(path, "%s %s is not a number", k, schemaJSON(x))
				}
			}
		}
		if e, ok := node["enum"]; ok {
			values, ok := e.([]any)
			if !ok || len(values) == 0 {
				add(path, "enum is not a list of values")
			}
			for i, x := range values {
				if s, ok := x.(string); !ok || s == "" {
					add(fmt.Sprintf("%s.enum[%d]", path, i), "value %s is not a non-empty string", schemaJSON(x))
				}
			}
		}
		if typ == "array" {
			if items, ok := node["items"]; !ok {
				add(path, "array has no items")
			} else {
				walk(path+".items", items)
			}
		}
		if p, ok := node["properties"]; ok {
			props, ok := p.(map[string]any)
			if !ok || len(props) == 0 {
				add(path, "properties must be a non-empty object")
			}
			names := make([]string, 0, len(props))
			for name := range props {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				walk(path+".properties."+name, props[name])
			}
		}
		if r, ok := node["required"]; ok {
			list, ok := r.([]any)
			if !ok {
				add(path, "required is not a list")
			}
			props, _ := node["properties"].(map[string]any)
			for _, x := range list {
				name, ok := x.(string)
				if _, declared := props[name]; !ok || !declared {
					add(path, "required %s is not a declared property", schemaJSON(x))
				}
			}
		}
		if u, ok := node["anyOf"]; ok {
			list, ok := u.([]any)
			if !ok || len(list) == 0 {
				add(path, "anyOf must be a non-empty list")
			}
			for i, b := range list {
				walk(fmt.Sprintf("%s.anyOf[%d]", path, i), b)
			}
		}
	}
	walk("parameters", root)
	if node, ok := root.(map[string]any); ok && node["type"] != "object" {
		add("parameters", "top level must be an object")
	}
	return problems
}
