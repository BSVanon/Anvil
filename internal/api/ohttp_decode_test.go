package api

import (
	"bytes"
	"net/http"
	"testing"

	ohttp "github.com/chris-wood/ohttp-go"
)

func marshalOHTTPBinaryRequest(body []byte, trailer http.Header) ([]byte, error) {
	request, err := http.NewRequest(http.MethodPost, "https://node.invalid/decode", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Trailer = trailer
	binaryRequest := ohttp.BinaryRequest(*request)
	return binaryRequest.Marshal()
}

func mustMarshalOHTTPBinaryRequest(t *testing.T, body []byte, trailer http.Header) []byte {
	t.Helper()
	raw, err := marshalOHTTPBinaryRequest(body, trailer)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDecodeOHTTPInnerRequestRejectsMalformed(t *testing.T) {
	valid := mustMarshalOHTTPBinaryRequest(t, []byte("body"), nil)
	for _, test := range []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: nil},
		{name: "unknown frame", raw: []byte{0xff}},
		{name: "truncated frame", raw: valid[:1]},
		{name: "truncated control", raw: valid[:len(valid)/2]},
		{name: "truncated trailers", raw: valid[:len(valid)-1]},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := decodeOHTTPInnerRequest(test.raw)
			if err == nil || request != nil {
				t.Fatalf("decode = (%v, %v), want invalid request", request, err)
			}
		})
	}
}

func TestDecodeOHTTPInnerRequestRejectsTrailer(t *testing.T) {
	raw := mustMarshalOHTTPBinaryRequest(t, []byte("body"), http.Header{"X-Inner-Trailer": {"forbidden"}})
	request, err := decodeOHTTPInnerRequest(raw)
	if err == nil || request != nil {
		t.Fatalf("decode = (%v, %v), want invalid request", request, err)
	}
}

func FuzzOHTTPInnerDecode(f *testing.F) {
	valid, err := marshalOHTTPBinaryRequest([]byte("body"), nil)
	if err != nil {
		f.Fatal(err)
	}
	trailer, err := marshalOHTTPBinaryRequest([]byte("body"), http.Header{"X-Inner-Trailer": {"forbidden"}})
	if err != nil {
		f.Fatal(err)
	}
	for _, raw := range [][]byte{nil, []byte{0xff}, valid[:1], valid[:len(valid)/2], valid[:len(valid)-1], valid, trailer} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _ = decodeOHTTPInnerRequest(raw)
	})
}
