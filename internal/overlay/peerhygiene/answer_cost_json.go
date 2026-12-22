package peerhygiene

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// A JSON lookup answer is decoded here, not by encoding/json, so the heap a
// hostile answer can make the node allocate is capped by the decoder itself
// instead of predicted from the bytes. The decoder reads the answer as a typed
// value: "type", "outputs" (each "beef" and "outputIndex") and "result", which
// it walks and builds as a bounded tree. Before it allocates anything it adds
// the size of that allocation to a running total, and it refuses the answer
// the moment the total would pass MaxJSONDecodeCost. Strings are measured
// before they are unquoted, so an escape or malformed UTF-8 cannot make one
// cost more than its charge, and a key that is not read is skipped unbuilt.
//
// It reads what encoding/json reads: field names match ignoring case, the
// last duplicate wins, null leaves a field unset, a number in "result" is a
// float64 that must fit, and malformed UTF-8 in a string becomes U+FFFD. Where
// it refuses a document encoding/json accepted, the document is one no
// honest overlay service sends (nesting past maxJSONDepth).
//
// The prices below are upper bounds on the bytes allocated for each element in
// all, garbage from growth included (what runtime.MemStats.TotalAlloc counts),
// so the cap holds however the collector paces itself. They cover go-sdk's own
// decode of what PrepareLookupAnswer hands on too, which builds the same
// tree with encoding/json's append and map growth: answer_json_budget_test.go
// measures both against the cap. Only a number literal strconv refuses, which
// its error copies for a moment, is held against the cap while it lives
// and not added to the total.
const (
	// jsonBaseCost covers the answer, the decoder, and the state go-sdk's
	// decoder starts with (some 7.6 KB).
	jsonBaseCost = 16 << 10
	// jsonObjectCost covers an object's map header and first group of slots.
	jsonObjectCost = 512
	// jsonMemberCost covers a map entry's slot, with the table's growth.
	jsonMemberCost = 192
	// jsonArrayCost covers an array's slice header.
	jsonArrayCost = 64
	// jsonElemCost covers an element's interface slot, with the slice's
	// growth by append (some five times its final size), and its box.
	jsonElemCost = 128
	// jsonStringCost covers the string header boxed into an interface.
	jsonStringCost = 16
	// jsonNumberCost covers a boxed float64, and jsonNumberBaseCost, with the
	// literal's own length, the copy strconv makes of a literal it refuses.
	jsonNumberCost     = 16
	jsonNumberBaseCost = 128
	// jsonItemCost covers an output's struct, and its slot in the slice of
	// outputs with that slice's growth.
	jsonItemCost = 96
	// maxJSONDepth caps how deeply "result" may nest. Honest results nest a
	// handful of levels; every level is also charged for.
	maxJSONDepth = 512
)

var (
	errJSONMalformed = errors.New("lookup: the JSON answer is malformed")
	errJSONType      = errors.New("lookup: the JSON answer holds a value of the wrong type")
	errJSONDepth     = fmt.Errorf("lookup: the JSON answer nests deeper than %d levels", maxJSONDepth)
)

// jsonDecoder reads one lookup answer from b. used is the heap, in bytes, the
// decoder has charged for so far.
type jsonDecoder struct {
	b         []byte
	i         int
	used      uint64
	depth     int
	beefBytes int64
}

// decodeJSONAnswer decodes a JSON lookup answer within MaxJSONDecodeCost of
// heap, or refuses it before allocating past that.
func decodeJSONAnswer(body []byte) (*lookup.LookupAnswer, error) {
	d := &jsonDecoder{b: body}
	if err := d.charge(jsonBaseCost); err != nil {
		return nil, err
	}
	answer := &lookup.LookupAnswer{}
	d.ws()
	switch {
	case d.i < len(d.b) && d.b[d.i] == '{':
		if err := d.answerObject(answer); err != nil {
			return nil, err
		}
	case d.literal("null"):
		// As encoding/json does, leave the answer empty.
	default:
		if err := d.skipValue(); err != nil {
			return nil, err
		}
		return nil, errJSONType
	}
	d.ws()
	if d.i != len(d.b) {
		return nil, errJSONMalformed
	}
	return answer, nil
}

