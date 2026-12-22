package envelope

import (
	"errors"
	"unicode/utf8"
)

// FilterRequestLimit is the largest side-car envelope decision request.
const FilterRequestLimit = 1 << 20

// filterRequestOverhead covers every key, separator, number and boolean of
// the encoded envelope and its monetization object.
const filterRequestOverhead = 512

var errFilterRequestTooLarge = errors.New("envelope exceeds filter request limit")

// MarshalForFilter bounds the encoded size from the envelope's fields before
// it allocates the request. The bound counts JSON escaping at its widest.
func (e *Envelope) MarshalForFilter() ([]byte, error) {
	if e.FilterRequestBound() > FilterRequestLimit {
		return nil, errFilterRequestTooLarge
	}
	return e.Marshal()
}

// FilterRequestBound is an upper bound on len(e.Marshal()).
func (e *Envelope) FilterRequestBound() int {
	size := filterRequestOverhead
	for _, field := range []string{e.Type, e.Topic, e.Payload, e.Signature, e.Pubkey} {
		size += jsonStringBound(field)
	}
	if m := e.Monetization; m != nil {
		for _, field := range []string{m.Model, m.PayeeLockingScriptHex, m.AuthPubkey} {
			size += jsonStringBound(field)
		}
	}
	return size
}

// jsonStringBound is an upper bound on the quoted encoding/json form of s.
func jsonStringBound(s string) int {
	size := 2
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch {
			case b == '"' || b == '\\' || b == '\n' || b == '\r' || b == '\t':
				size += 2
			case b < 0x20 || b == '<' || b == '>' || b == '&':
				size += 6
			default:
				size++
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 || r == ' ' || r == ' ' {
			size += 6
		} else {
			size += width
		}
		i += width
	}
	return size
}

// FitsFilterRequest reports whether the envelope's filter request is
// certain to stay within FilterRequestLimit. One that does not is refused
// for good: the same envelope can never pass.
func (e *Envelope) FitsFilterRequest() bool {
	return e.FilterRequestBound() <= FilterRequestLimit
}
