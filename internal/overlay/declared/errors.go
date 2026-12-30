package declared

import (
	"fmt"
	"strconv"
	"strings"
)

// Code is a stable refusal category reported by Parse and LoadDir.
type Code string

const (
	CodeBadName            Code = "bad_name"
	CodeBadMode            Code = "bad_mode"
	CodeNameMismatch       Code = "name_mismatch"
	CodeReservedName       Code = "reserved_name"
	CodeDuplicateName      Code = "duplicate_name"
	CodeInvalid            Code = "invalid"
	CodeCapExceeded        Code = "cap_exceeded"
	CodeUnsafeFile         Code = "unsafe_file"
	CodeUnsupportedVersion Code = "unsupported_version"
	CodeTooManyFiles       Code = "too_many_files"
	CodeTooManyEntries     Code = "too_many_entries"
)

// RefusalLogCode returns a known refusal code or a fixed fallback for logging.
func RefusalLogCode(code Code) Code {
	switch code {
	case CodeBadName:
		return CodeBadName
	case CodeBadMode:
		return CodeBadMode
	case CodeNameMismatch:
		return CodeNameMismatch
	case CodeReservedName:
		return CodeReservedName
	case CodeDuplicateName:
		return CodeDuplicateName
	case CodeInvalid:
		return CodeInvalid
	case CodeCapExceeded:
		return CodeCapExceeded
	case CodeUnsafeFile:
		return CodeUnsafeFile
	case CodeUnsupportedVersion:
		return CodeUnsupportedVersion
	case CodeTooManyFiles:
		return CodeTooManyFiles
	case CodeTooManyEntries:
		return CodeTooManyEntries
	default:
		return "declaration_refused"
	}
}

// Error is a parse or validation error with a stable refusal code.
type Error struct {
	Code     Code
	Message  string
	Location string
}

func (e *Error) ErrorClass() string { return string(e.Code) }

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func fail(code Code, message string) error {
	return &Error{Code: code, Message: message}
}

func declarationNameLimitMessage() string {
	return fmt.Sprintf("name must follow BRC-87 and fit the %d-byte declaration file-name limit", maxDeclarationNameBytes)
}

// InvalidNameError reports the declaration grammar and file-name constraint.
func InvalidNameError() error {
	return fail(CodeBadName, declarationNameLimitMessage())
}

const badModeMessage = "mode must be strict or federated"

func badDeclarationMode() error {
	return validationRoot().at("mode").fail(CodeBadMode, badModeMessage)
}

const maxErrorLocationBytes = 256

type validationContext struct {
	segments []any
}

func validationRoot() validationContext { return validationContext{} }

func (c validationContext) at(segments ...any) validationContext {
	next := validationContext{segments: make([]any, 0, len(c.segments)+len(segments))}
	next.segments = append(next.segments, c.segments...)
	next.segments = append(next.segments, segments...)
	return next
}

func (c validationContext) fail(code Code, message string) error {
	return atLocation(fail(code, message), c.segments...)
}

func (c validationContext) wrap(err error) error {
	return atLocation(err, c.segments...)
}

func atLocation(err error, segments ...any) error {
	if err == nil {
		return nil
	}
	typed, ok := err.(*Error)
	if !ok {
		return fail(CodeInvalid, "validation failed")
	}
	var prefix strings.Builder
	for _, segment := range segments {
		switch value := segment.(type) {
		case string:
			if prefix.Len() > 0 {
				prefix.WriteByte('.')
			}
			prefix.WriteString(value)
		case int:
			prefix.WriteByte('[')
			prefix.WriteString(strconv.Itoa(value))
			prefix.WriteByte(']')
		}
	}
	location := prefix.String()
	if typed.Location != "" {
		if location != "" && !strings.HasPrefix(typed.Location, "[") {
			location += "."
		}
		location += typed.Location
	}
	if len(location) > maxErrorLocationBytes {
		location = location[:maxErrorLocationBytes]
	}
	typed.Location = location
	return typed
}

func errorCode(err error) Code {
	if typed, ok := err.(*Error); ok {
		return typed.Code
	}
	return CodeInvalid
}
