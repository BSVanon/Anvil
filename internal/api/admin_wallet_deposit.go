package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	adminWalletDepositPath = "/admin/wallet/deposit"
	maxWalletDepositTx     = maxBRC105MultipartPaymentBytes

	// MaxWalletDepositBody allows four characters per byte (255,) plus
	// room for the BRC-100 remittances and JSON formatting.
	MaxWalletDepositBody = 4*maxWalletDepositTx + (4 << 20)
)

// WalletDepositor is the operator wallet's BRC-100 payment receiver.
type WalletDepositor interface {
	Deposit(context.Context, sdk.InternalizeActionArgs, anvilwallet.DepositBroadcaster) (*anvilwallet.DepositResult, error)
}

func (s *Server) handleAdminWalletDeposit(w http.ResponseWriter, r *http.Request) {
	if s.walletDepositor == nil {
		writeError(w, http.StatusServiceUnavailable, "wallet unavailable")
		return
	}
	args, err := readWalletDeposit(w, r)
	if err != nil {
		writeWalletDepositError(w, err)
		return
	}
	var walk anvilwallet.DepositBroadcaster
	if s.broadcaster != nil {
		walk = s.broadcaster
	}
	result, err := s.walletDepositor.Deposit(r.Context(), args, walk)
	if err != nil {
		writeWalletDepositError(w, err)
		return
	}
	if store := s.storageStore(); store != nil {
		store.WakeAdvertRetry()
	}
	writeJSON(w, http.StatusOK, result)
}

// BRC-100 tx is a JSON byte array. The SDK's byte slice decoder also
// accepts base64 strings and null elements, so check the wire form here.
func readWalletDeposit(w http.ResponseWriter, r *http.Request) (sdk.InternalizeActionArgs, error) {
	var args sdk.InternalizeActionArgs
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWalletDepositBody))
	if err != nil {
		return args, depositBodyError(err)
	}
	type internalizeArgs sdk.InternalizeActionArgs
	request := struct {
		*internalizeArgs
		Tx      json.RawMessage   `json:"tx"`
		Outputs []json.RawMessage `json:"outputs"`
	}{internalizeArgs: (*internalizeArgs)(&args)}
	if err := json.Unmarshal(data, &request); err != nil {
		return args, anvilwallet.DepositInvalid
	}
	tx := request.Tx
	if len(tx) == 0 || tx[0] != '[' || bytes.Contains(tx, []byte("null")) {
		return args, anvilwallet.DepositInvalid
	}
	if err := json.Unmarshal(tx, &args.Tx); err != nil || len(args.Tx) == 0 {
		return args, anvilwallet.DepositInvalid
	}
	if len(args.Tx) > maxWalletDepositTx {
		return args, anvilwallet.DepositTooLarge
	}
	args.Outputs = make([]sdk.InternalizeOutput, len(request.Outputs))
	for i, raw := range request.Outputs {
		if err := readDepositOutput(raw, &args.Outputs[i]); err != nil {
			return args, err
		}
	}
	return args, nil
}

func readDepositOutput(raw json.RawMessage, output *sdk.InternalizeOutput) error {
	var wire struct {
		OutputIndex       *uint32                 `json:"outputIndex"`
		Protocol          sdk.InternalizeProtocol `json:"protocol"`
		PaymentRemittance *struct {
			Prefix string `json:"derivationPrefix"`
			Suffix string `json:"derivationSuffix"`
		} `json:"paymentRemittance"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.OutputIndex == nil {
		return anvilwallet.DepositInvalid
	}
	if wire.Protocol == sdk.InternalizeProtocolWalletPayment {
		// BRC-29 (payments/0029.md) uses the remittance text in the key ID.
		// Allow only strings whose spelling survives SDK byte conversion.
		payment := wire.PaymentRemittance
		if payment == nil || !canonicalDepositBase64(payment.Prefix) || !canonicalDepositBase64(payment.Suffix) {
			return anvilwallet.DepositInvalid
		}
	}
	if err := json.Unmarshal(raw, output); err != nil {
		return anvilwallet.DepositInvalid
	}
	return nil
}

func canonicalDepositBase64(value string) bool {
	decoded, err := base64.StdEncoding.DecodeString(value)
	return err == nil && len(decoded) != 0 && base64.StdEncoding.EncodeToString(decoded) == value
}

func depositBodyError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return anvilwallet.DepositTooLarge
	}
	return anvilwallet.DepositInvalid
}

func writeWalletDepositError(w http.ResponseWriter, err error) {
	status, code := http.StatusServiceUnavailable, anvilwallet.DepositUnavailable
	switch failure, _ := err.(anvilwallet.DepositError); failure {
	case anvilwallet.DepositInvalid, anvilwallet.DepositNotPayment:
		status, code = http.StatusBadRequest, failure
	case anvilwallet.DepositTooLarge:
		status, code = http.StatusRequestEntityTooLarge, anvilwallet.DepositTooLarge
	case anvilwallet.DepositNotToNode, anvilwallet.DepositSPVInvalid, anvilwallet.DepositRejected:
		status, code = http.StatusUnprocessableEntity, failure
	case anvilwallet.DepositConflict:
		status, code = http.StatusConflict, anvilwallet.DepositConflict
	}
	writeError(w, status, string(code))
}

// Signed request bodies may be rejected by the existing BRC-31 size guard
// before reaching an admin handler. Preserve the deposit codes there too.
func (s *Server) writeBRC31RouteBodyError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Method != http.MethodPost || r.URL.Path != adminWalletDepositPath {
		s.writeBRC31BodyError(w, err)
		return
	}
	if errors.Is(err, routeguard.ErrBusy) || errors.Is(err, routeguard.ErrReadTimeout) {
		if errors.Is(err, routeguard.ErrBusy) {
			routeguard.SetRetryAfter(w)
		}
		writeWalletDepositError(w, anvilwallet.DepositUnavailable)
		return
	}
	writeWalletDepositError(w, depositBodyError(err))
}
