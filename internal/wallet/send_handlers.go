package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

var errWalletScan = publicerr.NewCoded("scan_failed", http.StatusInternalServerError, "wallet scan failed")

// handleSend builds and signs a payment transaction.
// POST /wallet/send
// Body: {"to": "<address>", "satoshis": <amount>, "description": "..."}
//
// Uses go-wallet-toolbox's CreateAction + SignAction to build, sign,
// and add the tx to the local mempool. The response includes BEEF
// (Binary Envelope Format) so the receiver can verify the payment
// offline using SPV against their own header chain.
func (nw *NodeWallet) handleSend(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var req struct {
		To          string `json:"to"`          // destination address
		Satoshis    uint64 `json:"satoshis"`    // amount
		Description string `json:"description"` // tx description
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	if req.To == "" || req.Satoshis == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to and satoshis required"})
		return
	}

	// Build P2PKH locking script for the destination address using go-sdk
	addr, err := addrcheck.ParseActiveP2PKHAddress(req.To)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid address: %v", err)})
		return
	}
	lockingScript, err := p2pkh.Lock(addr)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("build script: %v", err)})
		return
	}

	// /wallet/send waits for this transaction's broadcaster answer. The lower
	// level create/sign endpoints retain the caller's delayed-broadcast option.
	acceptDelayed := false
	createResult, err := nw.inner.CreateAction(r.Context(), sdk.CreateActionArgs{
		Description: req.Description,
		Outputs: []sdk.CreateActionOutput{
			{
				LockingScript:     []byte(*lockingScript),
				Satoshis:          req.Satoshis,
				OutputDescription: req.Description,
			},
		},
		Options: &sdk.CreateActionOptions{AcceptDelayedBroadcast: &acceptDelayed},
	}, "anvil")
	if err != nil {
		if outcome, ok := errorSendOutcome(err); ok {
			nw.writeSendOutcome(w, outcome, req.To, req.Satoshis)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("create action: %v", err)})
		return
	}

	// If the wallet returned a signable transaction, sign it
	if createResult.SignableTransaction != nil {
		signResult, err := nw.inner.SignAction(r.Context(), sdk.SignActionArgs{
			Reference: createResult.SignableTransaction.Reference,
			Options:   &sdk.SignActionOptions{AcceptDelayedBroadcast: &acceptDelayed},
		}, "anvil")
		if err != nil {
			if outcome, ok := errorSendOutcome(err); ok {
				nw.writeSendOutcome(w, outcome, req.To, req.Satoshis)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("sign action: %v", err)})
			return
		}
		nw.writeSendOutcome(w, signActionSendOutcome(signResult), req.To, req.Satoshis)
		return
	}

	nw.writeSendOutcome(w, createActionSendOutcome(createResult), req.To, req.Satoshis)
}

func (nw *NodeWallet) handleSignAction(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var args sdk.SignActionArgs
	if err := json.Unmarshal(body, &args); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}

	if args.Options != nil && nw.refuseHeldSendWith(r.Context(), w, args.Options.SendWith) {
		return
	}
	result, err := nw.inner.SignAction(r.Context(), args, "anvil")
	if err != nil {
		writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleScan triggers a UTXO scan: queries WhatsOnChain for UTXOs,
// fetches merkle proofs from ARC, builds BEEF, and internalizes each.
// POST /wallet/scan
// Optional body: {"address": "1..."} to scan a specific address
// (e.g. an invoice-derived address). If omitted, scans the identity address.
func (nw *NodeWallet) handleScan(w http.ResponseWriter, r *http.Request) {
	if nw.scanner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "scanner not available — ARC client required for merkle proofs",
		})
		return
	}

	// Check for optional address override
	var scanAddr string
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if len(body) > 0 {
		var req struct {
			Address string `json:"address"`
		}
		if err := json.Unmarshal(body, &req); err == nil && req.Address != "" {
			scanAddr = req.Address
		}
	}

	var result *ScanResult
	var err error
	if scanAddr != "" {
		result, err = nw.scanner.ScanAddress(r.Context(), scanAddr)
	} else {
		result, err = nw.scanner.Scan(r.Context())
	}
	if err != nil {
		writeJSON(w, errWalletScan.HTTPStatus(), map[string]string{
			"code":  errWalletScan.PublicCode(),
			"error": errWalletScan.PublicMessage(),
		})
		return
	}

	writeJSON(w, http.StatusOK, result)
}

func (nw *NodeWallet) handleInternalize(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var args sdk.InternalizeActionArgs
	if err := json.Unmarshal(body, &args); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}

	// SPV gate: validate BEEF before internalization.
	// Per architecture: "BEEF validated by our SPV layer first"
	if len(args.Tx) > 0 {
		result, valid, err := nw.validateInternalizeBEEF(context.Background(), args.Tx)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("SPV validation error: %v", err)})
			return
		}
		if !valid {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
				"error":      "BEEF failed SPV validation",
				"confidence": result.Confidence,
				"message":    result.Message,
			})
			return
		}
	}

	result, err := nw.internalizingWallet().InternalizeAction(context.Background(), args, "anvil")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // best-effort HTTP response
}
