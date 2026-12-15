package openapi

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
)

// decimal stores a normalized coefficient and base-ten exponent. It never
// expands large exponents into large integers just to compare two values.
type decimal struct {
	sign     int
	digits   string
	exponent big.Int
}

func number(value any) (decimal, bool) {
	var result decimal
	raw, ok := value.(json.Number)
	if !ok {
		return result, false
	}
	mantissa, exponent, hasExponent := strings.Cut(strings.ToLower(string(raw)), "e")
	if hasExponent {
		if _, ok := result.exponent.SetString(exponent, 10); !ok {
			return decimal{}, false
		}
	}
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return decimal{digits: "0"}, true
	}
	result.digits = strings.TrimRight(digits, "0")
	result.exponent.Add(&result.exponent, big.NewInt(int64(len(digits)-len(result.digits)-len(fraction))))
	result.sign = 1
	if negative {
		result.sign = -1
	}
	return result, true
}

func (n decimal) cmp(other decimal) int {
	if n.sign != other.sign {
		return n.sign - other.sign
	}
	if n.sign == 0 {
		return 0
	}
	var order, otherOrder big.Int
	order.Add(&n.exponent, big.NewInt(int64(len(n.digits))))
	otherOrder.Add(&other.exponent, big.NewInt(int64(len(other.digits))))
	if cmp := order.Cmp(&otherOrder); cmp != 0 {
		return n.sign * cmp
	}
	// With equal orders, lexicographic order is equivalent to padding
	// the shorter coefficient with zeros because trailing zeros are stripped.
	return n.sign * strings.Compare(n.digits, other.digits)
}

func (n decimal) multipleOf(divisor decimal) bool {
	if n.sign == 0 {
		return true
	}
	var exponent, coefficient, denominator big.Int
	exponent.Sub(&n.exponent, &divisor.exponent)
	if exponent.Sign() < 0 {
		return false
	}
	coefficient.SetString(n.digits, 10)
	denominator.SetString(divisor.digits, 10)
	var power big.Int
	power.Exp(big.NewInt(10), &exponent, &denominator)
	coefficient.Mul(&coefficient, &power).Mod(&coefficient, &denominator)
	return coefficient.Sign() == 0
}

func (n decimal) json() json.Number {
	prefix := ""
	if n.sign < 0 {
		prefix = "-"
	}
	return json.Number(prefix + n.digits + "e" + n.exponent.String())
}

func canonicalValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		n, _ := number(v)
		return n.json()
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = canonicalValue(child)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[k] = canonicalValue(child)
		}
		return out
	default:
		return value
	}
}

// valueKey preserves JSON types and normalizes object key order and numbers.
func valueKey(value any) string {
	encoded, _ := json.Marshal(canonicalValue(value))
	return string(encoded)
}

func (d *Document) checkNumber(s map[string]any, n decimal, path string) error {
	for _, bound := range []struct {
		inclusive, exclusive, message string
		direction                     int
	}{
		{"minimum", "exclusiveMinimum", "below minimum", -1},
		{"maximum", "exclusiveMaximum", "above maximum", 1},
	} {
		if value, ok := s[bound.inclusive]; ok {
			limit, valid := number(value)
			if !valid {
				return unsupported(path, bound.inclusive)
			}
			order := n.cmp(limit) * bound.direction
			if order > 0 || (order == 0 && !d.is31() && s[bound.exclusive] == true) {
				return fmt.Errorf("%s: %s", path, bound.message)
			}
		}
		if value, ok := s[bound.exclusive]; ok {
			if d.is31() {
				limit, valid := number(value)
				if !valid {
					return unsupported(path, bound.exclusive)
				}
				if n.cmp(limit)*bound.direction >= 0 {
					return fmt.Errorf("%s: %s (exclusive)", path, bound.message)
				}
			} else if exclusive, valid := value.(bool); !valid || (exclusive && s[bound.inclusive] == nil) {
				return unsupported(path, bound.exclusive)
			}
		}
	}
	if value, ok := s["multipleOf"]; ok {
		divisor, valid := number(value)
		if !valid || divisor.sign <= 0 {
			return unsupported(path, "multipleOf")
		}
		if !n.multipleOf(divisor) {
			return fmt.Errorf("%s: value is not a multiple of %s", path, value)
		}
	}
	return nil
}
