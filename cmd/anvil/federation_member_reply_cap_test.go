package main

import (
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
)

type memberZeroBody struct{ left int64 }

func (b *memberZeroBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > b.left {
		n = b.left
	}
	clear(p[:n])
	b.left -= n
	return int(n), nil
}

func (b *memberZeroBody) Close() error { return nil }

// A reply on a route the transport has no limit of its own for (the member sync
// response, or a plain reply from a peer that does not speak BRC-31) is capped
// at netguard.MaxResponseBytes, as the plain route's guard caps every reply. The
// body is a stream of zeros that is never held in memory.
func TestMemberGASPTransportCapsEveryOtherReply(t *testing.T) {
	const streamed = netguard.MaxResponseBytes + 4<<20
	for _, path := range []string{"/member/requestSyncResponse", "/anything-else"} {
		t.Run(path, func(t *testing.T) {
			client := &http.Client{Transport: memberGASPResponseCapTransport{base: memberAuthRoundTripper(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: request, Body: &memberZeroBody{left: streamed}}, nil
			})}}
			request, err := http.NewRequest(http.MethodPost, "http://member.invalid"+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			read, err := io.Copy(io.Discard, response.Body)
			var tooLarge *http.MaxBytesError
			if !errors.As(err, &tooLarge) || tooLarge.Limit != netguard.MaxResponseBytes {
				t.Fatalf("read %d bytes of a %d-byte reply, error %v; want MaxBytesError(%d)", read, int64(streamed), err, netguard.MaxResponseBytes)
			}
		})
	}
}
