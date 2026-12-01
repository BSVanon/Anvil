package declared

import "fmt"

// Code is a stable refusal category reported by Parse and LoadDir.
type Code string

const (
	CodeBadName            Code = "bad_name"
	CodeNameMismatch       Code = "name_mismatch"
	CodeReservedName       Code = "reserved_name"
	CodeDuplicateName      Code = "duplicate_name"
	CodeInvalid            Code = "invalid"
	CodeCapExceeded        Code = "cap_exceeded"
	CodeUnsafeFile         Code = "unsafe_file"
	CodeUnsupportedVersion Code = "unsupported_version"
	CodeTooManyFiles       Code = "too_many_files"
)

// Error is a parse or validation error with a stable refusal code.
type Error struct {
	Code    Code
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func fail(code Code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func errorCode(err error) Code {
	if typed, ok := err.(*Error); ok {
		return typed.Code
	}
	return CodeInvalid
}
