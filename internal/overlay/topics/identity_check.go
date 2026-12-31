package topics

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// VerdictKind distinguishes admission, a shape mismatch, refusal, and interruption.
type VerdictKind uint8

const (
	Admit VerdictKind = iota
	NotIdentity
	Refused
	Transient
)

// Verdict carries a fixed reason code for refusals.
type Verdict struct {
	Kind VerdictKind
	Code string
}

// CheckedIdentity is the parsed BRC-52 certificate and its publicly revealed fields.
type CheckedIdentity struct {
	Subject, Certifier string
	Type, SerialNumber string
	RevocationOutpoint string
	Revealed           map[string]string
	Cert               *certificates.VerifiableCertificate
}

const (
	maxIdentityField0  = 64 << 10
	maxIdentityFields  = 64
	maxIdentityKeyring = 32
	maxIdentityOutputs = 8
)

// CheckIdentityOutput applies the same admission rule to a candidate anywhere
// its full transaction is available.
func CheckIdentityOutput(ctx context.Context, tx *transaction.Transaction, vout uint32) (*CheckedIdentity, Verdict) {
	if ctx.Err() != nil {
		return nil, Verdict{Kind: Transient}
	}
	return checkIdentityOutput(ctx, tx, vout, identityOutputLimitExceeded(tx))
}

// Admission computes the transaction limit once for its entire output walk.
// After the shape scan, admission does at most 24 signature checks (8 subject,
// 16 certifier) and 256 field decryptions with their keyring unwraps.
func identityOutputLimitExceeded(tx *transaction.Transaction) bool {
	if tx == nil {
		return false
	}
	count := 0
	for _, out := range tx.Outputs {
		fields := identityPushDropFields(out)
		if len(fields) < 2 {
			continue
		}
		// Match TextDecoder's leading BOM handling. Replacement of invalid
		// UTF-8 within JSON strings does not affect this shape check.
		first := bytes.TrimLeft(bytes.TrimPrefix(fields[0], []byte(identityUTF8BOM)), " \t\n\r")
		if len(first) != 0 && first[0] == '{' && json.Valid(first) {
			count++
			if count > maxIdentityOutputs {
				return true
			}
		}
	}
	return false
}

func identityPushDropFields(out *transaction.TransactionOutput) [][]byte {
	if out == nil || out.LockingScript == nil {
		return nil
	}
	// BRC-48 §Specification defines PushDrop. This path uses the lock-before
	// form emitted by ts-sdk 9e3ede6b src/identity/IdentityClient.ts:88-99
	// and decoded by go-sdk v1.7.10 transaction/template/pushdrop/pushdrop.go:20-49.
	if decoded := pushdrop.Decode(out.LockingScript); decoded != nil {
		return decoded.Fields
	}
	return nil
}

