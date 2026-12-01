package declared

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestConvertCaptureValueEveryType(t *testing.T) {
	publicKey, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	if err != nil {
		t.Fatal(err)
	}
	invalidPoint := append([]byte{0x02}, bytes.Repeat([]byte{0xff}, 32)...)
	certificateJSON := validCertificateJSON(t, publicKey)
	tests := []struct {
		name        string
		capture     Capture
		memberMatch MemberMatch
		valid       []byte
		invalid     []byte
	}{
		{"bytes", Capture{Type: "bytes", Len: uint64Pointer(1)}, "", []byte{1}, nil},
		{"utf8", Capture{Type: "utf8"}, "", []byte("hello"), []byte{0xff}},
		{"hex", Capture{Type: "hex", Len: uint64Pointer(1)}, "", []byte{1}, []byte{1, 2}},
		{"pubkey", Capture{Type: "pubkey"}, "", publicKey, invalidPoint},
		{"uint_le", Capture{Type: "uint_le"}, "", []byte{1, 2}, bytes.Repeat([]byte{1}, 9)},
		{"varint", Capture{Type: "varint"}, "", []byte{0xfd, 0xfd, 0}, []byte{0xfd, 1}},
		{"uint_string", Capture{Type: "uint_string", LeadingZeros: "allow"}, "", []byte("007"), []byte("x")},
		{"uint_text", Capture{Type: "uint_text", LeadingZeros: "refuse"}, "", []byte("7"), []byte("07")},
		{"int", Capture{Type: "int"}, "", []byte("-1"), []byte("1.2")},
		{"json", Capture{Type: "json"}, "", []byte(`{"b":1,"a":2}`), []byte(`"scalar"`)},
		{"json_any", Capture{Type: "json_any"}, "", []byte(`"scalar"`), []byte(`{`)},
		{"typed_record", Capture{Type: "typed_record", Fields: []TypedRecordField{{Name: "value", Type: "string"}}}, MemberMatchCaseFold, []byte(`{"VALUE":"x"}`), []byte(`{"value":1}`)},
		{"https_url", Capture{Type: "https_url"}, "", []byte("https://example.test/x"), []byte("ftp://example.test/x")},
		{"p2pkh_address", Capture{Type: "p2pkh_address"}, "", make([]byte, 20), make([]byte, 19)},
		{"wallet_protocol", Capture{Type: "wallet_protocol"}, "", []byte(`[1,"test name"]`), []byte(`[3,"test name"]`)},
		{"certificate", Capture{Type: "certificate"}, "", certificateJSON, []byte(`{}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ConvertCaptureValue(test.capture, test.memberMatch, test.valid); err != nil {
				t.Fatalf("valid conversion: %v", err)
			}
			if _, err := ConvertCaptureValue(test.capture, test.memberMatch, test.invalid); err == nil || errorCode(err) != CodeInvalid {
				t.Fatalf("invalid conversion error = %v, want invalid", err)
			}
		})
	}
}

func TestTypedRecordNumberKeepsOutOfRangeLiteral(t *testing.T) {
	capture := Capture{Type: "typed_record", Fields: []TypedRecordField{{Name: "n", Type: "number"}}}
	for _, source := range [][]byte{[]byte(`{"n":1e999}`), []byte(`{"n":"1e999"}`)} {
		converted, err := ConvertCaptureValue(capture, MemberMatchExact, source)
		if err != nil {
			t.Fatalf("ConvertCaptureValue(%s): %v", source, err)
		}
		if got, want := string(converted.JSON), `{"n":1e999}`; got != want {
			t.Fatalf("converted JSON = %s, want %s", got, want)
		}
	}
}

func validCertificateJSON(t *testing.T, encodedKey []byte) []byte {
	t.Helper()
	key, err := ec.ParsePubKey(encodedKey)
	if err != nil {
		t.Fatal(err)
	}
	encoded32 := base64.StdEncoding.EncodeToString(make([]byte, 32))
	certificate := certificates.Certificate{
		Type:               wallet.StringBase64(encoded32),
		SerialNumber:       wallet.StringBase64(encoded32),
		Subject:            *key,
		Certifier:          *key,
		RevocationOutpoint: &transaction.Outpoint{},
		Fields:             map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{},
	}
	data, err := json.Marshal(&certificate)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func uint64Pointer(value uint64) *uint64 { return &value }
