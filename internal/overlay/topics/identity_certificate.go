package topics

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"sort"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"golang.org/x/text/collate"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/language"
)

type certificateSignatureOrder uint8

const (
	certificateSignatureInvalid certificateSignatureOrder = iota
	certificateSignatureByteOrder
	certificateSignatureRootOrder
)

// BRC-52 §Field Encoding and Historical Ordering defines no universal
// comparator. Anvil verifies UTF-8 byte order, then CLDR root order (x/text
// with language.Und). A certificate is covered when its issuer's field order
// matches either order. That covers every set of lowercase ASCII names signed
// in either order. Locale tailorings and differences between Node's ICU data
// and x/text can produce orders outside this profile.
func verifyIdentityCertificate(ctx context.Context, verifier *wallet.ProtoWallet, cert *certificates.Certificate, names []string) certificateSignatureOrder {
	signature, err := ec.ParseSignature(cert.Signature)
	if err != nil {
		return certificateSignatureInvalid
	}
	// BRC-52 §Signature Creation and Verification and ts-sdk 9e3ede6b
	// src/auth/certificates/Certificate.ts:213-226 define these verify arguments.
	args := wallet.VerifySignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate signature"},
			KeyID:        string(cert.Type) + " " + string(cert.SerialNumber),
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: &cert.Certifier},
		},
		Signature: signature,
	}
	verify := func(order []string) bool {
		args.Data = identityCertificatePreimage(cert, order)
		if args.Data == nil {
			return false
		}
		result, err := verifier.VerifySignature(ctx, args, "")
		return err == nil && result != nil && result.Valid
	}

	byBytes := slices.Clone(names)
	slices.Sort(byBytes) // go-sdk v1.7.10 wallet/serializer/certificate.go:42-48.
	if verify(byBytes) {
		return certificateSignatureByteOrder
	}

	root := collate.New(language.Und)
	byRoot := slices.Clone(names)
	sort.SliceStable(byRoot, func(i, j int) bool {
		return root.CompareString(byRoot[i], byRoot[j]) < 0
	})
	if !slices.Equal(byBytes, byRoot) && verify(byRoot) {
		return certificateSignatureRootOrder
	}
	return certificateSignatureInvalid
}

// identityCertificatePreimage writes CertificateBinary(false) as defined by
// BRC-52 §Certificate Binary Format and ts-sdk 9e3ede6b Certificate.ts:89-138.
func identityCertificatePreimage(cert *certificates.Certificate, names []string) []byte {
	if cert.RevocationOutpoint == nil || cert.Subject.X == nil || cert.Certifier.X == nil || len(names) != len(cert.Fields) {
		return nil
	}
	w := util.NewWriter()
	for _, id := range []wallet.StringBase64{cert.Type, cert.SerialNumber} {
		decoded := decodeIdentityIdentifier(id)
		if decoded == nil {
			return nil
		}
		w.WriteBytes(decoded) // Certificate.ts:92-98
	}
	w.WriteBytes(cert.Subject.Compressed())              // Certificate.ts:100-102
	w.WriteBytes(cert.Certifier.Compressed())            // Certificate.ts:104-106
	w.WriteBytesReverse(cert.RevocationOutpoint.Txid[:]) // Certificate.ts:108-111, txid display order
	w.WriteVarInt(uint64(cert.RevocationOutpoint.Index)) // Certificate.ts:112
	w.WriteVarInt(uint64(len(names)))                    // Certificate.ts:117
	for _, name := range names {
		value, ok := cert.Fields[wallet.CertificateFieldNameUnder50Bytes(name)]
		if !ok {
			return nil
		}
		w.WriteString(name)          // Certificate.ts:121-124, VarInt byte length then UTF-8.
		w.WriteString(string(value)) // Certificate.ts:126-129, the original Base64 text.
	}
	return w.Buf
}

// BRC-52 §Primitive Types requires a 32-byte type and serial number.
// Decode as go-sdk v1.7.10 and ts-sdk 9e3ede6b (primitives/utils.ts:116-178)
// both accept standard Base64: line breaks and unused padding bits are
// ignored. Then require exactly 32 bytes. URL-safe or unpadded spellings
// stay refused (D-3.0-5).
func decodeIdentityIdentifier(id wallet.StringBase64) []byte {
	decoded, err := base64.StdEncoding.DecodeString(string(id))
	if err != nil || len(decoded) != 32 {
		return nil
	}
	return decoded
}

const identityUTF8BOM = "\uFEFF"

// The pinned SDK's toUTF8 uses TextDecoder (src/primitives/utils.ts:197-198).
// Decode before JSON parsing to replace each maximal invalid subpart once.
func decodeIdentityJSON(field []byte) ([]byte, error) {
	return unicode.UTF8BOM.NewDecoder().Bytes(field)
}

// The input is the last fields member from an already validated JSON object.
// JSON.parse keeps a member's first position and its last value, which also
// preserves the order of distinct field names that compare equal.
func orderedIdentityFields(raw json.RawMessage) ([]string, map[string]json.RawMessage, bool) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return nil, nil, false
	}
	entries := make(map[string]json.RawMessage)
	var names []string
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, nil, false
		}
		name := token.(string) // An object token is always a string member name.
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, nil, false
		}
		if _, seen := entries[name]; !seen {
			names = append(names, name)
		}
		entries[name] = value
	}
	return names, entries, true
}
