package errclass

type fixedError struct {
	text string
}

func (e *fixedError) Error() string { return e.text }

// Fixed creates an identity-matched sentinel whose entire text is safe to log.
// Use it in package-level variable initializers with constant string text.
func Fixed(text string) error { return &fixedError{text: text} }

// Reason returns the first fixed error's text in depth-first unwrap order.
// It returns an empty string when the chain contains no fixed error.
func Reason(err error) string {
	if fixed := firstFixed(err); fixed != nil {
		return fixed.text
	}
	return ""
}

func firstFixed(err error) *fixedError {
	for {
		switch e := err.(type) {
		case *fixedError:
			return e
		case interface{ Unwrap() error }:
			err = e.Unwrap()
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				if fixed := firstFixed(child); fixed != nil {
					return fixed
				}
			}
			return nil
		default:
			return nil
		}
	}
}
