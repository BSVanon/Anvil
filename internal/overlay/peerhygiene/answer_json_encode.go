package peerhygiene

import (
	"encoding/base64"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// encodeJSONAnswer writes the answer decodeJSONAnswer built as the JSON
// document go-sdk's own decoder will read, in one buffer of exactly its size.
// PrepareLookupAnswer hands this on in place of the peer's bytes, so what
// go-sdk decodes is the answer checked here and nothing else: the peer's
// escapes, its malformed UTF-8, its repeated and unknown members and its
// number spellings are gone, and what is left is the simple form the decoder's
// prices cover. The document is no longer than the heap the decoder charged for
// the answer.
//
// The members come out as encoding/json writes the same LookupAnswer, except
// that an object's keys are in no fixed order.
func encodeJSONAnswer(answer *lookup.LookupAnswer) []byte {
	var count jsonWriter
	count.counting = true
	count.answer(answer)
	w := jsonWriter{b: make([]byte, 0, count.n)}
	w.answer(answer)
	return w.b
}

// jsonWriter appends to b, or only counts what it would append.
type jsonWriter struct {
	b        []byte
	n        int
	counting bool
}

func (w *jsonWriter) str(s string) {
	w.n += len(s)
	if !w.counting {
		w.b = append(w.b, s...)
	}
}

func (w *jsonWriter) byte(c byte) {
	w.n++
	if !w.counting {
		w.b = append(w.b, c)
	}
}

func (w *jsonWriter) answer(a *lookup.LookupAnswer) {
	w.str(`{"type":`)
	w.quoted(string(a.Type))
	if a.Outputs != nil {
		w.str(`,"outputs":[`)
		for i, o := range a.Outputs {
			if i > 0 {
				w.byte(',')
			}
			if o == nil {
				w.str("null")
				continue
			}
			w.str(`{"beef":"`)
			w.base64(o.Beef)
			w.str(`","outputIndex":`)
			w.uint(uint64(o.OutputIndex))
			w.byte('}')
		}
		w.byte(']')
	}
	if a.Result != nil {
		w.str(`,"result":`)
		w.value(a.Result)
	}
	w.byte('}')
}

func (w *jsonWriter) base64(p []byte) {
	n := base64.StdEncoding.EncodedLen(len(p))
	w.n += n
	if !w.counting {
		w.b = base64.StdEncoding.AppendEncode(w.b, p)
	}
}

func (w *jsonWriter) uint(v uint64) {
	var scratch [20]byte
	w.str(string(strconv.AppendUint(scratch[:0], v, 10)))
}

// value writes a value of the kinds value() builds.
func (w *jsonWriter) value(v any) {
	switch v := v.(type) {
	case nil:
		w.str("null")
	case bool:
		w.str(strconv.FormatBool(v))
	case float64:
		w.float(v)
	case string:
		w.quoted(v)
	case []any:
		w.byte('[')
		for i, e := range v {
			if i > 0 {
				w.byte(',')
			}
			w.value(e)
		}
		w.byte(']')
	case map[string]any:
		w.byte('{')
		first := true
		for k, e := range v {
			if !first {
				w.byte(',')
			}
			first = false
			w.quoted(k)
			w.byte(':')
			w.value(e)
		}
		w.byte('}')
	}
}

// float writes f as encoding/json does.
func (w *jsonWriter) float(f float64) {
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	var scratch [32]byte
	b := strconv.AppendFloat(scratch[:0], f, format, -1, 64)
	if format == 'e' { // clean up e-09 to e-9
		if n := len(b); n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	w.str(string(b))
}

const hexDigits = "0123456789abcdef"

// quoted writes s as a JSON string. s is valid UTF-8, as unquote makes it; a
// malformed byte would be written as U+FFFD.
func (w *jsonWriter) quoted(s string) {
	w.byte('"')
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			w.byte('\\')
			w.byte(c)
		case c == '\n':
			w.str(`\n`)
		case c == '\r':
			w.str(`\r`)
		case c == '\t':
			w.str(`\t`)
		case c == '\b':
			w.str(`\b`)
		case c == '\f':
			w.str(`\f`)
		case c < 0x20:
			w.str(`\u00`)
			w.byte(hexDigits[c>>4])
			w.byte(hexDigits[c&0xf])
		case c < utf8.RuneSelf:
			w.byte(c)
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				w.str("�")
			} else {
				w.str(s[i : i+size])
			}
			i += size
			continue
		}
		i++
	}
	w.byte('"')
}
