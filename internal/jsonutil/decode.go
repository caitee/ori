// Package jsonutil provides JSON decoding that preserves numbers in untyped fields.
package jsonutil

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Unmarshal decodes one JSON value, retaining json.Number in interface fields.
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
