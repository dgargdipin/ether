package plugins

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// validateSettingsValues normalizes declared settings in place. The caller
// uses a fresh candidate, so a rejected edit leaves the saved values intact.
func validateSettingsValues(schema json.RawMessage, values map[string]any) error {
	var doc map[string]any
	if json.Unmarshal(schema, &doc) != nil {
		return nil
	}
	var problems []FieldError
	visitSettingsFields(doc, func(key string, field map[string]any) {
		problems = append(problems, normalizeSetting(values, key, "/"+key, field)...)
	})
	if len(problems) != 0 {
		return &ValidationError{problems}
	}
	return nil
}

const (
	maxTextareaBytes = 64 << 10
	maxRows          = 200
)

func normalizeSetting(values map[string]any, key, ptr string, field map[string]any) []FieldError {
	kind, _ := field["kind"].(string)
	if kind == "" || kind == "group" {
		return nil
	}
	v := values[key]
	if v == nil || v == "" {
		if required, _ := field["required"].(bool); required {
			return []FieldError{{ptr, "is required"}}
		}
		return nil
	}
	problem := func(message string) []FieldError {
		return []FieldError{{ptr, message}}
	}
	switch kind {
	case "number", "bytes", "viewer":
		num := settingNumber(v)
		if math.IsNaN(num) || math.IsInf(num, 0) {
			return problem("must be a number")
		}
		values[key] = num
		if min, ok := field["min"].(float64); ok && num < min {
			return problem("must be at least " + settingNumberText(min))
		}
		if max, ok := field["max"].(float64); ok && num > max {
			return problem("must be at most " + settingNumberText(max))
		}
	case "list", "multiSelect", "orderedList":
		if _, ok := v.([]any); !ok {
			return problem("must be a list")
		}
	case "secret":
		if _, ok := v.(string); !ok {
			return problem("must be text")
		}
	case "text", "language", "textarea":
		text, ok := v.(string)
		if !ok {
			return problem("must be text")
		}
		if len(text) > maxTextareaBytes {
			return problem("is longer than 64 KB")
		}
	case "color":
		if text, ok := v.(string); !ok || !validHexColor(text) {
			return problem("must be a colour like #e3424f")
		}
	case "bool":
		if _, ok := v.(bool); !ok {
			return problem("must be true or false")
		}
	case "url":
		if text, ok := v.(string); !ok || (!strings.HasPrefix(text, "http://") && !strings.HasPrefix(text, "https://")) {
			return problem("must be an http or https URL")
		}
	case "rows":
		rows, ok := v.([]any)
		if !ok {
			return problem("must be a list of rows")
		}
		if len(rows) > maxRows {
			return problem("has too many rows")
		}
		normalized := make([]any, len(rows))
		columns, _ := field["columns"].([]any)
		var problems []FieldError
		for i, value := range rows {
			row, ok := value.(map[string]any)
			if !ok || row == nil {
				return problem("must be a list of rows")
			}
			row = maps.Clone(row)
			for _, raw := range columns {
				column, _ := raw.(map[string]any)
				if name, ok := firstString(column, "key", "name", "id", "field"); ok {
					problems = append(problems, normalizeSetting(row, name, fmt.Sprintf("%s/%d/%s", ptr, i, name), column)...)
				}
			}
			normalized[i] = row
		}
		values[key] = normalized
		return problems
	}
	return nil
}

var settingDecimal = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
var settingRadix = regexp.MustCompile(`^0(?:[xX][0-9a-fA-F]+|[oO][0-7]+|[bB][01]+)$`)

// Keep the SDK's numeric coercion for JSON values, including numeric text,
// booleans, and arrays whose string representation is a number.
func settingNumber(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case bool:
		if v {
			return 1
		}
		return 0
	case json.Number:
		return settingNumber(string(v))
	case []any:
		return settingNumber(settingArrayText(v))
	case string:
		v = strings.Trim(v, "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
		switch {
		case v == "":
			return 0
		case settingDecimal.MatchString(v):
			n, _ := strconv.ParseFloat(v, 64)
			return n
		case settingRadix.MatchString(v):
			n, _ := new(big.Int).SetString(v, 0)
			f, _ := n.Float64()
			return f
		}
	}
	return math.NaN()
}

func settingArrayText(values []any) string {
	// Two or more elements always introduce a comma, which Number rejects.
	switch len(values) {
	case 0:
		return ""
	case 1:
		switch v := values[0].(type) {
		case nil:
			return ""
		case string:
			return v
		case float64:
			return settingNumberText(v)
		case json.Number:
			return string(v)
		case int:
			return strconv.Itoa(v)
		case int64:
			return strconv.FormatInt(v, 10)
		case []any:
			return settingArrayText(v)
		}
	}
	return ","
}

func settingNumberText(v float64) string {
	// The JSON encoder uses the same decimal/exponent thresholds as JavaScript.
	b, _ := json.Marshal(v)
	return string(b)
}

func validHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for _, c := range s[1:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
