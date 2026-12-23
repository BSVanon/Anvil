package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

var errInvalid = errors.New("invalid JSON envelope")

// Decode checks the envelope before decoding into a typed destination.
func Decode(data []byte, dest any, allowNull bool) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := checkJSON(d, 0, allowNull); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(dest) != nil || d.Decode(new(any)) != io.EOF {
		return errInvalid
	}
	return nil
}

func checkJSON(d *json.Decoder, depth int, allowNull bool) error {
	if depth > 8 {
		return errInvalid
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	open, ok := token.(json.Delim)
	if !ok {
		if token == nil && !allowNull {
			return errInvalid
		}
		return nil
	}
	seen := make(map[string]bool)
	for d.More() {
		if open == '{' {
			token, err = d.Token()
			key, ok := token.(string)
			if err != nil || !ok || key != strings.ToLower(key) || seen[key] {
				return errInvalid
			}
			seen[key] = true
		}
		if err := checkJSON(d, depth+1, allowNull); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
