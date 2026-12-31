package topics

import (
	"bytes"
	"encoding/base64"
	"maps"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestIdentityRevelationID(t *testing.T) {
	tx, _ := readPublishedIdentity(t)
	cert, err := ParseIdentityLockingScript(*tx.Outputs[0].LockingScript)
	require.NoError(t, err)
	id, err := IdentityRevelationID(cert)
	require.NoError(t, err)

	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	alias := func(value wallet.StringBase64) wallet.StringBase64 {
		i := len(value) - 2
		j := strings.IndexByte(alphabet, value[i])
		require.GreaterOrEqual(t, j, 0)
		require.Zero(t, j%4)
		return value[:4] + "\r\n" + value[4:i] + wallet.StringBase64(alphabet[j+1:j+2]) + value[i+1:]
	}
	sig, err := ec.ParseSignature(cert.Signature)
	require.NoError(t, err)
	der := sig.Serialize()
	padded := append(bytes.Clone(der[:4]), 0)
	padded[1]++
	padded[3]++
	padded = append(padded, der[4:]...)
	_, err = ec.ParseDERSignature(padded)
	require.Error(t, err)

	subject, issuer := identityTestKeys(t)
	other := makeIdentityCert(t, subject, issuer)
	const changedName = "revelation-fixture-name"
	check := func(change func(*certificates.VerifiableCertificate)) ([32]byte, error) {
		c := *cert
		op := *cert.RevocationOutpoint
		c.RevocationOutpoint = &op
		c.Keyring = maps.Clone(cert.Keyring)
		change(&c)
		return IdentityRevelationID(&c)
	}
	for name, change := range map[string]func(*certificates.VerifiableCertificate){
		"type spelling":    func(c *certificates.VerifiableCertificate) { c.Type = alias(c.Type) },
		"serial spelling":  func(c *certificates.VerifiableCertificate) { c.SerialNumber = alias(c.SerialNumber) },
		"signature BER":    func(c *certificates.VerifiableCertificate) { c.Signature = padded },
		"encrypted fields": func(c *certificates.VerifiableCertificate) { c.Fields = nil },
	} {
		t.Run(name, func(t *testing.T) {
			got, err := check(change)
			require.NoError(t, err)
			require.Equal(t, id, got)
		})
	}
	for name, change := range map[string]func(*certificates.VerifiableCertificate){
		"type": func(c *certificates.VerifiableCertificate) {
			c.Type = wallet.StringBase64(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
		},
		"serial":          func(c *certificates.VerifiableCertificate) { c.SerialNumber = other.SerialNumber },
		"subject":         func(c *certificates.VerifiableCertificate) { c.Subject = other.Subject },
		"certifier":       func(c *certificates.VerifiableCertificate) { c.Certifier = other.Certifier },
		"revocation txid": func(c *certificates.VerifiableCertificate) { c.RevocationOutpoint.Txid[17] ^= 1 },
		"revocation vout": func(c *certificates.VerifiableCertificate) { c.RevocationOutpoint.Index++ },
		"signature":       func(c *certificates.VerifiableCertificate) { c.Signature = other.Signature },
		"keyring name": func(c *certificates.VerifiableCertificate) {
			for key, value := range c.Keyring {
				delete(c.Keyring, key)
				c.Keyring[changedName] = value
				break
			}
		},
		"keyring value": func(c *certificates.VerifiableCertificate) {
			for key := range c.Keyring {
				c.Keyring[key] = "AA=="
				break
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := check(change)
			require.NoError(t, err)
			require.NotEqual(t, id, got)
		})
	}
	_, err = check(func(c *certificates.VerifiableCertificate) { c.Keyring = nil })
	require.Error(t, err)
	_, err = check(func(c *certificates.VerifiableCertificate) {
		c.Keyring = map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{"bad": "not Base64!"}
	})
	require.Error(t, err)
}
