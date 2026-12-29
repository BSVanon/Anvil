// Package publicerr separates fixed public error wording from private error
// detail that belongs only in operator logs.
package publicerr

import "errors"

// Messenger is an error whose wording is safe to return to an unauthenticated
// client.
type Messenger interface {
	PublicMessage() string
}

type messageError struct {
	message string
}

func (e *messageError) Error() string         { return e.message }
func (e *messageError) PublicMessage() string { return e.message }

// New returns a fixed sentinel error whose message is safe for public use.
func New(message string) error {
	return &messageError{message: message}
}

// CodedError exposes a fixed public code, message, and HTTP status.
type CodedError interface {
	error
	Messenger
	PublicCode() string
	HTTPStatus() int
}

type codedError struct {
	messageError
	code   string
	status int
}

func (e *codedError) PublicCode() string { return e.code }
func (e *codedError) HTTPStatus() int    { return e.status }

// NewCoded returns a public error. Use fixed text for both code and message.
func NewCoded(code string, status int, message string) CodedError {
	return &codedError{messageError: messageError{message: message}, code: code, status: status}
}

// Message returns the first public message in err's chain, or fallback when
// the chain has no error that explicitly exposes public wording.
func Message(err error, fallback string) string {
	var public Messenger
	if errors.As(err, &public) && public.PublicMessage() != "" {
		return public.PublicMessage()
	}
	return fallback
}
