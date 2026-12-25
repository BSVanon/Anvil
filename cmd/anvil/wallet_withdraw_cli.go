package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func walletWithdraw(args []string) error {
	f := newWalletFlags("withdraw")
	address := f.fs.String("address", "", "operator destination on the node's network")
	publicKey := f.fs.String("public-key", "", "operator public key for a fresh derived destination")
	yes := f.fs.Bool("yes", false, "withdraw without asking")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if err := noPositional("anvil wallet withdraw", positional); err != nil {
		return err
	}
	if (*address == "") == (*publicKey == "") {
		return fmt.Errorf("provide exactly one of -address or -public-key")
	}
	if *address != "" {
		activateCLINetwork(*f.configPath)
		if err := checkWalletAddress(*address); err != nil {
			return err
		}
	}
	if *publicKey != "" {
		if _, err := ec.PublicKeyFromString(*publicKey); err != nil {
			return fmt.Errorf("public key is invalid")
		}
	}
	if !*yes {
		if !walletStdinIsTerminal() {
			return fmt.Errorf("no terminal to ask on, so nothing was withdrawn (pass --yes to withdraw without asking)")
		}
		destination := *address
		if destination == "" {
			destination = "a fresh address derived from " + *publicKey
		}
		if !confirmWalletSend(destination, 0, "Exactly one earnings output will be spent; its fee comes from that output and there is no change.") {
			return fmt.Errorf("withdrawal not confirmed; nothing was sent")
		}
	}
	_, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	data, err := node.callOK(http.MethodPost, "/admin/wallet/withdraw", map[string]string{
		"address": *address, "public_key": *publicKey,
	}, walletSendTimeout)
	if err != nil {
		var unknown *afterWriteError
		var routeErr *walletRouteError
		if errors.As(err, &unknown) || (errors.As(err, &routeErr) && routeErr.status >= http.StatusInternalServerError) {
			return fmt.Errorf("%w; outcome unknown: check anvil wallet outputs before withdrawing again", err)
		}
		return err
	}
	if *f.jsonOut {
		return printRaw(data)
	}
	var result struct {
		TxID                  string `json:"txid"`
		Satoshis              uint64 `json:"satoshis"`
		FeeSatoshis           uint64 `json:"fee_satoshis"`
		Destination           string `json:"destination"`
		DestinationDerivation *struct {
			Protocol          sdk.Protocol `json:"protocol"`
			KeyID             string       `json:"key_id"`
			SenderIdentityKey string       `json:"sender_identity_key"`
		} `json:"destination_derivation"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("the node's withdrawal answer is not JSON; outcome unknown")
	}
	fmt.Printf("Withdrew %d sats to %s (fee %d sats), txid %s\n", result.Satoshis, result.Destination, result.FeeSatoshis, result.TxID)
	if result.DestinationDerivation != nil {
		fmt.Printf("Recipient derivation: protocol %d %q, key ID %q, sender identity %s\n",
			result.DestinationDerivation.Protocol.SecurityLevel,
			result.DestinationDerivation.Protocol.Protocol,
			result.DestinationDerivation.KeyID,
			result.DestinationDerivation.SenderIdentityKey)
	}
	return nil
}
