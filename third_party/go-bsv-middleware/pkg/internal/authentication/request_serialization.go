package authentication

import (
	"bytes"
	"cmp"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/util"
)

// The en-US localeCompare order for lowercase HTTP token characters. Unlike
// byte order, it puts all punctuation before digits, with underscore first.
const sdkHeaderAlphabet = "_-!.'*&#%`^+|~$0123456789abcdefghijklmnopqrstuvwxyz"

type requestPayloadHeader struct{ name, value string }

func compareSDKHeaderNames(a, b requestPayloadHeader) int {
	for i := 0; i < min(len(a.name), len(b.name)); i++ {
		if a.name[i] != b.name[i] {
			return cmp.Compare(strings.IndexByte(sdkHeaderAlphabet, a.name[i]), strings.IndexByte(sdkHeaderAlphabet, b.name[i]))
		}
	}
	return cmp.Compare(len(a.name), len(b.name))
}

// sdkOrderRequestPayload reuses the initial payload's method, query and header
// values, including the full multipart Content-Type.
func sdkOrderRequestPayload(payload []byte, req *http.Request) ([]byte, error) {
	reader := util.NewReaderHoldError(payload)
	reader.Reader.Pos = brc104.RequestIDLength
	reader.ReadString() // method
	pathStart := reader.Reader.Pos
	reader.ReadString() // decoded path
	pathEnd := reader.Reader.Pos
	reader.ReadOptionalString() // query
	queryEnd := reader.Reader.Pos
	count := reader.ReadVarIntCount()
	headers := make([]requestPayloadHeader, 0, count)
	for range count {
		headers = append(headers, requestPayloadHeader{reader.ReadString(), reader.ReadString()})
	}
	if reader.Err != nil {
		return nil, reader.Err
	}
	for _, header := range headers {
		for i := range len(header.name) {
			if strings.IndexByte(sdkHeaderAlphabet, header.name[i]) < 0 {
				return nil, nil
			}
		}
		if header.name == "content-type" {
			mediaType, _, _ := strings.Cut(header.value, ";")
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "multipart/") {
				_, params, err := mime.ParseMediaType(header.value)
				if err != nil || params["boundary"] == "" {
					return nil, nil
				}
			}
		}
	}
	if slices.IsSortedFunc(headers, compareSDKHeaderNames) {
		// With identical header order, an escaped preimage may also name
		// a different target under decoded-path serialization. The signed
		// bytes carry no format marker. Keep using the decoded path here.
		return nil, nil
	}

	body := payload[reader.Reader.Pos:]
	if bytes.Equal(body, []byte{2, '{', '}'}) {
		// go-sdk restores the reader before defaulting empty JSON to {}.
		// Retry only when the length-prefixed {} also describes the reader.
		if req.Body == nil {
			return nil, nil
		}
		actual, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(actual))
		if !bytes.Equal(actual, body[1:]) {
			return nil, nil
		}
	}

	slices.SortStableFunc(headers, compareSDKHeaderNames)
	escaped := req.URL.EscapedPath()
	if escaped == "" {
		escaped = "/"
	}
	writer := util.NewWriter()
	writer.WriteBytes(payload[:pathStart])
	writer.WriteString(escaped)
	writer.WriteBytes(payload[pathEnd:queryEnd])
	writer.WriteVarInt(uint64(len(headers)))
	for _, header := range headers {
		writer.WriteString(header.name)
		writer.WriteString(header.value)
	}
	writer.WriteBytes(body)
	return writer.Buf, nil
}
