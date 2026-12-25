package wallet

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/chainnet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const recipientInvoiceDerivation = 1

var invoiceProtocol = sdk.Protocol{SecurityLevel: sdk.SecurityLevelEveryApp, Protocol: "invoice payment"}

// handleInvoice derives a BRC-42 payment address for a counterparty.
// POST /wallet/invoice
// Body: {"counterparty": "<pubkey_hex>", "description": "..."}
//
// If counterparty is provided, it must be a compressed pubkey hex (33 bytes).
// If omitted, the derivation uses CounterpartyTypeAnyone (BRC-23 convention:
// pubkey = 1*G, the generator point), producing a non-counterparty-specific key.
//
// Returns the invoice ID, derived P2PKH address, and derivation context so
// the payer can construct a BEEF payment to that address.
func (nw *NodeWallet) handleInvoice(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var req struct {
		Counterparty string `json:"counterparty"` // hex pubkey of the payer (optional)
		Description  string `json:"description"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}

	// Build counterparty: if a pubkey is provided, use it; otherwise use "anyone"
	counterparty := sdk.Counterparty{Type: sdk.CounterpartyTypeAnyone}
	if req.Counterparty != "" {
		cpBytes, err := hex.DecodeString(req.Counterparty)
		if err != nil || len(cpBytes) != 33 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "counterparty must be 33-byte compressed pubkey hex"})
			return
		}
		cpKey, err := ec.PublicKeyFromBytes(cpBytes)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid counterparty pubkey: %v", err)})
			return
		}
		counterparty = sdk.Counterparty{
			Type:         sdk.CounterpartyTypeOther,
			Counterparty: cpKey,
		}
	}

	// Allocate an invoice ID and a per-invoice KeyID so each invoice
	// derives a unique address even for the same counterparty.
	nw.invoiceMu.Lock()
	nw.nextID++
	invoiceID := strconv.Itoa(nw.nextID)
	nw.invoiceMu.Unlock()

	// BRC-42, Steps for the Recipient: the child key belongs to the node.
	forSelf := true
	keyResult, err := nw.inner.GetPublicKey(r.Context(), sdk.GetPublicKeyArgs{
		ForSelf: &forSelf,
		EncryptionArgs: sdk.EncryptionArgs{
			ProtocolID:   invoiceProtocol,
			KeyID:        invoiceID,
			Counterparty: counterparty,
		},
	}, "anvil")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("derive key: %v", err)})
		return
	}

	// Generate P2PKH address from the derived public key
	addr, err := script.NewAddressFromPublicKey(keyResult.PublicKey, chainnet.Active().MainnetAddresses())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("generate address: %v", err)})
		return
	}

	// Persist the invoice to LevelDB so GET /wallet/invoice/:id survives restarts
	inv := &Invoice{
		DerivationVersion: recipientInvoiceDerivation,
		ID:                invoiceID,
		Address:           addr.AddressString,
		PublicKey:         hex.EncodeToString(keyResult.PublicKey.Compressed()),
		Description:       req.Description,
		Counterparty:      req.Counterparty,
		Protocol:          invoiceProtocol.Protocol,
		KeyID:             invoiceID,
	}
	if err := nw.saveInvoice(inv); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("persist invoice: %v", err)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id":          invoiceID,
		"address":     inv.Address,
		"public_key":  inv.PublicKey,
		"description": inv.Description,
	})
}

// handleGetInvoice checks whether an invoice has been paid.
// GET /wallet/invoice/:id
//
// Queries the wallet's ListOutputs to find outputs matching the invoice's
// derived address. If a matching output exists, the invoice is considered paid.
func (nw *NodeWallet) handleGetInvoice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}

	inv, err := nw.loadInvoice(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "invoice not found"})
		return
	}

	resp := map[string]interface{}{
		"id":          inv.ID,
		"address":     inv.Address,
		"description": inv.Description,
		"paid":        false,
	}

	basket := EarningsBasket
	legacy := inv.DerivationVersion != recipientInvoiceDerivation
	if legacy {
		basket = "default"
		resp["legacy"] = true
		resp["warning"] = "Funds at this legacy address are unsafe and must be moved. Do not send new payments to it."
	}
	lock, _ := invoiceLock(inv.Address)
	includeCustom := true
	err = EachOutput(r.Context(), nw.inner, sdk.ListOutputsArgs{
		Basket: basket, Include: sdk.OutputIncludeLockingScripts, IncludeCustomInstructions: &includeCustom,
	}, "anvil", func(out sdk.Output) bool {
		if (lock != nil && bytes.Equal(out.LockingScript, *lock)) || (legacy && out.CustomInstructions == inv.Address) {
			resp["paid"] = true
			resp["txid"] = out.Outpoint.Txid.String()
			resp["amount"] = out.Satoshis
			return false
		}
		return true
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("list outputs: %v", err)})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func invoiceLock(address string) (*script.Script, error) {
	addr, err := addrcheck.ParseActiveP2PKHAddress(address)
	if err != nil {
		return nil, err
	}
	return p2pkh.Lock(addr)
}
