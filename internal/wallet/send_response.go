package wallet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	toolboxerrors "github.com/bsv-blockchain/go-wallet-toolbox/pkg/errors"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type walletSendOutcome struct {
	txid   string
	status sdk.ActionResultStatus
	beef   []byte
}

func createActionSendOutcome(result *sdk.CreateActionResult) walletSendOutcome {
	return walletSendOutcome{
		txid: result.Txid.String(), status: sdkSendStatus(result.Txid, result.SendWithResults), beef: result.Tx,
	}
}

func signActionSendOutcome(result *sdk.SignActionResult) walletSendOutcome {
	return walletSendOutcome{
		txid: result.Txid.String(), status: sdkSendStatus(result.Txid, result.SendWithResults), beef: result.Tx,
	}
}

func sdkSendStatus(txid chainhash.Hash, results []sdk.SendWithResult) sdk.ActionResultStatus {
	unproven, sending := false, false
	for _, result := range results {
		if result.Txid != txid {
			continue
		}
		switch result.Status {
		case sdk.ActionResultStatusFailed:
			return sdk.ActionResultStatusFailed
		case sdk.ActionResultStatusSending:
			sending = true
		case sdk.ActionResultStatusUnproven:
			unproven = true
		}
	}
	if sending {
		return sdk.ActionResultStatusSending
	}
	if unproven {
		return sdk.ActionResultStatusUnproven
	}
	return sdk.ActionResultStatusSending
}

func errorSendOutcome(err error) (walletSendOutcome, bool) {
	var processErr *toolboxerrors.ProcessActionError
	if !errors.As(err, &processErr) || len(processErr.SendWithResults) == 0 {
		return walletSendOutcome{}, false
	}
	txid := processErr.SendWithResults[0].TxID.String()
	failed, sending, unproven := false, false, false
	for _, result := range processErr.SendWithResults {
		if result.TxID.String() != txid {
			return walletSendOutcome{}, false
		}
		switch result.Status {
		case wdk.SendWithResultStatusFailed:
			failed = true
		case wdk.SendWithResultStatusSending:
			sending = true
		case wdk.SendWithResultStatusUnproven:
			unproven = true
		}
	}
	status := sdk.ActionResultStatusSending
	if failed {
		status = sdk.ActionResultStatusFailed
	} else if sending {
		status = sdk.ActionResultStatusSending
	} else if unproven {
		status = sdk.ActionResultStatusUnproven
	}
	return walletSendOutcome{txid: txid, status: status}, true
}

func (nw *NodeWallet) writeSendOutcome(w http.ResponseWriter, outcome walletSendOutcome, to string, satoshis uint64) {
	response := map[string]any{
		"txid": outcome.txid, "satoshis": satoshis, "to": to,
	}
	switch outcome.status {
	case sdk.ActionResultStatusFailed:
		detail := "the broadcaster refused the transaction"
		if nw.services != nil {
			if recorded := nw.services.broadcasts.refusalDetail(outcome.txid); recorded != "" {
				detail = recorded
			}
		}
		response["status"] = "failed"
		response["error"] = fmt.Sprintf("transaction was conclusively refused; no funds were spent and its inputs were released: %s", boundedWalletAnswer(detail))
		writeJSON(w, http.StatusUnprocessableEntity, response)
	case sdk.ActionResultStatusSending:
		response["status"] = "sending"
		writeJSON(w, http.StatusOK, response)
	default:
		response["status"] = "accepted"
		if len(outcome.beef) > 0 {
			response["beef"] = hex.EncodeToString(outcome.beef)
		}
		writeJSON(w, http.StatusOK, response)
	}
}

func writeAdvertGuardError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, errAdvertPostHeld):
		writeJSON(w, http.StatusConflict, map[string]string{"error": advertPostHeldCode})
	case errors.Is(err, errAdvertOutputHeld):
		writeJSON(w, http.StatusConflict, map[string]string{"error": advertOutputHeldCode})
	default:
		return false
	}
	return true
}

func writeActionError(w http.ResponseWriter, err error) {
	if writeAdvertGuardError(w, err) {
		return
	}
	var processErr *toolboxerrors.ProcessActionError
	if errors.As(err, &processErr) && len(processErr.SendWithResults) > 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": err.Error(), "sendWithResults": processErr.SendWithResults,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}