// charge adds n bytes the decoder will allocate to the total, or refuses when
// that passes the cap.
func (d *jsonDecoder) charge(n uint64) error {
	if err := d.transient(n); err != nil {
		return err
	}
	d.used += n
	return nil
}

// transient refuses when holding n more bytes for a while would pass the cap,
// without adding them to the total.
func (d *jsonDecoder) transient(n uint64) error {
	if n > MaxJSONDecodeCost || d.used > MaxJSONDecodeCost-n {
		return fmt.Errorf("lookup: decoding the JSON answer could cost %d bytes, over the %d-byte cap", d.used+n, MaxJSONDecodeCost)
	}
	return nil
}

func (d *jsonDecoder) ws() {
	for d.i < len(d.b) {
		switch d.b[d.i] {
		case ' ', '\t', '\r', '\n':
			d.i++
		default:
			return
		}
	}
}

// literal consumes word if the input holds it next.
func (d *jsonDecoder) literal(word string) bool {
	if bytes.HasPrefix(d.b[d.i:], []byte(word)) {
		d.i += len(word)
		return true
	}
	return false
}

// answerObject reads the answer's members, d.i being at its opening brace.
func (d *jsonDecoder) answerObject(answer *lookup.LookupAnswer) error {
	return d.members(func(key []byte, escaped bool) error {
		switch {
		case d.keyIs(key, escaped, "type"):
			return d.answerType(answer)
		case d.keyIs(key, escaped, "outputs"):
			return d.outputs(answer)
		case d.keyIs(key, escaped, "result"):
			value, err := d.value()
			answer.Result = value
			return err
		}
		return d.skipValue()
	})
}

// members reads an object whose opening brace is at d.i, handing each key
// (still quoted-escaped as written) to member, which reads its value.
func (d *jsonDecoder) members(member func(key []byte, escaped bool) error) error {
	if d.depth++; d.depth > maxJSONDepth {
		return errJSONDepth
	}
	d.i++
	d.ws()
	if d.i < len(d.b) && d.b[d.i] == '}' {
		d.i++
		d.depth--
		return nil
	}
	for {
		d.ws()
		if d.i >= len(d.b) || d.b[d.i] != '"' {
			return errJSONMalformed
		}
		key, escaped, err := d.scanString()
		if err != nil {
			return err
		}
		d.ws()
		if d.i >= len(d.b) || d.b[d.i] != ':' {
			return errJSONMalformed
		}
		d.i++
		d.ws()
		if err := member(key, escaped); err != nil {
			return err
		}
		d.ws()
		if d.i >= len(d.b) {
			return errJSONMalformed
		}
		switch d.b[d.i] {
		case ',':
			d.i++
		case '}':
			d.i++
			d.depth--
			return nil
		default:
			return errJSONMalformed
		}
	}
}

func (d *jsonDecoder) answerType(answer *lookup.LookupAnswer) error {
	switch {
	case d.literal("null"):
		return nil
	case d.i < len(d.b) && d.b[d.i] == '"':
		raw, escaped, err := d.scanString()
		if err != nil {
			return err
		}
		s, err := d.str(raw, escaped, false)
		answer.Type = lookup.AnswerType(s)
		return err
	}
	return d.mismatch()
}

// mismatch refuses a value of the wrong type, or a malformed one.
func (d *jsonDecoder) mismatch() error {
	if err := d.skipValue(); err != nil {
		return err
	}
	return errJSONType
}

