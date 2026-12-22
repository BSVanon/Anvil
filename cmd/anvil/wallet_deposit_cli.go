package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/BSVanon/Anvil/internal/api"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

func walletDeposit(args []string) error {
	f := newWalletFlags("deposit")
	path := f.fs.String("file", "", "BRC-100 internalizeAction JSON file")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if err := noPositional("anvil wallet deposit", positional); err != nil {
		return err
	}
	if *path == "" {
		return fmt.Errorf("provide -file with BRC-100 internalizeAction JSON")
	}
	file, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, api.MaxWalletDepositBody+1))
	if err != nil {
		return err
	}
	if len(payload) > api.MaxWalletDepositBody {
		return anvilwallet.DepositTooLarge
	}
	if !json.Valid(payload) {
		return anvilwallet.DepositInvalid
	}
	_, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	status, data, err := node.call(http.MethodPost, "/admin/wallet/deposit", json.RawMessage(payload), walletSendTimeout)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("wallet deposit is unavailable on this node (404). It requires Anvil v3.10.2 or later")
	}
	if status != http.StatusOK {
		return node.routeError(status, data)
	}
	if *f.jsonOut {
		return printRaw(data)
	}
	var result anvilwallet.DepositResult
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("the node's deposit answer is invalid JSON")
	}
	fmt.Printf("Deposited %d sats (txid %s). Default balance is %d sats.\n", result.Satoshis, result.TxID, result.DefaultBalance)
	return nil
}
