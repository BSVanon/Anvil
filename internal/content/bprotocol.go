package content

import (
	"bytes"
	"fmt"
	"strings"
	"time"
)

// The B:// protocol parser parseInscription falls back to when an output
// holds no 1Sat envelope, moved here from serve.go unchanged.

// tryParseBProtocol looks for OP_RETURN followed by B:// protocol data.
// B:// format: OP_RETURN <B-address> <data> <content-type> [<encoding>]
// The B address is "19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut"
func tryParseBProtocol(txBytes []byte) *inscription {
	// Find OP_RETURN (0x6a)
	idx := bytes.Index(txBytes, []byte{0x6a})
	if idx < 0 {
		return nil
	}

	pos := idx + 1
	// Read all pushes after OP_RETURN
	var pushes [][]byte
	for pos < len(txBytes) {
		data, newPos, err := readPush(txBytes, pos)
		if err != nil {
			break
		}
		pushes = append(pushes, data)
		pos = newPos
	}

	// B:// protocol: push[0] = B address, push[1] = data, push[2] = content-type
	bAddr := "19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut"
	if len(pushes) >= 3 && string(pushes[0]) == bAddr {
		return &inscription{
			ContentType: string(pushes[2]),
			Data:        pushes[1],
			FetchedAt:   time.Now(),
		}
	}

	// Fallback: if first push looks like it contains the B address + separator
	if len(pushes) >= 1 {
		first := string(pushes[0])
		if strings.Contains(first, bAddr) && len(pushes) >= 3 {
			return &inscription{
				ContentType: string(pushes[2]),
				Data:        pushes[1],
				FetchedAt:   time.Now(),
			}
		}
	}

	return nil
}

// readPush reads a Bitcoin script push data element at the given position.
func readPush(data []byte, pos int) ([]byte, int, error) {
	if pos >= len(data) {
		return nil, pos, fmt.Errorf("unexpected end")
	}

	op := data[pos]
	pos++

	switch {
	case op >= 0x01 && op <= 0x4b: // direct push (1-75 bytes)
		end := pos + int(op)
		if end > len(data) {
			return nil, pos, fmt.Errorf("push exceeds data")
		}
		return data[pos:end], end, nil

	case op == 0x4c: // OP_PUSHDATA1
		if pos >= len(data) {
			return nil, pos, fmt.Errorf("missing length byte")
		}
		length := int(data[pos])
		pos++
		end := pos + length
		if end > len(data) {
			return nil, pos, fmt.Errorf("pushdata1 exceeds data")
		}
		return data[pos:end], end, nil

	case op == 0x4d: // OP_PUSHDATA2
		if pos+1 >= len(data) {
			return nil, pos, fmt.Errorf("missing length bytes")
		}
		length := int(data[pos]) | int(data[pos+1])<<8
		pos += 2
		end := pos + length
		if end > len(data) {
			return nil, pos, fmt.Errorf("pushdata2 exceeds data")
		}
		return data[pos:end], end, nil

	case op == 0x4e: // OP_PUSHDATA4
		if pos+3 >= len(data) {
			return nil, pos, fmt.Errorf("missing length bytes")
		}
		length := int(data[pos]) | int(data[pos+1])<<8 | int(data[pos+2])<<16 | int(data[pos+3])<<24
		pos += 4
		end := pos + length
		if end > len(data) {
			return nil, pos, fmt.Errorf("pushdata4 exceeds data")
		}
		return data[pos:end], end, nil

	default:
		return nil, pos, fmt.Errorf("expected push op, got 0x%02x", op)
	}
}