// outputs reads the "outputs" array, or null. Output items past
// MaxLookupOutputs are counted and skipped, never built.
func (d *jsonDecoder) outputs(answer *lookup.LookupAnswer) error {
	if d.literal("null") {
		answer.Outputs = nil
		return nil
	}
	if d.i >= len(d.b) || d.b[d.i] != '[' {
		return d.mismatch()
	}
	if d.depth++; d.depth > maxJSONDepth {
		return errJSONDepth
	}
	d.i++
	items := []*lookup.OutputListItem{}
	count := 0
	d.ws()
	if d.i < len(d.b) && d.b[d.i] == ']' {
		d.i++
		d.depth--
		answer.Outputs = items
		return nil
	}
	for {
		d.ws()
		switch {
		case d.i >= len(d.b):
			return errJSONMalformed
		case count >= MaxLookupOutputs:
			if err := d.skipValue(); err != nil {
				return err
			}
		case d.literal("null"):
			// A null slot is a pointer in the slice, as an item's is.
			if err := d.charge(jsonItemCost); err != nil {
				return err
			}
			items = append(items, nil)
		case d.b[d.i] == '{':
			item, err := d.item()
			if err != nil {
				return err
			}
			items = append(items, item)
		default:
			return d.mismatch()
		}
		count++
		d.ws()
		if d.i >= len(d.b) {
			return errJSONMalformed
		}
		switch d.b[d.i] {
		case ',':
			d.i++
			continue
		case ']':
		default:
			return errJSONMalformed
		}
		d.i++
		d.depth--
		break
	}
	if count > MaxLookupOutputs {
		return fmt.Errorf("lookup: the answer lists %d outputs, over the %d-output cap", count, MaxLookupOutputs)
	}
	answer.Outputs = items
	return nil
}

// item reads one output, d.i being at its opening brace.
func (d *jsonDecoder) item() (*lookup.OutputListItem, error) {
	if err := d.charge(jsonItemCost); err != nil {
		return nil, err
	}
	item := &lookup.OutputListItem{}
	err := d.members(func(key []byte, escaped bool) error {
		switch {
		case d.keyIs(key, escaped, "beef"):
			beef, err := d.beef()
			item.Beef = beef
			return err
		case d.keyIs(key, escaped, "outputIndex"):
			return d.outputIndex(item)
		}
		return d.skipValue()
	})
	return item, err
}

// beef reads an output's BEEF: base64 text, an array of byte values, or null.
// Its bytes count against MaxAnswerBEEFBytes before they are allocated.
func (d *jsonDecoder) beef() ([]byte, error) {
	switch {
	case d.literal("null"):
		return nil, nil
	case d.i < len(d.b) && d.b[d.i] == '"':
		raw, escaped, err := d.scanString()
		if err != nil {
			return nil, err
		}
		text := raw
		if escaped {
			// Base64 text has no escapes of its own; the escaped form is
			// rare and costs a copy of its own size, charged like any other.
			if text, err = d.unquote(raw, 0); err != nil {
				return nil, err
			}
		}
		out, err := d.beefBuffer(base64.StdEncoding.DecodedLen(len(text)))
		if err != nil {
			return nil, err
		}
		n, err := base64.StdEncoding.Decode(out, text)
		if err != nil {
			return nil, errJSONType
		}
		return out[:n], nil
	case d.i < len(d.b) && d.b[d.i] == '[':
		return d.beefArray()
	}
	return nil, d.mismatch()
}

// beefBuffer charges for and allocates n bytes of BEEF.
func (d *jsonDecoder) beefBuffer(n int) ([]byte, error) {
	if d.beefBytes += int64(n); d.beefBytes > MaxAnswerBEEFBytes {
		return nil, fmt.Errorf("lookup: the outputs' BEEF exceeds capacity of %d bytes", MaxAnswerBEEFBytes)
	}
	if err := d.charge(uint64(n) + uint64(n)/8 + 16); err != nil {
		return nil, err
	}
	return make([]byte, n), nil
}

// outputIndex reads an output's index: an integer that fits a uint32, or null.
func (d *jsonDecoder) outputIndex(item *lookup.OutputListItem) error {
	if d.literal("null") {
		return nil
	}
	if d.i >= len(d.b) || (d.b[d.i] < '0' || d.b[d.i] > '9') {
		return d.mismatch()
	}
	start := d.i
	end, err := d.scanNumber()
	if err != nil {
		return err
	}
	var v uint64
	for _, c := range d.b[start:end] {
		if c < '0' || c > '9' || v > 1<<32 {
			return errJSONType
		}
		v = v*10 + uint64(c-'0')
	}
	if v > 1<<32-1 {
		return errJSONType
	}
	item.OutputIndex = uint32(v)
	return nil
}
