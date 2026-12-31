package topics

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// ParseIdentityLockingScript parses the already-admitted PushDrop output for
// evidence collection. Callers use CheckIdentityOutput to authenticate admission.
func ParseIdentityLockingScript(lockingScript []byte) (*certificates.VerifiableCertificate, error) {
	lock := script.Script(lockingScript)
	fields := identityPushDropFields(&transaction.TransactionOutput{LockingScript: &lock})
	if len(fields) >= 2 && len(fields) <= maxIdentityFields && len(fields[0]) <= maxIdentityField0 {
		cert, _ := parseVerifiableIdentity(fields[0])
		if cert != nil && len(cert.Keyring) <= maxIdentityKeyring {
			return cert, nil
		}
	}
	return nil, errors.New("identity: cannot parse locking script certificate")
}

// IdentityRevelationID hashes the local binary encoding in DESIGN_3_0B_V2.md
// R4-5. The certificate supplies the BRC-52 tuple and verifier keyring.
func IdentityRevelationID(cert *certificates.VerifiableCertificate) ([32]byte, error) {
	if cert == nil || cert.RevocationOutpoint == nil || cert.Subject.X == nil || cert.Subject.Y == nil ||
		cert.Certifier.X == nil || cert.Certifier.Y == nil {
		return [32]byte{}, errors.New("identity: incomplete revelation certificate")
	}
	typ := decodeIdentityIdentifier(cert.Type)
	serial := decodeIdentityIdentifier(cert.SerialNumber)
	if typ == nil || serial == nil {
		return [32]byte{}, errors.New("identity: invalid revelation type or serial")
	}
	sig, err := ec.ParseSignature(cert.Signature)
	if err != nil {
		return [32]byte{}, errors.New("identity: invalid revelation signature")
	}
	if len(cert.Keyring) == 0 || len(cert.Keyring) > math.MaxUint16 {
		return [32]byte{}, errors.New("identity: invalid revelation keyring size")
	}

	body := []byte{0x01}
	body = append(body, typ...)
	body = append(body, serial...)
	body = append(body, cert.Subject.Compressed()...)
	body = append(body, cert.Certifier.Compressed()...)
	body = append(body, cert.RevocationOutpoint.Txid[:]...)
	body = binary.BigEndian.AppendUint32(body, cert.RevocationOutpoint.Index)
	der := sig.Serialize()
	body = binary.BigEndian.AppendUint16(body, uint16(len(der)))
	body = append(body, der...)
	body = binary.BigEndian.AppendUint16(body, uint16(len(cert.Keyring)))
	names := make([]wallet.CertificateFieldNameUnder50Bytes, 0, len(cert.Keyring))
	for name := range cert.Keyring {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value, err := base64.StdEncoding.DecodeString(string(cert.Keyring[name]))
		if err != nil || len(name) > math.MaxUint16 || !utf8.ValidString(string(name)) || uint64(len(value)) > math.MaxUint32 {
			return [32]byte{}, errors.New("identity: invalid revelation keyring entry")
		}
		body = binary.BigEndian.AppendUint16(body, uint16(len(name)))
		body = append(body, name...)
		body = binary.BigEndian.AppendUint32(body, uint32(len(value)))
		body = append(body, value...)
	}
	return sha256.Sum256(body), nil
}
