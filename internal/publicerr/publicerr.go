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

// Message returns the first public message in err's chain, or fallback when
// the chain has no error that explicitly exposes public wording.
func Message(err error, fallback string) string {
	var public Messenger
	if errors.As(err, &public) && public.PublicMessage() != "" {
		return public.PublicMessage()
	}
	return fallback
}
