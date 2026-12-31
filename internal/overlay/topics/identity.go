package topics

// Canonical upstream primitive — Identity (BRC-52 verifiable identity
// certificates).
//
// **Hosted in Anvil today as a pragmatic transitional placement**; the
// long-term home is `bsv-blockchain/go-overlay-discovery-services` once
// that repo gains a topic-impl partition for non-SHIP/SLAP canonical
// primitives. To be PR'd upstream when that home exists; this file
// becomes a one-line re-export at that point.
//
// Port source: `bsv-blockchain/overlay-express-examples` →
// `ts-stack/packages/overlays/topics/src/identity/IdentityTopicManager.ts`.
import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// IdentityTopicName is the BRC-87 canonical name for the BRC-52 identity
// certificate publication topic.
const IdentityTopicName = "tm_identity"

// IdentityEntry is the metadata Anvil derives from an admitted BRC-52
// certificate. The subject and certifier keys also serve as lookup selectors.
type IdentityEntry struct {
	// IdentityKey is the hex-encoded compressed subject public key
	// from the canonical Certificate.Subject. Primary lookup key.
	IdentityKey string `json:"identity_key"`
	// CertifierKey is the hex-encoded compressed Certifier pubkey.
	// Lookups filter by this to scope to a trusted certifier set.
	CertifierKey string `json:"certifier_key,omitempty"`
	// CertType is the canonical Certificate.Type (base64). Useful for
	// scoping queries to a specific cert type (paymail, BRC-52, etc.).
	CertType string `json:"cert_type,omitempty"`
	// SerialNumber is the canonical Certificate.SerialNumber (base64).
	SerialNumber       string            `json:"serial_number,omitempty"`
	RevocationOutpoint string            `json:"revocation_outpoint,omitempty"`
	Revealed           map[string]string `json:"revealed,omitempty"`
}

// IdentityTopicManager checks the subject's PushDrop field signature,
// the certifier's BRC-52 signature and the public revelation keyring.
// See ts-stack f999e0c1 overlays/topics/src/identity/IdentityTopicManager.ts:11-49
// and ts-sdk 9e3ede6b src/identity/IdentityClient.ts:78-99.
type IdentityTopicManager struct {
	log admitLogger
}

// NewIdentityTopicManager constructs an Identity topic manager. Pass
// WithLogger to surface per-output admission-skip reasons (matching the
// canonical console.error/console.warn narration); with no options the
// manager stays silent.
func NewIdentityTopicManager(opts ...TopicOption) *IdentityTopicManager {
	return &IdentityTopicManager{log: newAdmitLogger(opts...)}
}

// Admit evaluates a transaction for identity certificate outputs.
func (m *IdentityTopicManager) Admit(txData []byte, previousUTXOs []anviloverlay.AdmittedOutput) (*anviloverlay.AdmittanceInstructions, error) {
	return m.AdmitContext(context.Background(), txData, previousUTXOs)
}

// AdmitContext is Admit under ctx: the submit's deadline ends the loop over the
// transaction's outputs, each of which can cost a signature verification, so a
// transaction with very many outputs cannot outlast it.
func (m *IdentityTopicManager) AdmitContext(ctx context.Context, txData []byte, previousUTXOs []anviloverlay.AdmittedOutput) (*anviloverlay.AdmittanceInstructions, error) {
	tx, err := transaction.NewTransactionFromBytes(txData)
	if err != nil {
		return nil, fmt.Errorf("identity: invalid transaction: %w", err)
	}

	var outputsToAdmit []int
	var coinsRemoved []int
	outputMetadata := make(map[int]json.RawMessage)

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	overLimit := identityOutputLimitExceeded(tx)
	for i := range tx.Outputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		checked, verdict := checkIdentityOutput(ctx, tx, uint32(i), overLimit)
		if verdict.Kind == Transient {
			return nil, ctx.Err()
		}
		if verdict.Kind == Refused {
			m.log.skip(IdentityTopicName, i, verdict.Code)
		}
		if verdict.Kind != Admit {
			continue
		}
		entry := IdentityEntry{
			IdentityKey:        checked.Subject,
			CertifierKey:       checked.Certifier,
			CertType:           checked.Type,
			SerialNumber:       checked.SerialNumber,
			RevocationOutpoint: checked.RevocationOutpoint,
			Revealed:           checked.Revealed,
		}
		outputsToAdmit = append(outputsToAdmit, i)
		if meta, err := json.Marshal(entry); err == nil {
			outputMetadata[i] = meta
		}
	}

	// ts-stack f999e0c1 IdentityTopicManager.ts:63-82 retains no prior outputs.
	for i := range previousUTXOs {
		coinsRemoved = append(coinsRemoved, i)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(outputsToAdmit) == 0 && len(coinsRemoved) == 0 {
		// Mirrors the canonical "no outputs admitted" console.error path.
		m.log.nothingAdmitted(IdentityTopicName)
		return nil, nil
	}

	return &anviloverlay.AdmittanceInstructions{
		OutputsToAdmit: outputsToAdmit,
		CoinsToRetain:  nil,
		CoinsRemoved:   coinsRemoved,
		OutputMetadata: outputMetadata,
	}, nil
}

