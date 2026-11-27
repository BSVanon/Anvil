package releasechain

import (
	"bytes"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
)

func TestBEncodeDecodeRoundTrip(t *testing.T) {
	want := BRecord{Data: bytes.Repeat([]byte{0x7a}, 300), MediaType: []byte(PartMediaType), Encoding: []byte(PartEncoding), Filename: []byte("anvil-linux-amd64.zst.001")}
	s, err := EncodeB(want)
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := DecodeB(s)
	if err != nil || !ok {
		t.Fatalf("DecodeB ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got.Data, want.Data) || !bytes.Equal(got.MediaType, want.MediaType) || !bytes.Equal(got.Encoding, want.Encoding) || !bytes.Equal(got.Filename, want.Filename) {
		t.Fatalf("round trip mismatch: %#v", got)
	}
}

func TestBDecodeRefusals(t *testing.T) {
	valid, err := EncodeB(BRecord{[]byte("x"), []byte(PartMediaType), []byte(PartEncoding), []byte("x.zst.001")})
	if err != nil {
		t.Fatal(err)
	}
	withExtra := append(script.Script(nil), (*valid)...)
	withExtra = append(withExtra, script.Op0)
	wrong := &script.Script{}
	_ = wrong.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = wrong.AppendPushDataArray([][]byte{[]byte("not B"), []byte("x"), []byte(PartMediaType), []byte(PartEncoding), []byte("x")})
	tests := []struct {
		name    string
		s       script.Script
		wantErr bool
		wantB   bool
	}{
		{"non-push", script.Script{script.OpFALSE, script.OpRETURN, script.OpDUP}, true, false},
		{"truncated", script.Script{script.OpFALSE, script.OpRETURN, 5, 1}, true, false},
		{"wrong-prefix", *wrong, false, false},
		{"after-filename", withExtra, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, isB, gotErr := DecodeB(&tt.s)
			if (gotErr != nil) != tt.wantErr || isB != tt.wantB {
				t.Fatalf("isB=%v err=%v", isB, gotErr)
			}
		})
	}
}

func TestBFieldCaps(t *testing.T) {
	for _, test := range []struct {
		name                      string
		media, encoding, filename []byte
	}{
		{"media", bytes.Repeat([]byte("m"), MaxBMediaType+1), []byte(PartEncoding), []byte("x.zst.001")},
		{"encoding", []byte(PartMediaType), bytes.Repeat([]byte("e"), MaxBEncoding+1), []byte("x.zst.001")},
		{"filename", []byte(PartMediaType), []byte(PartEncoding), bytes.Repeat([]byte("f"), MaxBFilename+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := &script.Script{}
			_ = s.AppendOpcodes(script.OpFALSE, script.OpRETURN)
			_ = s.AppendPushDataArray([][]byte{[]byte(BPrefix), []byte("data"), test.media, test.encoding, test.filename})
			if _, isB, err := DecodeB(s); err == nil || !isB {
				t.Fatalf("isB=%v error=%v", isB, err)
			}
		})
	}
}
