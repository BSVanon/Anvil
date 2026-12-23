package envelope

import "strings"

// canonicalPubkeyHex returns the compressed lower-case hex form of a signer's
// public key, whatever encoding the envelope carried: compressed, uncompressed
// (04) or hybrid (06, 07), in either hex case. A valid signature verifies under
// every encoding of one key (the pubkey is not part of the signing digest), so
// one publisher can sign two envelopes with differently encoded pubkey fields.
// The check is by shape only (length and prefix; the key is never parsed), so
// a string of the right shape with garbage contents still reports true. An
// envelope that passed Validate always has a well-formed key; any other shape
// reports false and is compared as plain text only.
func canonicalPubkeyHex(pubkey string) (string, bool) {
	key := strings.ToLower(pubkey)
	switch {
	case len(key) == 66 && (strings.HasPrefix(key, "02") || strings.HasPrefix(key, "03")):
		return key, true
	case len(key) == 130 && (strings.HasPrefix(key, "04") || strings.HasPrefix(key, "06") || strings.HasPrefix(key, "07")):
		parity := key[len(key)-1] // last hex digit of Y: odd digit means odd Y
		prefix := "02"
		if strings.IndexByte("13579bdf", parity) >= 0 {
			prefix = "03"
		}
		return prefix + key[2:66], true
	}
	return "", false
}

// samePublisher reports whether two envelope pubkey fields name the same key.
func samePublisher(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	ca, okA := canonicalPubkeyHex(a)
	cb, okB := canonicalPubkeyHex(b)
	return okA && okB && ca == cb
}
