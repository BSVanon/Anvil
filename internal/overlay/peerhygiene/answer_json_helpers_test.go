package peerhygiene

import "strconv"

func cyclingBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func jsonNumberArray(b []byte) string {
	raw := make([]byte, 0, len(b)*4+2)
	raw = append(raw, '[')
	for i, v := range b {
		if i > 0 {
			raw = append(raw, ',')
		}
		raw = strconv.AppendUint(raw, uint64(v), 10)
	}
	return string(append(raw, ']'))
}
