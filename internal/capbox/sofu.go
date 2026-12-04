package capbox

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/bsv-blockchain/go-sdk/message"
)

// Secure-on-first-use. A queue with the option on accepts only signed sends.
// The signature is a BRC-77 signed message (go-sdk message.Sign, or
// SignedMessage.sign in @bsv/sdk) for anyone to verify, over SignedPreimage.
// The first valid send binds its signing key to the queue; every later send
// must be signed by the same key. A sender should use a fresh random key for
// each queue, not an identity key.
//
// The node stores only a per-queue keyed digest (BoundKeyHash), never the key,
// and no public answer shows it. The HMAC key is outside the database.

// SignedPreimagePrefix starts the text a secure-on-first-use send signs.
const SignedPreimagePrefix = "anvil-queue-send/v1"

// brc77 layout: version(4) sender key(33) verifier(1 when "anyone")
// key ID(32) DER signature (8 bytes at least).
const (
	brc77KeyStart   = 4
	brc77KeyEnd     = brc77KeyStart + 33
	brc77MinAnyone  = brc77KeyEnd + 1 + 32 + 8
	boundHashDomain = "anvil-queue-sofu/v1\n"
)

var errSignature = errors.New("capbox: bad sender signature")

// SignedPreimage is the exact text a secure-on-first-use send signs:
//
//	anvil-queue-send/v1 \n <queue id> \n <unix seconds> \n <hex SHA-256 of the body>
func SignedPreimage(id, unixTime string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(SignedPreimagePrefix + "\n" + id + "\n" + unixTime + "\n" + hex.EncodeToString(sum[:]))
}

// verifySenderSignature checks a signed send and returns its compressed signing
// key so the store can make a node-keyed, per-queue binding digest.
func verifySenderSignature(id string, req SendRequest, now time.Time, window time.Duration) (compressedKey []byte, err error) {
	signedAt, err := strconv.ParseInt(req.Time, 10, 64)
	if err != nil || req.Time != strconv.FormatInt(signedAt, 10) {
		return nil, errSignature
	}
	if signedAt < now.Add(-window).Unix() || signedAt > now.Add(window).Unix() {
		return nil, errSignature
	}
	sig := req.Signature
	// Only signatures for "anyone" (verifier byte 0) are accepted: the node
	// holds no private key a sender could address.
	if len(sig) < brc77MinAnyone || sig[brc77KeyEnd] != 0 {
		return nil, errSignature
	}
	ok, err := verifyBRC77(SignedPreimage(id, req.Time, req.Body), sig)
	if err != nil || !ok {
		return nil, errSignature
	}
	return sig[brc77KeyStart:brc77KeyEnd], nil
}

// verifyBRC77 is message.Verify, with a panic in the parser turned into an
// error.
func verifyBRC77(preimage, sig []byte) (ok bool, err error) {
	defer func() {
		if recover() != nil {
			ok, err = false, errSignature
		}
	}()
	return message.Verify(preimage, sig, nil)
}

func equalHex(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
