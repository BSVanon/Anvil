// Package releasechain implements Anvil's signed on-chain release format.
package releasechain

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	BPrefix           = "19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut"
	PartMediaType     = "application/octet-stream"
	PartEncoding      = "binary"
	ManifestMediaType = "application/json"
	ManifestEncoding  = "utf-8"
	MaxPartData       = 400_000 // UNCERTAIN: chosen below the common 500 KB node script-policy limit.
	MaxBMediaType     = 128
	MaxBEncoding      = 32
	MaxBFilename      = 256
)

// BRecord is one canonical single-protocol B output.
type BRecord struct {
	Data, MediaType, Encoding, Filename []byte
}

func EncodeB(record BRecord) (*script.Script, error) {
	if len(record.Filename) == 0 {
		return nil, errors.New("B filename is required")
	}
	if len(record.MediaType) > MaxBMediaType {
		return nil, fmt.Errorf("B media type exceeds %d bytes", MaxBMediaType)
	}
	if len(record.Encoding) > MaxBEncoding {
		return nil, fmt.Errorf("B encoding exceeds %d bytes", MaxBEncoding)
	}
	if len(record.Filename) > MaxBFilename {
		return nil, fmt.Errorf("B filename exceeds %d bytes", MaxBFilename)
	}
	s := &script.Script{}
	_ = s.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	for _, field := range [][]byte{[]byte(BPrefix), record.Data, record.MediaType, record.Encoding, record.Filename} {
		if err := s.AppendPushData(field); err != nil {
			return nil, fmt.Errorf("encode B field: %w", err)
		}
	}
	return s, nil
}

// DecodeB decodes only the canonical OP_FALSE OP_RETURN B framing. The bool is
// false for a non-B output; malformed B-like outputs return an error.
func DecodeB(s *script.Script) (BRecord, bool, error) {
	if s == nil || len(*s) < 2 || (*s)[0] != script.OpFALSE || (*s)[1] != script.OpRETURN {
		return BRecord{}, false, nil
	}
	fields, err := decodePushes((*s)[2:])
	if err != nil {
		return BRecord{}, false, err
	}
	if len(fields) == 0 || !bytes.Equal(fields[0], []byte(BPrefix)) {
		return BRecord{}, false, nil
	}
	if len(fields) != 5 {
		return BRecord{}, true, fmt.Errorf("B output has %d fields after prefix; want 4", len(fields)-1)
	}
	if len(fields[2]) > MaxBMediaType {
		return BRecord{}, true, fmt.Errorf("B media type exceeds %d bytes", MaxBMediaType)
	}
	if len(fields[3]) > MaxBEncoding {
		return BRecord{}, true, fmt.Errorf("B encoding exceeds %d bytes", MaxBEncoding)
	}
	if len(fields[4]) > MaxBFilename {
		return BRecord{}, true, fmt.Errorf("B filename exceeds %d bytes", MaxBFilename)
	}
	return BRecord{Data: fields[1], MediaType: fields[2], Encoding: fields[3], Filename: fields[4]}, true, nil
}

func decodePushes(raw []byte) ([][]byte, error) {
	var fields [][]byte
	for pos := 0; pos < len(raw); {
		op := raw[pos]
		pos++
		var n uint64
		switch {
		case op == script.Op0:
			n = 0
		case op <= 75:
			n = uint64(op)
		case op == script.OpPUSHDATA1:
			if pos+1 > len(raw) {
				return nil, errors.New("truncated PUSHDATA1")
			}
			n, pos = uint64(raw[pos]), pos+1
		case op == script.OpPUSHDATA2:
			if pos+2 > len(raw) {
				return nil, errors.New("truncated PUSHDATA2")
			}
			n, pos = uint64(binary.LittleEndian.Uint16(raw[pos:])), pos+2
		case op == script.OpPUSHDATA4:
			if pos+4 > len(raw) {
				return nil, errors.New("truncated PUSHDATA4")
			}
			n, pos = uint64(binary.LittleEndian.Uint32(raw[pos:])), pos+4
		default:
			return nil, fmt.Errorf("non-push opcode 0x%02x in B output", op)
		}
		if n > uint64(len(raw)-pos) {
			return nil, errors.New("B push runs past end of script")
		}
		fields = append(fields, append([]byte(nil), raw[pos:pos+int(n)]...))
		pos += int(n)
	}
	return fields, nil
}

func FindSingleB(raw []byte, mediaType, encoding string) (BRecord, error) {
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return BRecord{}, fmt.Errorf("parse transaction: %w", err)
	}
	if len(tx.Inputs) != 1 {
		return BRecord{}, fmt.Errorf("B transaction has %d inputs; want 1", len(tx.Inputs))
	}
	var found *BRecord
	for _, output := range tx.Outputs {
		record, isB, decodeErr := DecodeB(output.LockingScript)
		if decodeErr != nil {
			continue
		}
		if !isB || string(record.MediaType) != mediaType || string(record.Encoding) != encoding {
			continue
		}
		if output.Satoshis != 0 {
			return BRecord{}, errors.New("B output must carry 0 satoshis")
		}
		if found != nil {
			return BRecord{}, errors.New("transaction has more than one matching B output")
		}
		copy := record
		found = &copy
	}
	if found == nil {
		return BRecord{}, errors.New("transaction has no matching B output")
	}
	return *found, nil
}
