package api

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A stored credential has its own scheme. Settlement may have ignored
// other headers when the customer paid, so it alone selects on a miss.
func paidResultMethod(r *http.Request) paymentMethod {
	return selectPaymentMethod(r, r.Header.Get(HeaderBSVPayment) == "" && r.Header.Get(headerBRC121Beef) != "")
}

// The key binds the verifier's canonical subject transaction and the scheme
// identifiers. The receipt must name the same transaction before saving it.
func paidResultCredential(r *http.Request, method paymentMethod) (key, txid string) {
	var tx *transaction.Transaction
	var fields []string
	switch method {
	case paymentMethodDirect:
		_, parsed, err := decodeDirectPaymentHeader(r.Header.Get(HeaderBSVPayment))
		if err != nil {
			return "", ""
		}
		tx = parsed
	case paymentMethodBRC105:
		payment, err := parseBRC105RequestPayment(r)
		if err != nil {
			return "", ""
		}
		parsed := parseBRC105Transaction(payment.Transaction)
		if parsed == nil {
			return "", ""
		}
		tx = parsed.Tx
		fields = []string{payment.DerivationPrefix, payment.DerivationSuffix}
	case paymentMethodBRC121:
		if r.Header.Get(HeaderBSVPayment) != "" || r.Header.Get(HeaderX402Proof) != "" {
			return "", ""
		}
		payment, beef, err := parseBRC121Headers(r.Header, nil)
		if err != nil || payment.decodeBRC121BEEF(beef) != nil {
			return "", ""
		}
		tx = payment.tx
		fields = []string{payment.sender.ToDERHex(), payment.nonce, payment.time, strconv.FormatUint(uint64(payment.vout), 10)}
	default:
		return "", ""
	}
	txid = tx.TxID().String()
	return paidResultCredentialKey(method, txid, tx, fields), txid
}

func paidResultCredentialKey(method paymentMethod, txid string, tx *transaction.Transaction, fields []string) string {
	h := sha256.New()
	_, _ = h.Write([]byte{byte(method)})
	_, _ = io.WriteString(h, txid)
	for _, field := range fields {
		_, _ = h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(field))))
		_, _ = io.WriteString(h, field)
	}
	_, _ = h.Write(tx.Bytes())
	return hex.EncodeToString(h.Sum(nil))
}
