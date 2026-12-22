package peerhygiene

import (
	"strconv"
	"unsafe"
)

// value reads any JSON value into the interface{} encoding/json would build:
// nil, bool, float64, string, []any or map[string]any.
func (d *jsonDecoder) value() (any, error) {
	d.ws()
	if d.i >= len(d.b) {
		return nil, errJSONMalformed
	}
	switch c := d.b[d.i]; {
	case c == '{':
		return d.object()
	case c == '[':
		return d.array()
	case c == '"':
		raw, escaped, err := d.scanString()
		if err != nil {
			return nil, err
		}
		s, err := d.str(raw, escaped, true)
		return s, err
	case c == '-' || c >= '0' && c <= '9':
		return d.number()
	case d.literal("true"):
		return true, nil
	case d.literal("false"):
		return false, nil
	case d.literal("null"):
		return nil, nil
	}
	return nil, errJSONMalformed
}

func (d *jsonDecoder) number() (any, error) {
	start := d.i
	end, err := d.scanNumber()
	if err != nil {
		return nil, err
	}
	// strconv copies a literal it refuses into its error, for a moment.
	if err := d.transient(jsonNumberCost + jsonNumberBaseCost + uint64(end-start)); err != nil {
		return nil, err
	}
	if err := d.charge(jsonNumberCost); err != nil {
		return nil, err
	}
	f, perr := strconv.ParseFloat(unsafe.String(&d.b[start], end-start), 64)
	if perr != nil {
		return nil, errJSONType
	}
	return f, nil
}

func (d *jsonDecoder) object() (any, error) {
	if err := d.charge(jsonObjectCost); err != nil {
		return nil, err
	}
	m := make(map[string]any)
	err := d.members(func(key []byte, escaped bool) error {
		name, err := d.str(key, escaped, false)
		if err != nil {
			return err
		}
		value, err := d.value()
		if err != nil {
			return err
		}
		if err := d.charge(jsonMemberCost); err != nil {
			return err
		}
		m[name] = value
		return nil
	})
	return m, err
}

func (d *jsonDecoder) array() (any, error) {
	if d.depth++; d.depth > maxJSONDepth {
		return nil, errJSONDepth
	}
	if err := d.charge(jsonArrayCost); err != nil {
		return nil, err
	}
	d.i++
	s := []any{}
	d.ws()
	if d.i < len(d.b) && d.b[d.i] == ']' {
		d.i++
		d.depth--
		return s, nil
	}
	for {
		value, err := d.value()
		if err != nil {
			return nil, err
		}
		if err := d.charge(jsonElemCost); err != nil {
			return nil, err
		}
		s = append(s, value)
		d.ws()
		if d.i >= len(d.b) {
			return nil, errJSONMalformed
		}
		switch d.b[d.i] {
		case ',':
			d.i++
		case ']':
			d.i++
			d.depth--
			return s, nil
		default:
			return nil, errJSONMalformed
		}
	}
}

// skipValue validates and passes over the value at d.i without building it.
func (d *jsonDecoder) skipValue() error {
	d.ws()
	if d.i >= len(d.b) {
		return errJSONMalformed
	}
	switch c := d.b[d.i]; {
	case c == '{':
		return d.members(func([]byte, bool) error { return d.skipValue() })
	case c == '[':
		return d.skipArray()
	case c == '"':
		_, _, err := d.scanString()
		return err
	case c == '-' || c >= '0' && c <= '9':
		_, err := d.scanNumber()
		return err
	case d.literal("true"), d.literal("false"), d.literal("null"):
		return nil
	}
	return errJSONMalformed
}

func (d *jsonDecoder) skipArray() error {
	if d.depth++; d.depth > maxJSONDepth {
		return errJSONDepth
	}
	d.i++
	d.ws()
	if d.i < len(d.b) && d.b[d.i] == ']' {
		d.i++
		d.depth--
		return nil
	}
	for {
		if err := d.skipValue(); err != nil {
			return err
		}
		d.ws()
		if d.i >= len(d.b) {
			return errJSONMalformed
		}
		switch d.b[d.i] {
		case ',':
			d.i++
		case ']':
			d.i++
			d.depth--
			return nil
		default:
			return errJSONMalformed
		}
	}
}

// beefArray reads an array of byte values, d.i being at its bracket. It
// counts and checks the elements first, so the slice is allocated once, at its
// exact size, and only if it fits the budget. null stands for a zero byte, as
// it does for encoding/json.
func (d *jsonDecoder) beefArray() ([]byte, error) {
	start := d.i
	count := 0
	if err := d.byteElements(func(byte) { count++ }); err != nil {
		return nil, err
	}
	out, err := d.beefBuffer(count)
	if err != nil {
		return nil, err
	}
	d.i = start
	n := 0
	_ = d.byteElements(func(v byte) { out[n] = v; n++ })
	return out, nil
}

// byteElements walks the byte-value array at d.i, calling each for every
// element, and leaves d.i after it.
func (d *jsonDecoder) byteElements(each func(byte)) error {
	d.i++
	d.ws()
	if d.i < len(d.b) && d.b[d.i] == ']' {
		d.i++
		return nil
	}
	for {
		d.ws()
		switch {
		case d.literal("null"):
			each(0)
		case d.i < len(d.b) && d.b[d.i] >= '0' && d.b[d.i] <= '9':
			start := d.i
			end, err := d.scanNumber()
			if err != nil {
				return err
			}
			v := 0
			for _, c := range d.b[start:end] {
				if c < '0' || c > '9' || v > 255 {
					return errJSONType
				}
				v = v*10 + int(c-'0')
			}
			if v > 255 {
				return errJSONType
			}
			each(byte(v))
		default:
			return d.mismatch()
		}
		d.ws()
		if d.i >= len(d.b) {
			return errJSONMalformed
		}
		switch d.b[d.i] {
		case ',':
			d.i++
		case ']':
			d.i++
			return nil
		default:
			return errJSONMalformed
		}
	}
}
