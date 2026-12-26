package llm

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// geminiProperty translates a one-property tool schema and returns that
// property, failing on anything Gemini would reject.
func geminiProperty(t *testing.T, root string) map[string]any {
	t.Helper()
	out := GeminiSchema(json.RawMessage(root))
	if out == nil {
		t.Fatalf("GeminiSchema(%s) = nil", root)
	}
	if problems := GeminiSchemaProblems(out); len(problems) > 0 {
		t.Fatalf("GeminiSchema(%s) = %s\nGemini would reject it:\n%s", root, out, strings.Join(problems, "\n"))
	}
	var parsed struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed.Properties["x"]
}

func wantJSON(t *testing.T, got map[string]any, want string) {
	t.Helper()
	var w map[string]any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, w) {
		g, _ := json.Marshal(got)
		t.Fatalf("got %s\nwant %s", g, want)
	}
}

// #1711: the quality limits' maxHeight enum is integers, which Gemini
// rejects ("enum[0] (TYPE_STRING), 0") on every agent turn.
func TestGeminiSchemaMovesNumericEnumIntoDescription(t *testing.T) {
	root := `{"type":"object","additionalProperties":false,"properties":{"defaultLimits":{
		"type":"object","additionalProperties":false,"description":"Home fallback limits. Replaces the row's limits. Pass {} to clear them.",
		"properties":{
			"maxHeight":{"type":"integer","enum":[0,480,720,1080,2160]},
			"maxBitrateKbps":{"type":"integer","description":"Maximum bitrate in kbps (0 leaves bitrate unchanged)","minimum":0,"maximum":1000000},
			"stereoAudio":{"type":"boolean","description":"Convert surround audio to stereo"}}}}}`
	out := GeminiSchema(json.RawMessage(root))
	if problems := GeminiSchemaProblems(out); len(problems) > 0 {
		t.Fatalf("Gemini would reject %s:\n%s", out, strings.Join(problems, "\n"))
	}
	var parsed struct {
		Properties map[string]struct {
			Description string                    `json:"description"`
			Properties  map[string]map[string]any `json:"properties"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	limits := parsed.Properties["defaultLimits"]
	wantJSON(t, limits.Properties["maxHeight"], `{"type":"integer","description":"One of: 0, 480, 720, 1080, 2160."}`)
	wantJSON(t, limits.Properties["maxBitrateKbps"], `{"type":"integer","description":"Maximum bitrate in kbps (0 leaves bitrate unchanged)","minimum":0,"maximum":1000000}`)
	if limits.Description != "Home fallback limits. Replaces the row's limits. Pass {} to clear them." {
		t.Fatalf("limits description = %q", limits.Description)
	}
	if strings.Contains(string(out), "additionalProperties") {
		t.Fatalf("additionalProperties survived: %s", out)
	}
}

func TestGeminiSchemaTranslatesEveryUnsupportedForm(t *testing.T) {
	wrap := func(x string) string { return `{"type":"object","properties":{"x":` + x + `}}` }
	cases := []struct{ name, in, want string }{
		{"string enum stays", `{"type":"string","enum":["a","b"]}`, `{"type":"string","enum":["a","b"]}`},
		{"empty string enum value", `{"type":"string","enum":["","night"]}`, `{"type":"string","description":"One of: \"\", \"night\"."}`},
		{"boolean enum", `{"type":"boolean","enum":[true]}`, `{"type":"boolean","description":"Must be true."}`},
		{"string const", `{"const":"on"}`, `{"type":"string","enum":["on"]}`},
		{"number const", `{"const":5,"description":"Version"}`, `{"type":"integer","description":"Version. Must be 5."}`},
		{"nullable type array", `{"type":["string","null"],"maxLength":5}`, `{"type":"string","nullable":true,"maxLength":5}`},
		{"type array splits", `{"type":["string","integer"],"description":"Id"}`, `{"description":"Id","anyOf":[{"type":"string"},{"type":"integer"}]}`},
		{"oneOf becomes anyOf", `{"oneOf":[{"type":"string"},{"type":"null"},{"type":"integer","minimum":1}]}`, `{"nullable":true,"anyOf":[{"type":"string"},{"type":"integer","minimum":1}]}`},
		{"allOf merges", `{"allOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},{"properties":{"b":{"type":"integer"}}}]}`,
			`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"integer"}},"required":["a"]}`},
		{"unsupported format", `{"type":"string","format":"uri"}`, `{"type":"string","description":"Format: uri."}`},
		{"supported format", `{"type":"string","format":"date-time"}`, `{"type":"string","format":"date-time"}`},
		{"integer format", `{"type":"integer","format":"uint8"}`, `{"type":"integer","description":"Format: uint8."}`},
		{"pattern", `{"type":"string","pattern":"^VD-[A-Z]{4}$"}`, `{"type":"string","description":"Must match the pattern ^VD-[A-Z]{4}$."}`},
		{"default and title", `{"type":"integer","title":"Page","default":1}`, `{"type":"integer","description":"Page. Default: 1."}`},
		{"exclusive bounds", `{"type":"number","exclusiveMinimum":0,"multipleOf":0.5}`, `{"type":"number","description":"Greater than 0. A multiple of 0.5."}`},
		{"bounds on the wrong type", `{"type":"string","minimum":1,"minItems":2}`, `{"type":"string"}`},
		{"free-form map", `{"type":"object","additionalProperties":{"type":"integer"}}`, `{"type":"object","description":"Any keys; each value is an integer."}`},
		{"empty properties", `{"type":"object","properties":{},"required":["gone"]}`, `{"type":"object"}`},
		{"required names a missing property", `{"type":"object","properties":{"a":{"type":"string"}},"required":["a","b"]}`, `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`},
		{"unique items", `{"type":"array","items":{"type":"string"},"uniqueItems":true}`, `{"type":"array","items":{"type":"string"},"description":"Items must be unique."}`},
		{"tuple items", `{"type":"array","prefixItems":[{"type":"string"}]}`, `{"type":"array","items":{"type":"string"}}`},
		{"unknown keywords", `{"type":"string","$comment":"x","examples":["a"],"deprecated":true,"readOnly":true}`, `{"type":"string"}`},
		{"inferred object", `{"properties":{"a":{"type":"boolean"}}}`, `{"type":"object","properties":{"a":{"type":"boolean"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantJSON(t, geminiProperty(t, wrap(tc.in)), tc.want)
		})
	}
}

func TestGeminiSchemaGivesUntypedValuesEveryType(t *testing.T) {
	for _, in := range []string{
		`{"type":"object","properties":{"x":{}}}`,
		`{"type":"object","properties":{"x":true}}`,
		`{"type":"object","properties":{"x":{"type":"array"}}}`,
		`{"type":"object","properties":{"x":{"enum":["a",1]}}}`,
	} {
		x := geminiProperty(t, in)
		if x["type"] == "array" {
			x, _ = x["items"].(map[string]any)
		}
		if branches, _ := x["anyOf"].([]any); len(branches) != 5 {
			t.Fatalf("%s: want an anyOf over every type, got %v", in, x)
		}
	}
	if x := geminiProperty(t, `{"type":"object","properties":{"x":{"enum":["a",1]}}}`); x["description"] != `One of: "a", 1.` {
		t.Fatalf("mixed enum description = %v", x["description"])
	}
	// false allows nothing, so the property is left out.
	out := GeminiSchema(json.RawMessage(`{"type":"object","properties":{"x":false,"y":{"type":"string"}}}`))
	if strings.Contains(string(out), `"x"`) || !strings.Contains(string(out), `"y"`) {
		t.Fatalf("false property not dropped: %s", out)
	}
}

func TestGeminiSchemaInlinesRefs(t *testing.T) {
	x := geminiProperty(t, `{"type":"object","$defs":{"id":{"type":"integer","enum":[1,2]}},
		"properties":{"x":{"$ref":"#/$defs/id","description":"Pick one"}}}`)
	wantJSON(t, x, `{"type":"integer","description":"Pick one. One of: 1, 2."}`)

	x = geminiProperty(t, `{"type":"object","definitions":{"s":{"type":"string"}},"properties":{"x":{"type":"array","items":{"$ref":"#/definitions/s"}}}}`)
	wantJSON(t, x, `{"type":"array","items":{"type":"string"}}`)

	x = geminiProperty(t, `{"type":"object","properties":{"x":{"$ref":"https://example.com/other.json"}}}`)
	if x["description"] != "See https://example.com/other.json." {
		t.Fatalf("unresolved ref = %v", x)
	}

	// A recursive schema stops at its first repeat instead of looping.
	out := GeminiSchema(json.RawMessage(`{"type":"object","$defs":{"node":{"type":"object","properties":{
		"name":{"type":"string"},"children":{"type":"array","items":{"$ref":"#/$defs/node"}}}}},
		"properties":{"x":{"$ref":"#/$defs/node"}}}`))
	if problems := GeminiSchemaProblems(out); len(problems) > 0 {
		t.Fatalf("recursive schema: %s\n%s", out, strings.Join(problems, "\n"))
	}
	if strings.Contains(string(out), "$ref") || strings.Contains(string(out), "$defs") {
		t.Fatalf("refs survived: %s", out)
	}
}

func TestGeminiSchemaOmitsParametersForToolsWithoutArguments(t *testing.T) {
	for _, in := range []string{
		``,
		`{"type":"object","properties":{},"additionalProperties":false}`,
		`{"type":"object","additionalProperties":false}`,
	} {
		if out := GeminiSchema(json.RawMessage(in)); out != nil {
			t.Fatalf("GeminiSchema(%q) = %s, want nil", in, out)
		}
	}
	// Alternatives over the whole input stay with server validation; the
	// declared properties are still sent.
	out := GeminiSchema(json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"anyOf":[{"required":["a"]},{"required":["b"]}]}`))
	if problems := GeminiSchemaProblems(out); out == nil || len(problems) > 0 {
		t.Fatalf("top-level anyOf: %s %v", out, problems)
	}
}

// The check must catch what Gemini rejects, or the all-tools tests that
// rely on it would pass a broken schema.
func TestGeminiSchemaProblemsCatchesRejectedSchemas(t *testing.T) {
	for _, bad := range []string{
		`{"type":"object","properties":{"maxHeight":{"type":"integer","enum":[0,480]}}}`,
		`{"type":"object","properties":{"x":{"type":"string","enum":[""]}}}`,
		`{"type":"object","properties":{"x":{"type":"object","additionalProperties":false,"properties":{"y":{"type":"string"}}}}}`,
		`{"type":"object","properties":{"x":{"type":["string","null"]}}}`,
		`{"type":"object","properties":{"x":{"type":"string","format":"uri"}}}`,
		`{"type":"object","properties":{"x":{"type":"string","const":"a"}}}`,
		`{"type":"object","properties":{"x":{"$ref":"#/$defs/a"}}}`,
		`{"type":"object","properties":{"x":{"type":"array"}}}`,
		`{"type":"object","properties":{"x":{"type":"object","properties":{}}}}`,
		`{"type":"object","properties":{"x":{"type":"string","minItems":1}}}`,
		`{"type":"object","properties":{"x":{"type":"string"}},"required":["y"]}`,
		`{"type":"object","properties":{"x":{}}}`,
		`{"type":"object","properties":{"x":{"oneOf":[{"type":"string"}]}}}`,
	} {
		if len(GeminiSchemaProblems(json.RawMessage(bad))) == 0 {
			t.Errorf("no problem reported for %s", bad)
		}
	}
}
