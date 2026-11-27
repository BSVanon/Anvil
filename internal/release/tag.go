package release

import (
	"errors"
	"fmt"
	"regexp"
)

// ErrInvalidTag reports a release tag outside Anvil's canonical tag grammar.
var ErrInvalidTag = errors.New("invalid release tag")

var canonicalTagPattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

// ValidTag accepts only canonical vMAJOR.MINOR.PATCH release tags.
func ValidTag(tag string) error {
	if !canonicalTagPattern.MatchString(tag) {
		return fmt.Errorf("%w: expected vMAJOR.MINOR.PATCH without leading zeros or a suffix", ErrInvalidTag)
	}
	return nil
}
