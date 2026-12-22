package peerhygiene

import (
	"bytes"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// scanString validates the string at d.i (its opening quote) and returns what
// lies between the quotes, as written, and whether it holds any escape. It
// allocates nothing.
func (d *jsonDecoder) scanString() (raw []byte, escaped bool, err error) {
	b := d.b
	start := d.i + 1
	for i := start; i < len(b); {
		switch c := b[i]; {
		case c == '"':
			d.i = i + 1
			return b[start:i], escaped, nil
		case c == '\\':
			escaped = true
			if i+1 >= len(b) {
				return nil, false, errJSONMalformed
			}
			switch b[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+6 > len(b) {
					return nil, false, errJSONMalformed
				}
				for _, h := range b[i+2 : i+6] {
					if !isHex(h) {
						return nil, false, errJSONMalformed
					}
				}
				i += 6
			default:
				return nil, false, errJSONMalformed
			}
		case c < 0x20:
			return nil, false, errJSONMalformed
		default:
			i++
		}
	}
	return nil, false, errJSONMalformed
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// scanNumber validates the number at d.i, returns where it ends and moves past
// it. It allocates nothing.
func (d *jsonDecoder) scanNumber() (end int, err error) {
	b, i := d.b, d.i
	digits := func() int {
		n := 0
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
			n++
		}
		return n
	}
	if i < len(b) && b[i] == '-' {
		i++
	}
	switch {
	case i < len(b) && b[i] == '0':
		i++
	case i < len(b) && b[i] >= '1' && b[i] <= '9':
		digits()
	default:
		return 0, errJSONMalformed
	}
	if i < len(b) && b[i] == '.' {
		i++
		if digits() == 0 {
			return 0, errJSONMalformed
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if digits() == 0 {
			return 0, errJSONMalformed
		}
	}
	d.i = i
	return i, nil
}

// unquote charges for and returns the text of a scanned string with its
// escapes resolved and malformed UTF-8 replaced by U+FFFD, as encoding/json
// reads it. extra is added to the charge. It allocates exactly the text's
// length, which unquotedLen counts first.
func (d *jsonDecoder) unquote(raw []byte, extra uint64) ([]byte, error) {
	n := unquotedLen(raw)
	if err := d.charge(extra + uint64(n) + uint64(n)/8 + 16); err != nil {
		return nil, err
	}
	return appendUnquoted(make([]byte, 0, n), raw), nil
}

// unquotedLen is len(appendUnquoted(nil, raw)), counted without building it.
func unquotedLen(raw []byte) int {
	n := 0
	for i := 0; i < len(raw); {
		switch c := raw[i]; {
		case c == '\\':
			i++
			if raw[i] != 'u' {
				n++
				i++
				continue
			}
			r := hex4(raw[i+1:])
			i += 5
			if utf16.IsSurrogate(r) {
				if i+5 < len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
					if pair := utf16.DecodeRune(r, hex4(raw[i+2:])); pair != utf8.RuneError {
						n += utf8.RuneLen(pair)
						i += 6
						continue
					}
				}
				r = utf8.RuneError
			}
			n += utf8.RuneLen(r)
		case c < utf8.RuneSelf:
			n++
			i++
		default:
			r, size := utf8.DecodeRune(raw[i:])
			n += utf8.RuneLen(r)
			i += size
		}
	}
	return n
}

// appendUnquoted appends the text of a scanned string to out.
func appendUnquoted(out, raw []byte) []byte {
	for i := 0; i < len(raw); {
		c := raw[i]
		switch {
		case c == '\\':
			i++
			switch raw[i] {
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				r := hex4(raw[i+1:])
				i += 4
				if utf16.IsSurrogate(r) {
					if i+6 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' {
						if pair := utf16.DecodeRune(r, hex4(raw[i+3:])); pair != utf8.RuneError {
							out = utf8.AppendRune(out, pair)
							i += 7
							continue
						}
					}
					r = utf8.RuneError
				}
				out = utf8.AppendRune(out, r)
			default: // a quote, a backslash or a slash
				out = append(out, raw[i])
			}
			i++
		case c < utf8.RuneSelf:
			out = append(out, c)
			i++
		default:
			r, size := utf8.DecodeRune(raw[i:])
			out = utf8.AppendRune(out, r) // U+FFFD for a malformed byte
			i += size
		}
	}
	return out
}

func hex4(b []byte) rune {
	var r rune
	for _, c := range b[:4] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c = c - 'a' + 10
		default:
			c = c - 'A' + 10
		}
		r = r<<4 | rune(c)
	}
	return r
}

// str returns a scanned string's text as a string, charged for. A string held
// as the value of an interface is also charged its header.
func (d *jsonDecoder) str(raw []byte, escaped, boxed bool) (string, error) {
	var extra uint64
	if boxed {
		extra = jsonStringCost
	}
	if !escaped && utf8.Valid(raw) {
		if err := d.charge(extra + uint64(len(raw)) + uint64(len(raw))/8 + 16); err != nil {
			return "", err
		}
		return string(raw), nil
	}
	out, err := d.unquote(raw, extra)
	if err != nil || len(out) == 0 {
		return "", err
	}
	return unsafe.String(&out[0], len(out)), nil // out is not used again
}

// keyIs reports whether an object key matches name, ignoring case, as
// encoding/json matches a field. A key too long to hold name even escaped
// cannot, and a key is unquoted into a buffer of its own, never the heap.
func (d *jsonDecoder) keyIs(key []byte, escaped bool, name string) bool {
	if !escaped {
		return bytes.EqualFold(key, []byte(name))
	}
	if len(key) > 6*len(name) {
		return false
	}
	var buf [256]byte // three bytes at most for each of the key's 66
	return bytes.EqualFold(appendUnquoted(buf[:0], key), []byte(name))
}
