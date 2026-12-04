package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	bsvbase58 "github.com/bsv-blockchain/go-sdk/compat/base58"
)

// walletSendDescription is the fixed description a CLI send carries. The
// wallet requires 5 to 2000 bytes for it.
const walletSendDescription = "anvil wallet send"

// checkWalletAddress accepts a mainnet P2PKH address only. The route itself
// still accepts a testnet address; that is fenced, so the CLI refuses it.
func checkWalletAddress(address string) error {
	payload, err := bsvbase58.Decode(address)
	if err != nil || len(payload) != 25 || payload[0] != 0x00 {
		return fmt.Errorf("%q is mistyped or not a mainnet address", address)
	}
	first := sha256.Sum256(payload[:21])
	checksum := sha256.Sum256(first[:])
	if !bytes.Equal(checksum[:4], payload[21:]) {
		return fmt.Errorf("%q is mistyped or not a mainnet address", address)
	}
	return nil
}

func walletScan(args []string) error {
	f := newWalletFlags("scan")
	address := f.fs.String("address", "", "scan this address instead of the funding address")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if err := noPositional("anvil wallet scan", positional); err != nil {
		return err
	}
	if *address != "" {
		if err := checkWalletAddress(*address); err != nil {
			return err
		}
	}
	_, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	var payload any
	if *address != "" {
		payload = map[string]string{"address": *address}
	}
	data, err := node.callOK("POST", "/wallet/scan", payload, walletScanTimeout)
	if err != nil {
		return err
	}
	var result struct {
		Address       string `json:"address"`
		UTXOsFound    int    `json:"utxos_found"`
		Internalized  int    `json:"internalized"`
		AlreadyKnown  int    `json:"already_known"`
		Errors        int    `json:"errors"`
		TotalSatoshis uint64 `json:"total_satoshis"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("the node's scan answer is not JSON")
	}
	if *f.jsonOut {
		if err := printRaw(data); err != nil {
			return err
		}
	} else {
		fmt.Printf("Scanned %s: %d found, %d imported, %d already known, %d errors, %d sats\n",
			result.Address, result.UTXOsFound, result.Internalized, result.AlreadyKnown, result.Errors, result.TotalSatoshis)
	}
	if result.Errors > 0 {
		return fmt.Errorf("the scan finished with %d errors; run it again", result.Errors)
	}
	return nil
}

func walletOutputs(args []string) error {
	f := newWalletFlags("outputs")
	basket := f.fs.String("basket", "", "list one basket")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if err := noPositional("anvil wallet outputs", positional); err != nil {
		return err
	}
	_, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	path := "/wallet/outputs"
	if *basket != "" {
		path += "?basket=" + url.QueryEscape(*basket)
	}
	data, err := node.callOK("GET", path, nil, walletReadTimeout)
	if err != nil {
		return err
	}
	if *f.jsonOut {
		return printRaw(data)
	}
	var answer walletOutputsAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		return fmt.Errorf("the node's outputs answer is not JSON")
	}
	for _, o := range answer.Outputs {
		fmt.Printf("%-70s %12d sats  spendable=%t\n", o.Outpoint, o.Satoshis, o.Spendable)
	}
	fmt.Printf("%d of %d outputs listed\n", len(answer.Outputs), answer.TotalOutputs)
	return nil
}

// confirmWalletSend asks the operator to approve a send. Anything but an
// explicit yes, including a closed stdin, is a refusal. The prompt shows
// the confirmed bond figure, since a send draws from the whole wallet and
// can spend the outputs that make up the bond.
func confirmWalletSend(address string, sats uint64, bondLine string) bool {
	fmt.Fprintf(os.Stderr, "Send %d sats from the node wallet to %s.\n", sats, address)
	fmt.Fprintf(os.Stderr, "%s\nThis send can spend the outputs that make up the bond, and it cannot be undone.\n", bondLine)
	fmt.Fprint(os.Stderr, "Type yes to continue: ")
	line, _ := bufio.NewReader(walletStdin).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "yes" || answer == "y"
}

func walletSend(args []string) error {
	f := newWalletFlags("send")
	yes := f.fs.Bool("yes", false, "send without asking")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 2 {
		return fmt.Errorf("usage: anvil wallet send <address> <sats> [--yes]")
	}
	address := positional[0]
	sats, err := strconv.ParseUint(positional[1], 10, 64)
	if err != nil || sats == 0 {
		return fmt.Errorf("sats must be a positive whole number")
	}
	if err := checkWalletAddress(address); err != nil {
		return err
	}
	cfg, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	if !*yes {
		if !walletStdinIsTerminal() {
			return fmt.Errorf("no terminal to ask on, so nothing was sent (pass --yes to send without asking)")
		}
		bondLine := "Confirmed at the identity address (the bond peers see): unavailable"
		if key, _, err := identityAddress(cfg); err == nil {
			if bond, err := walletBondLookup(cfg, key.PubKey()); err == nil {
				bondLine = fmt.Sprintf("Confirmed at the identity address (the bond peers see): %d sats", bond)
			}
		}
		if !confirmWalletSend(address, sats, bondLine) {
			return fmt.Errorf("send not confirmed; nothing was sent (pass --yes to skip the prompt)")
		}
	}
	data, err := node.callOK("POST", "/wallet/send", map[string]any{
		"to": address, "satoshis": sats, "description": walletSendDescription,
	}, walletSendTimeout)
	if err != nil {
		var unknown *afterWriteError
		if errors.As(err, &unknown) {
			return fmt.Errorf("%w; outcome unknown: check anvil wallet outputs before sending again", err)
		}
		var routeErr *walletRouteError
		if errors.As(err, &routeErr) && routeErr.status >= http.StatusInternalServerError {
			return fmt.Errorf("%w; outcome unknown: check anvil wallet outputs before sending again", err)
		}
		return err
	}
	if *f.jsonOut {
		return printRaw(data)
	}
	var result struct {
		TxID   string `json:"txid"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("the node's send answer is not JSON; outcome unknown: check anvil wallet outputs before sending again")
	}
	fmt.Printf("Send %s: %d sats to %s, txid %s\n", result.Status, sats, address, result.TxID)
	if result.Status == "sending" {
		fmt.Println("The node has queued this send and retries it every 5 minutes; check anvil wallet outputs.")
	}
	return nil
}
