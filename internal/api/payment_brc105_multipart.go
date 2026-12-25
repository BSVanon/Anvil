package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

const (
	headerBRC105Transports = "X-BSV-Payment-Transports"
	brc105PaymentPart      = "Content-Disposition: form-data; name=\"x-bsv-payment\"\r\n"
	brc105PaymentHeaders   = brc105PaymentPart + "Content-Type: application/json\r\n\r\n"
	brc105BodyHeaders      = "\r\nContent-Disposition: form-data; name=\"body\"\r\nContent-Type: "
	maxBRC105ContentType   = 1024
	// Default payment transport limits in SDK 4.1.1.
	maxBRC105MultipartPaymentBytes = 4 << 20
	maxBRC105MultipartBodyBytes    = 7 << 20
)

// The boundary and inner Content-Type grammars come from SDK 4.1.1's
// paymentBoundary and paymentPayloadContentType.
var (
	brc105BoundaryPattern    = regexp.MustCompile(`^(?i:multipart/form-data[\t ]*;[\t ]*boundary)=(?:([A-Za-z0-9'()+_,./:=?-]{1,70})|"([A-Za-z0-9'()+_,./:=?-]{1,70})")[\t ]*$`)
	brc105ContentTypePattern = regexp.MustCompile("^[!#$%&'*+.^`|~\\w-]+/[!#$%&'*+.^`|~\\w-]+(?: *;[ -~]*)?$")
)

func isBRC105StorageRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && (r.URL.Path == "/upload" || r.URL.Path == "/renew")
}

// brc105WireBoundary is the boundary of a request whose route row accepts
// multipart payments (payment_binding_table.go), or "" for any other request.
func brc105WireBoundary(r *http.Request) string {
	if _, ok := brc105MultipartRow(r); !ok {
		return ""
	}
	types := r.Header.Values("Content-Type")
	if len(types) != 1 {
		return ""
	}
	match := brc105BoundaryPattern.FindStringSubmatch(types[0])
	if match == nil {
		return ""
	}
	return match[1] + match[2]
}

type brc105MultipartKey struct{}
type brc105MultipartPaymentKey struct{}

func hasBRC105MultipartPayment(r *http.Request) bool {
	return r.Context().Value(brc105MultipartPaymentKey{}) == true
}

func brc105AuthenticatedContentType(value string) string {
	mediaType, _, _ := strings.Cut(value, ";")
	mediaType = strings.TrimSpace(mediaType)
	if strings.EqualFold(mediaType, "multipart/form-data") {
		return value
	}
	return mediaType
}

type brc105MultipartRequest struct {
	boundary string
	wire     []byte
	maxBody  int64
}

func (m brc105MultipartRequest) startsWithPayment() bool {
	start := []byte("--" + m.boundary + "\r\n" + brc105PaymentPart)
	if bytes.HasPrefix(m.wire, start) {
		return true
	}
	// Recognize the reserved first part even in noncanonical MIME, so the
	// strict parser can refuse it. NextRawPart reads the part's headers.
	part, err := multipart.NewReader(bytes.NewReader(m.wire), m.boundary).NextRawPart()
	return err == nil && part.FormName() == "x-bsv-payment"
}

// parse accepts the SDK's exact two-part framing. It returns slices of the
// bounded wire bytes, so the inner body needs no second buffer.
func (m brc105MultipartRequest) parse() (payment []byte, contentType string, body []byte, ok bool) {
	delimiter := []byte("\r\n--" + m.boundary)
	rest, ok := bytes.CutPrefix(m.wire, []byte("--"+m.boundary+"\r\n"+brc105PaymentHeaders))
	if !ok {
		return nil, "", nil, false
	}
	rawPayment, tail, ok := bytes.Cut(rest, delimiter)
	if !ok || bytes.Contains(rawPayment, delimiter[2:]) {
		return nil, "", nil, false
	}
	if bytes.Equal(tail, []byte("--\r\n")) {
		return rawPayment, "", nil, true
	}
	tail, ok = bytes.CutPrefix(tail, []byte(brc105BodyHeaders))
	if !ok {
		return nil, "", nil, false
	}
	rawType, tail, ok := bytes.Cut(tail, []byte("\r\n\r\n"))
	if !ok || len(rawType) > maxBRC105ContentType || !brc105ContentTypePattern.Match(rawType) {
		return nil, "", nil, false
	}
	body, tail, ok = bytes.Cut(tail, delimiter)
	if !ok || !bytes.Equal(tail, []byte("--\r\n")) || bytes.Contains(body, delimiter[2:]) {
		return nil, "", nil, false
	}
	return rawPayment, string(rawType), body, true
}

func writeMalformedBRC105(w http.ResponseWriter, status int) {
	writeCodedError(w, status, "ERR_MALFORMED_PAYMENT", "The BRC-105 payment header is invalid.")
}

// unwrapBRC105Multipart runs as the auth middleware's downstream handler.
// The original wire bytes and outer Content-Type are still in the request
// when the middleware verifies the signature.
func (s *Server) unwrapBRC105Multipart(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, candidate := r.Context().Value(brc105MultipartKey{}).(brc105MultipartRequest)
		if !candidate || !m.startsWithPayment() {
			next.ServeHTTP(w, r)
			return
		}
		rawPayment, contentType, body, ok := m.parse()
		if !ok || len(r.Header.Values(HeaderBSVPayment)) != 0 {
			writeMalformedBRC105(w, http.StatusBadRequest)
			return
		}
		if len(rawPayment) > maxBRC105MultipartPaymentBytes {
			writeMalformedBRC105(w, http.StatusRequestHeaderFieldsTooLarge)
			return
		}
		if object := bytes.TrimSpace(rawPayment); len(object) == 0 || object[0] != '{' || !json.Valid(rawPayment) {
			writeMalformedBRC105(w, http.StatusBadRequest)
			return
		}
		r.Header.Set(HeaderBSVPayment, string(rawPayment))
		ctx := context.WithValue(r.Context(), brc105MultipartKey{}, nil)
		r = r.WithContext(context.WithValue(ctx, brc105MultipartPaymentKey{}, true))
		if int64(len(body)) > m.maxBody {
			if _, sidecarRequest := sidecarEntryOf(r); sidecarRequest {
				writeSidecarFailure(w, r, sidecar.BodyTooLarge()) // the side-car's own over-cap answer
				return
			}
			s.writeBRC31BodyError(w, &http.MaxBytesError{Limit: m.maxBody})
			return
		}
		row, _ := brc105MultipartRow(r)
		next.ServeHTTP(w, setBRC105InnerBody(r, brc105InnerContentType(row.innerType, contentType, len(body)), body))
	})
}

// brc105InnerContentType is the type the handler sees for a body part, by the
// row's rule: as sent, or the type the header transport sends for the same
// SDK call, so both transports serve one request.
func brc105InnerContentType(rule brc105InnerType, contentType string, bodyLen int) string {
	if rule == innerTypeLiteral || contentType == "" {
		return contentType
	}
	contentType = brc105AuthenticatedContentType(contentType)
	if rule == innerTypeNeutral && bodyLen == 0 && strings.EqualFold(contentType, "application/octet-stream") {
		return "" // SDK 4.1.1's label for an untyped zero-byte body
	}
	return contentType
}

func setBRC105InnerBody(r *http.Request, contentType string, body []byte) *http.Request {
	r.Header.Del("Content-Type")
	if r.Header.Get("Content-Length") != "" {
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	r.Body = http.NoBody
	r.ContentLength = int64(len(body))
	r.GetBody = nil
	r.TransferEncoding = nil
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if body != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return withBRC105BodyHash(r, body)
}
