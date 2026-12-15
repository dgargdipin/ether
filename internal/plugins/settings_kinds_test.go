package plugins

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestSettingKindsTextareaColorRows(t *testing.T) {
	schema := json.RawMessage(`{"groups":[{"id":"looks","title":"Looks","fields":[
		{"key":"css","kind":"textarea","label":"CSS","code":true,"lines":8},
		{"key":"accent","kind":"color","label":"Colour"},
		{"key":"birthdays","kind":"rows","label":"Birthdays","columns":[
			{"key":"name","kind":"text","label":"Name","required":true},
			{"key":"viewer","kind":"viewer","label":"Who sees it"},
			{"key":"accent","kind":"color","label":"Colour"},
			{"key":"look","kind":"textarea","label":"CSS"}
		]}
	]}]}`)
	if err := LintSettingsSchema(schema); err != nil {
		t.Fatalf("lint: %v", err)
	}
	for name, bad := range map[string]string{
		"no columns":    `{"groups":[{"id":"g","title":"G","fields":[{"key":"r","kind":"rows","label":"R"}]}]}`,
		"missing key":   `{"groups":[{"id":"g","title":"G","fields":[{"key":"r","kind":"rows","label":"R","columns":[{"kind":"text","label":"X"}]}]}]}`,
		"nested rows":   `{"groups":[{"id":"g","title":"G","fields":[{"key":"r","kind":"rows","label":"R","columns":[{"key":"x","kind":"rows","label":"X","columns":[{"key":"y","kind":"text","label":"Y"}]}]}]}]}`,
		"secret column": `{"groups":[{"id":"g","title":"G","fields":[{"key":"r","kind":"rows","label":"R","columns":[{"key":"x","kind":"secret","label":"X"}]}]}]}`,
	} {
		if err := LintSettingsSchema(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	ok := map[string]any{
		"css":       ".ether-season::before{}",
		"accent":    "#e3424f",
		"birthdays": []any{map[string]any{"name": "Esmail EL BoB", "viewer": float64(1), "accent": "#e3424f"}},
	}
	if err := validateSettingsValues(schema, ok); err != nil {
		t.Fatalf("valid values: %v", err)
	}
	if err := validateSettingsValues(schema, map[string]any{"accent": ""}); err != nil {
		t.Fatalf("empty colour: %v", err)
	}
	for name, values := range map[string]map[string]any{
		"colour word":       {"accent": "red"},
		"short hex":         {"accent": "#fff"},
		"textarea num":      {"css": float64(3)},
		"huge css":          {"css": strings.Repeat("a", maxTextareaBytes+1)},
		"rows string":       {"birthdays": "x"},
		"row not obj":       {"birthdays": []any{"x"}},
		"row missing req":   {"birthdays": []any{map[string]any{"viewer": float64(1)}}},
		"row bad colour":    {"birthdays": []any{map[string]any{"name": "A", "accent": "red"}}},
		"row huge textarea": {"birthdays": []any{map[string]any{"name": "A", "look": strings.Repeat("a", maxTextareaBytes+1)}}},
	} {
		if err := validateSettingsValues(schema, values); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := make([]any, maxRows+1)
	for i := range many {
		many[i] = map[string]any{"name": "A"}
	}
	if err := validateSettingsValues(schema, map[string]any{"birthdays": many}); err == nil {
		t.Error("too many rows accepted")
	}

	raw, err := os.ReadFile("../../sdk/typescript/testdata/settings-normalization.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Schema json.RawMessage
		Cases  []struct {
			Input, Settings map[string]any
			Errors          map[string]string
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, example := range fixture.Cases {
		values := NonSecretSettings(example.Input, fixture.Schema, nil)
		problems := map[string]string{}
		if err := validateSettingsValues(fixture.Schema, values); err != nil {
			var validation *ValidationError
			if !errors.As(err, &validation) {
				t.Fatal(err)
			}
			for _, field := range validation.Fields {
				problems[field.Field] = field.Message
			}
		}
		if !maps.Equal(problems, example.Errors) || !reflect.DeepEqual(values, example.Settings) {
			t.Errorf("input %v: normalized %v, errors %v; want %v, %v", example.Input, values, problems, example.Settings, example.Errors)
		}
	}

}
