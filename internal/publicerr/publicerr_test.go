package publicerr

import (
	"errors"
	"fmt"
	"testing"
)

func TestMessageUsesOnlyExplicitPublicWording(t *testing.T) {
	private := errors.New("private detail")
	if got := Message(private, "fixed fallback"); got != "fixed fallback" {
		t.Fatalf("plain error message = %q, want fixed fallback", got)
	}
	public := New("fixed public message")
	wrapped := fmt.Errorf("private wrapper: %w", public)
	if got := Message(wrapped, "fallback"); got != "fixed public message" {
		t.Fatalf("wrapped public message = %q, want fixed public message", got)
	}
}
