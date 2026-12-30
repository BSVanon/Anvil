package settings

import (
	"errors"
	"fmt"

	"github.com/BurntSushi/toml"
)

// UnknownKeyError names only a rejected configuration key.
type UnknownKeyError struct {
	path    string
	ordinal int
}

func (e UnknownKeyError) Ordinal() int { return e.ordinal }

type RootOnlyKeyError struct{ path string }

func (e RootOnlyKeyError) Error() string {
	return e.path + " is root-only and cannot be set in the overlay"
}

// WarningDocumentKeys lists only registry keys from a parsed document.
// For malformed TOML, use the last key identified by the parser when it is
// a registry key.
func WarningDocumentKeys(data []byte, schema any) []string {
	keys, err := documentKeys(data, schema, false, false)
	var parseErr toml.ParseError
	if errors.As(err, &parseErr) {
		if spec, known := keySpecs(schema)[parseErr.LastKey]; known && spec.assignable {
			return []string{parseErr.LastKey}
		}
	}
	return keys
}

func (e UnknownKeyError) Error() string { return fmt.Sprintf("unknown config key %q", e.path) }
