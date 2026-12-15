package jsonvalue

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// DecodeJSON parses one complete JSON value and preserves number precision.
func DecodeJSON(b []byte) (any, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after JSON value at byte %d", dec.InputOffset())
	}
	return v, nil
}