func checkIdentityOutput(ctx context.Context, tx *transaction.Transaction, vout uint32, overLimit bool) (checked *CheckedIdentity, verdict Verdict) {
	// The scan and verifier can finish their current operation after cancellation.
	// Give the interruption precedence over any result they return.
	defer func() {
		if ctx.Err() != nil {
			checked, verdict = nil, Verdict{Kind: Transient}
		}
	}()
	if overLimit {
		return nil, Verdict{Kind: Refused, Code: "tx_identity_outputs"}
	}
	if tx == nil || uint64(vout) >= uint64(len(tx.Outputs)) {
		return nil, Verdict{Kind: NotIdentity}
	}
	fields := identityPushDropFields(tx.Outputs[vout])
	if len(fields) < 2 {
		return nil, Verdict{Kind: NotIdentity}
	}
	if len(fields[0]) > maxIdentityField0 {
		return nil, Verdict{Kind: Refused, Code: "field0_size"}
	}
	if len(fields) > maxIdentityFields {
		return nil, Verdict{Kind: Refused, Code: "field_count"}
	}
	cert, fieldNames := parseVerifiableIdentity(fields[0])
	if cert == nil {
		return nil, Verdict{Kind: NotIdentity}
	}
	if len(cert.Keyring) > maxIdentityKeyring || len(cert.Fields) > maxIdentityFields {
		return nil, Verdict{Kind: Refused, Code: "keyring_size"}
	}
	if ctx.Err() != nil {
		return nil, Verdict{Kind: Transient}
	}
	// ts-sdk 9e3ede6b src/identity/IdentityClient.ts:78-99 selects scalar 1
	// as the verifier and signs the concatenated payload. Its protocol and
	// key ID are in src/identity/types/index.ts:19-24.
	privateKey, _ := ec.PrivateKeyFromBytes([]byte{1})
	anyone, err := wallet.NewCompletedProtoWallet(privateKey)
	if err != nil || !verifyIdentityFields(ctx, anyone, &cert.Subject, fields) {
		return nil, Verdict{Kind: Refused, Code: "field_signature"}
	}
	if ctx.Err() != nil {
		return nil, Verdict{Kind: Transient}
	}

	if verifyIdentityCertificate(ctx, anyone.ProtoWallet, &cert.Certificate, fieldNames) == certificateSignatureInvalid {
		return nil, Verdict{Kind: Refused, Code: "cert_signature"}
	}
	if ctx.Err() != nil {
		return nil, Verdict{Kind: Transient}
	}

	// BRC-52 §Verifiable Certificates permits an absent or empty keyring.
	// Admission requires public fields (ts-stack f999e0c1
	// overlays/topics/src/identity/IdentityTopicManager.ts:42-48).
	if len(cert.Keyring) == 0 || cert.Fields == nil {
		return nil, Verdict{Kind: Refused, Code: "no_revealed_fields"}
	}
	revealed, err := cert.DecryptFields(ctx, anyone, false, "")
	if err != nil {
		return nil, Verdict{Kind: Refused, Code: "keyring_decrypt"}
	}
	if len(revealed) == 0 {
		return nil, Verdict{Kind: Refused, Code: "no_revealed_fields"}
	}

	return &CheckedIdentity{
		Subject:            hex.EncodeToString(cert.Subject.Compressed()),
		Certifier:          hex.EncodeToString(cert.Certifier.Compressed()),
		Type:               string(cert.Type),
		SerialNumber:       string(cert.SerialNumber),
		RevocationOutpoint: cert.RevocationOutpoint.String(),
		Revealed:           revealed,
		Cert:               cert,
	}, Verdict{Kind: Admit}
}

func verifyIdentityFields(ctx context.Context, anyone *wallet.CompletedProtoWallet, subject *ec.PublicKey, fields [][]byte) bool {
	// ts-stack f999e0c1 overlays/topics/src/identity/IdentityTopicManager.ts:28-40.
	last := len(fields) - 1
	signature, err := ec.ParseSignature(fields[last])
	if err != nil {
		return false
	}
	result, err := anyone.VerifySignature(ctx, wallet.VerifySignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity"},
			KeyID:        "1",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: subject},
		},
		Data:      bytes.Join(fields[:last], nil),
		Signature: signature,
	}, "")
	return err == nil && result != nil && result.Valid
}

func parseVerifiableIdentity(field []byte) (*certificates.VerifiableCertificate, []string) {
	// RawMessage map entries replace duplicates before typed decoding.
	// This keeps the last whole fields or keyring object, like JSON.parse
	// in ts-stack f999e0c1 overlays/topics/src/identity/IdentityTopicManager.ts:16-26.
	// Object member names are case-sensitive.
	text, err := decodeIdentityJSON(field)
	if err != nil {
		return nil, nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(text, &members); err != nil || members == nil {
		return nil, nil
	}
	// BRC-52 §Primitive Types requires a compressed hex key. The SDK
	// subsequently parses and validates the curve point.
	for _, name := range []string{"subject", "certifier"} {
		var key string
		if err := json.Unmarshal(members[name], &key); err != nil ||
			len(key) != 66 || (key[:2] != "02" && key[:2] != "03") {
			return nil, nil
		}
	}
	fieldNames, fields, ok := orderedIdentityFields(members["fields"])
	if !ok {
		return nil, nil
	}
	for name, raw := range members {
		switch name {
		case "type", "serialNumber", "subject", "certifier", "revocationOutpoint", "signature":
		case "fields":
			members[name], _ = json.Marshal(fields)
		case "keyring":
			var entries map[string]json.RawMessage
			if err := json.Unmarshal(raw, &entries); err != nil {
				return nil, nil
			}
			for _, entry := range entries {
				if len(entry) == 0 || entry[0] != '"' {
					return nil, nil
				}
			}
			members[name], _ = json.Marshal(entries)
		default:
			// The wire constructor takes only the certificate and verifier
			// keyring (ts-stack IdentityTopicManager.ts:16-26), never a
			// publisher-supplied decryption cache.
			delete(members, name)
		}
	}

	normalized, err := json.Marshal(members)
	if err != nil {
		return nil, nil
	}
	var cert certificates.VerifiableCertificate
	if err := json.Unmarshal(normalized, &cert); err != nil {
		return nil, nil
	}
	return &cert, fieldNames
}
