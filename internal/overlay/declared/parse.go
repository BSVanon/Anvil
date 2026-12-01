package declared

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

const (
	maxFileBytes        = 64 << 10
	maxJSONDepth        = 12
	maxRules            = 8
	maxTemplateParts    = 64
	maxTemplateLiteral  = 8 << 10
	maxPartLength       = 64 << 10
	maxCaptures         = 32
	maxChecks           = 16
	maxJSONPathDepth    = 8
	maxRecord           = 16
	maxIndexes          = 8
	maxSelectors        = 12
	maxPaging           = 1000
	maxDocumentation    = 16 << 10
	maxMetadataString   = 256
	maxMetadataURL      = 2048
	maxTotalCaptures    = 64
	maxTotalChecks      = 32
	maxCryptoChecks     = 4
	maxJSONCaptures     = 8
	maxJSONPathSteps    = 128
	maxTemplateVariable = 256 << 10
	maxInValues         = 64
	maxExclusiveGroups  = 8
	maxExclusiveMembers = 8
	maxFields           = 64
	maxIgnoredFields    = 8
	maxLegacyFields     = 32
	maxJSONKeyBytes     = 64
	maxShapeSegments    = 4
	maxCaptureJSON      = 16 << 10
	maxCaptureJSONDepth = 8
)

const maxTypedRecordFields = 16
const maxNestedTemplateChain = 2
const maxDelimiterBytes = 64

// Parse strictly decodes and statically validates one declaration.
func Parse(data []byte) (*Declaration, error) {
	if len(data) > maxFileBytes {
		return nil, fail(CodeCapExceeded, "file cap is %d bytes", maxFileBytes)
	}
	if !utf8.Valid(data) {
		return nil, fail(CodeInvalid, "JSON is not valid UTF-8")
	}
	if err := scanJSON(data); err != nil {
		return nil, err
	}
	if err := validateExactJSONMembers(data, (*Declaration)(nil)); err != nil {
		return nil, err
	}

	var envelope struct {
		AnvilTopic *int `json:"anvil_topic"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fail(CodeInvalid, "decode version: %v", err)
	}
	if envelope.AnvilTopic == nil {
		return nil, fail(CodeUnsupportedVersion, "anvil_topic is required")
	}
	if *envelope.AnvilTopic != 1 {
		return nil, fail(CodeUnsupportedVersion, "anvil_topic %d is not supported", *envelope.AnvilTopic)
	}

	var declaration Declaration
	if err := decodeStrict(data, &declaration); err != nil {
		var typed *Error
		if errors.As(err, &typed) {
			return nil, typed
		}
		return nil, fail(CodeInvalid, "declaration cannot be decoded")
	}
	if err := validateDeclaration(validationRoot(), &declaration); err != nil {
		return nil, err
	}
	return &declaration, nil
}

func decodeStrict(data []byte, value any) error {
	if err := validateExactJSONMembers(data, value); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	return expectEOF(dec)
}

func expectEOF(dec *json.Decoder) error {
	var trailing any
	err := dec.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("trailing JSON data")
	}
	return err
}

func scanJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	isObject, err := scanJSONValue(dec, 1, maxJSONDepth)
	if err != nil {
		return err
	}
	if !isObject {
		return fail(CodeInvalid, "declaration must be a JSON object")
	}
	if err := expectEOF(dec); err != nil {
		return fail(CodeInvalid, "%v", err)
	}
	return nil
}

func scanJSONValue(dec *json.Decoder, depth, maximum int) (bool, error) {
	token, err := dec.Token()
	if err != nil {
		return false, fail(CodeInvalid, "invalid JSON: %v", err)
	}
	delim, container := token.(json.Delim)
	if !container {
		return false, nil
	}
	if depth > maximum {
		return false, fail(CodeCapExceeded, "JSON depth cap is %d", maximum)
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return false, fail(CodeInvalid, "invalid JSON object: %v", err)
			}
			key, ok := keyToken.(string)
			if !ok {
				return false, fail(CodeInvalid, "JSON object key is not a string")
			}
			if _, exists := seen[key]; exists {
				return false, fail(CodeInvalid, "duplicate JSON key %q at depth %d", key, depth)
			}
			seen[key] = struct{}{}
			if _, err := scanJSONValue(dec, depth+1, maximum); err != nil {
				return false, err
			}
		}
		if token, err = dec.Token(); err != nil || token != json.Delim('}') {
			return false, fail(CodeInvalid, "unterminated JSON object")
		}
		return true, nil
	case '[':
		for dec.More() {
			if _, err := scanJSONValue(dec, depth+1, maximum); err != nil {
				return false, err
			}
		}
		if token, err = dec.Token(); err != nil || token != json.Delim(']') {
			return false, fail(CodeInvalid, "unterminated JSON array")
		}
		return false, nil
	default:
		return false, fail(CodeInvalid, "unexpected JSON delimiter %q", delim)
	}
}

func scanJSONFragment(data []byte, maximum int) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	isObject, err := scanJSONValue(dec, 1, maximum)
	if err != nil {
		return false, err
	}
	if err := expectEOF(dec); err != nil {
		return false, fail(CodeInvalid, "invalid JSON literal: %v", err)
	}
	return isObject, nil
}
