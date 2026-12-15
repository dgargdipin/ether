package openapi

import (
	"fmt"
	"strings"
	"testing"
)

func TestResponseValidation(t *testing.T) {
	spec := []byte(`{"openapi":"3.0.3","paths":{"/Items/{id}":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Item"}}}}}}}},"components":{"schemas":{"Item":{"type":"object","required":["Id"],"properties":{"Id":{"type":"string"},"Size":{"type":"integer"}}}}}}`)
	d, err := Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		status int
		body   string
		bad    bool
	}{{200, `{"Id":"abc","Size":2}`, false}, {200, `{"Size":2}`, true}, {200, `{"Id":1}`, true}, {404, `{}`, true}}
	for _, c := range cases {
		err = d.Validate("GET", "/Items/123", c.status, "application/json", []byte(c.body))
		if (err != nil) != c.bad {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if err = d.Validate("GET", "/Items/123", 200, "text/plain", []byte(`{"Id":"abc"}`)); err == nil {
		t.Fatal("undocumented media type accepted")
	}
	if err = d.Validate("GET", "/Videos/abc/master.m3u8", 200, "application/vnd.apple.mpegurl", []byte("#EXTM3U")); err != nil {
		t.Fatal(err)
	}
}
func TestSwagger2(t *testing.T) {
	d, err := Parse([]byte(`{"swagger":"2.0","paths":{"/health":{"get":{"responses":{"200":{"schema":{"type":"array","items":{"type":"string"}}}}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Validate("GET", "/health", 200, "application/json", []byte(`["ok"]`)); err != nil {
		t.Fatal(err)
	}
	if err = d.Validate("GET", "/health", 200, "application/json", []byte(`[1]`)); err == nil {
		t.Fatal("bad item accepted")
	}
}

func TestLiteralPathPrecedence(t *testing.T) {
	spec := []byte(`{"openapi":"3.0.3","paths":{"/Users/Public":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"type":"array"}}}}}}},"/Users/{userId}":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"type":"object"}}}}}}}}}`)
	d, err := Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Validate("GET", "/Users/Public", 200, "application/json", []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := d.Validate("GET", "/Users/123", 200, "application/json", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAPI31NullableTypeUnion(t *testing.T) {
	doc, err := Parse([]byte(`{"openapi":"3.1.0","paths":{"/x":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"type":"object","required":["age"],"properties":{"age":{"type":["integer","null"]}}}}}}}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = doc.Validate("GET", "/x", 200, "application/json", []byte(`{"age":null}`)); err != nil {
		t.Fatal(err)
	}
	if err = doc.Validate("GET", "/x", 200, "application/json", []byte(`{"age":"invalid"}`)); err == nil {
		t.Fatal("invalid union type accepted")
	}
}

func TestResponseSchemaKeywords(t *testing.T) {
	for _, tc := range []struct {
		name, version, schema, body, problem string
	}{
		{"live latency above zero", "3.1.0", `{"type":"number","exclusiveMinimum":0}`, "0.001", ""},
		{"live latency equal to zero", "3.1.0", `{"type":"number","exclusiveMinimum":0}`, "0", "below minimum (exclusive)"},
		{"live latency below zero", "3.1.0", `{"type":"number","exclusiveMinimum":0}`, "-1", "below minimum (exclusive)"},
		{"numeric upper bound equality", "3.1.0", `{"exclusiveMaximum":2}`, "2.0", "above maximum (exclusive)"},
		{"boolean lower bound equality", "3.0.4", `{"minimum":0,"exclusiveMinimum":true}`, "0", "below minimum"},
		{"boolean upper bound equality", "3.0.4", `{"maximum":2,"exclusiveMaximum":true}`, "2", "above maximum"},
		{"boolean modifier disabled", "3.0.4", `{"minimum":0,"exclusiveMinimum":false}`, "0", ""},
		{"boolean modifier in 3.1", "3.1.0", `{"minimum":0,"exclusiveMinimum":true}`, "1", "unsupported schema constraint exclusiveMinimum"},
		{"at object limit", "3.1.0", `{"maxProperties":1,"additionalProperties":{"type":"integer"}}`, `{"a":1}`, ""},
		{"over object limit", "3.1.0", `{"maxProperties":1,"additionalProperties":{"type":"integer"}}`, `{"a":1,"b":2}`, "too many properties"},
		{"under object limit", "3.1.0", `{"minProperties":1}`, `{}`, "too few properties"},
		{"informational keywords", "3.1.0", `{"type":"string","format":"uri","patternDescription":"URI","contentSchema":{"type":"object"}}`, `"abc"`, ""},
		{"unknown branch", "3.1.0", `{"oneOf":[{"type":"integer"},{"customConstraint":true}]}`, "1", "unsupported schema constraint customConstraint"},
		{"unimplemented assertion", "3.1.0", `{"not":{"type":"integer"}}`, "1", "unsupported schema constraint not"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := fmt.Sprintf(`{"openapi":%q,"paths":{"/x":{"get":{"responses":{"200":{"content":{"application/json":{"schema":%s}}}}}}}}`, tc.version, tc.schema)
			d, err := Parse([]byte(spec))
			if err != nil {
				t.Fatal(err)
			}
			body := []byte(tc.body)
			err = d.Validate("GET", "/x", 200, "application/json", body)
			if tc.problem == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Errorf("Validate = %v, want error containing %q", err, tc.problem)
			}
			if valid := d.ValidExtra("GET", "/x", 200, "application/json", body, "$"); valid != (tc.problem == "") {
				t.Errorf("ValidExtra = %t, Validate = %v", valid, err)
			}
		})
	}
}
