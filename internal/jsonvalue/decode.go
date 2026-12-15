// Package jsonvalue decodes JSON containing untyped values.
package jsonvalue

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Unmarshal preserves untyped numbers as json.Number and accepts a single JSON value.
func Unmarshal(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if len(bytes.Trim(data[dec.InputOffset():], " \t\r\n")) != 0 {
		return errors.New("unexpected data after JSON value")
	}
	return nil
}