// GetDocumentation returns the human-readable purpose of the topic.
func (m *IdentityTopicManager) GetDocumentation() string {
	return "Identity (BRC-52) Topic Manager: admits PushDrop identity certificates with a valid " +
		"subject field signature, a valid certifier certificate signature, and at least one publicly revealed attribute.\n\n" +
		"Certificate field order\n" +
		"Anvil verifies certificates signed in UTF-8 byte order or CLDR root order. " +
		"Use lowercase ASCII field names and sign in one of these orders. " +
		"Locale-specific ordering or collation differences can lead to a cert_signature refusal. " +
		"See BRC-52, Field Encoding and Historical Ordering."
}

// GetMetadata returns machine-readable metadata.
func (m *IdentityTopicManager) GetMetadata() map[string]interface{} {
	return map[string]interface{}{
		"brc":      52,
		"protocol": "identity",
		"purpose":  "verifiable-identity-certificate-publication",
	}
}

// ParseIdentityOutput PushDrop-decodes a locking script and validates
// it as a BRC-52 identity certificate. Returns (entry, nil) on a valid
// signed cert, (nil, nil) on a non-identity script, (nil, err) on a
// signature-verification failure.
//
// The legacy lookup index uses this script-only path until it can apply
// CheckIdentityOutput to the whole transaction.
func ParseIdentityOutput(ctx context.Context, scriptBytes []byte) (*IdentityEntry, error) {
	if len(scriptBytes) == 0 {
		return nil, nil
	}
	s := script.NewFromBytes(scriptBytes)
	if s == nil {
		return nil, nil
	}
	decoded := pushdrop.Decode(s)
	if decoded == nil {
		return nil, nil
	}
	fields := decoded.Fields
	// IdentityTopicManager.ts:18-19 requires the JSON cert in field[0].
	// A signature field is appended at the end (popped before signing).
	if len(fields) < 2 {
		return nil, nil
	}
	text, err := decodeIdentityJSON(fields[0])
	if err != nil {
		return nil, nil
	}
	var cert struct {
		certificates.Certificate
		RawFields json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(text, &cert); err != nil {
		return nil, nil // not a JSON cert — not an identity output
	}
	names, _, ok := orderedIdentityFields(cert.RawFields)
	if !ok {
		return nil, nil
	}
	if len(cert.RawFields) != 0 && json.Unmarshal(cert.RawFields, &cert.Fields) != nil {
		return nil, nil
	}
	verifier, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypeAnyone})
	if err != nil {
		return nil, fmt.Errorf("identity: certificate verify: %w", err)
	}
	if verifyIdentityCertificate(ctx, verifier, &cert.Certificate, names) == certificateSignatureInvalid {
		return nil, fmt.Errorf("identity: certificate verify: %w", certificates.ErrInvalidSignature)
	}

	return &IdentityEntry{
		IdentityKey:  hex.EncodeToString(cert.Subject.Compressed()),
		CertifierKey: hex.EncodeToString(cert.Certifier.Compressed()),
		CertType:     string(cert.Type),
		SerialNumber: string(cert.SerialNumber),
	}, nil
}
