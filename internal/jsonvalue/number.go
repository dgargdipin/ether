package jsonvalue

import (
	"encoding/json"
	"math/big"
)

// TruncInt64 converts a JSON number to an int64, truncating towards zero.
func TruncInt64(n json.Number) (int64, bool) {
	if i, err := n.Int64(); err == nil {
		return i, true
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok {
		return 0, false
	}
	i := new(big.Int).Quo(r.Num(), r.Denom())
	return i.Int64(), i.IsInt64()
}
