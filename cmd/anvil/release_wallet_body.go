package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// duplicateJSONMember reports whether any JSON object in body repeats a member
// name. It walks tokens so nested objects are checked before decoding to maps.
func duplicateJSONMember(body []byte) (bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	duplicate, err := duplicateJSONValue(decoder)
	if err != nil || duplicate {
		return duplicate, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return false, errors.New("additional JSON value")
		}
		return false, err
	}
	return false, nil
}

func duplicateJSONValue(decoder *json.Decoder) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return false, nil
	}
	switch delimiter {
	case '{':
		members := make(map[string]struct{})
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return false, err
			}
			name, ok := key.(string)
			if !ok {
				return false, errors.New("object member is not a string")
			}
			if _, exists := members[name]; exists {
				return true, nil
			}
			members[name] = struct{}{}
			if duplicate, err := duplicateJSONValue(decoder); err != nil || duplicate {
				return duplicate, err
			}
		}
		return closeJSONContainer(decoder, '}')
	case '[':
		for decoder.More() {
			if duplicate, err := duplicateJSONValue(decoder); err != nil || duplicate {
				return duplicate, err
			}
		}
		return closeJSONContainer(decoder, ']')
	default:
		return false, errors.New("unexpected JSON delimiter")
	}
}

func closeJSONContainer(decoder *json.Decoder, want json.Delim) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, err
	}
	if token != want {
		return false, errors.New("unexpected JSON delimiter")
	}
	return false, nil
}
