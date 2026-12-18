package peerhygiene

// JSON prices: an object decoded into a map[string]any (its header and first
// group of slots), an array's boxed slice header and first element, every
// further member or element (its slot, a boxed scalar, and growth), and every
// string's boxed header with its bytes and allocator rounding.
// A type error can also retain the bytes of a number literal.
const (
	jsonBaseCost   = 4096
	jsonObjectCost = 512
	jsonArrayCost  = 128
	jsonSepCost    = 80
	jsonStringCost = 48

	// The byte slice's first allocation is 8 bytes. Measuring TotalAlloc
	// with GC disabled, growing it to 262,144 bytes allocated about 4.5
	// bytes per element and growing it to 1,048,576 allocated about 5.
	// Allow for allocator rounding and growth just past capacity.
	jsonByteArrayBaseCost = 128
	jsonByteElementCost   = 8
)

// jsonCost returns an upper bound on the heap encoding/json holds while it
// unmarshals b into a lookup.LookupAnswer. The byte arrays at outputs[].beef
// decode directly into []byte. Outside those arrays, price values as if they
// decoded into interface{}, as the answer's result does. Separators stand in
// for values: every value but the first of an object or array follows a comma,
// and every member value follows a colon. jsonCost assumes valid JSON.
// json.Unmarshal checks the whole input before decoding any values.
func jsonCost(b []byte) uint64 {
	var objects, arrays, seps, strs, strBytes, numBytes, byteArraysCost uint64
	inString, escaped := false, false
	depth, stringStart, beefStart := 0, 0, -1
	inOutputs := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inString {
			switch {
			case escaped:
				escaped = false
				strBytes++
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
				// In valid JSON, a string followed by a colon is an
				// object key. At depth 3 inside outputs, its object is
				// a direct element of that array.
				if depth == 1 && string(b[stringStart:i+1]) == `"outputs"` {
					inOutputs = jsonMemberArray(b, i+1) >= 0
				}
				if depth == 3 && inOutputs && string(b[stringStart:i+1]) == `"beef"` {
					beefStart = jsonMemberArray(b, i+1)
				}
			default:
				strBytes++
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			stringStart = i
			strs++
		case '{':
			objects++
			depth++
		case '[':
			if i == beefStart {
				if end, elements := jsonByteArray(b, i+1); end >= 0 {
					byteArraysCost += jsonByteArrayBaseCost + uint64(elements)*jsonByteElementCost
					i = end
					continue
				}
			}
			arrays++
			depth++
		case '}', ']':
			if depth == 2 {
				inOutputs = false
			}
			depth--
		case ',', ':':
			seps++
		case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			start := i
			for i+1 < len(b) {
				next := b[i+1]
				if (next < '0' || next > '9') && next != '-' && next != '+' && next != '.' && next != 'e' && next != 'E' {
					break
				}
				i++
			}
			numBytes += uint64(i - start + 1)
		}
	}
	return jsonBaseCost + objects*jsonObjectCost + arrays*jsonArrayCost + seps*jsonSepCost +
		strs*jsonStringCost + strBytes + strBytes/8 + numBytes + numBytes/8 + byteArraysCost
}

// jsonMemberArray returns the index of the array after a member name, or -1.
func jsonMemberArray(b []byte, i int) int {
	i = skipJSONSpace(b, i)
	if i < len(b) && b[i] == ':' {
		i = skipJSONSpace(b, i+1)
		if i < len(b) && b[i] == '[' {
			return i
		}
	}
	return -1
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// jsonByteArray counts an array of decimal byte literals and returns its
// closing bracket. If any element fails the check, the caller prices the
// whole array normally. A number outside 0–255 or in a non-integer form can
// cause encoding/json to allocate an error instead of just storing a byte.
func jsonByteArray(b []byte, i int) (end, elements int) {
	i = skipJSONSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i, 0
	}
	for i < len(b) {
		start, value := i, 0
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			value = value*10 + int(b[i]-'0')
			if value > 255 || i-start == 3 {
				return -1, 0
			}
			i++
		}
		if i == start {
			break
		}
		elements++
		i = skipJSONSpace(b, i)
		if i == len(b) || b[i] != ',' {
			if i < len(b) && b[i] == ']' {
				return i, elements
			}
			break
		}
		i = skipJSONSpace(b, i+1)
	}
	return -1, 0
}
