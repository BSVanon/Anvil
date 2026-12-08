package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// walletBalanceBasket is the toolbox's wallet-balance special operation on
// the existing outputs route: the answer's totalOutputs is the exact sum, in
// sats, of the spendable outputs in the change basket. App baskets are not
// counted.
const walletBalanceBasket = "893b7646de0e1c9f741bd6e9169b76a8847ae34adef7bef1e6a285371206d2e8"

// walletStdin is where the send confirmation is read from; tests replace it.
var walletStdin io.Reader = os.Stdin

// walletStdinIsTerminal reports whether a person can answer the prompt.
// Tests replace it.
var walletStdinIsTerminal = func() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// walletBondLookup returns the confirmed sats at the identity address, the
// figure a peer's bond check sees. It uses netguard's Trusted client.
// Tests replace it.
var walletBondLookup = func(cfg *config.Config, pub *ec.PublicKey) (int, error) {
	client := netguard.TrustedClient(netguard.Options{Timeout: cfg.Mesh.BondRequestTimeoutDuration()})
	return configuredBondChecker(cfg.Mesh).WithClient(client).ConfirmedBalance(pub)
}

func printWalletUsage() {
	fmt.Fprintln(os.Stderr, `usage: anvil wallet [command] [args]

commands:
  (none)                      funding address, spendable balance (change basket), confirmed sats at the identity address
  scan [-address ADDR]        import confirmed funds sent to the funding address (POST /wallet/scan)
  outputs [-basket NAME]      list the wallet's outputs (GET /wallet/outputs)
  send <address> <sats>       send sats from the node wallet (POST /wallet/send); asks first, --yes skips
  withdraw -address ADDR      withdraw one isolated earnings output (POST /admin/wallet/withdraw)
  withdraw -public-key HEX    derive a fresh destination for one earnings output

an action an app creates through POST /wallet/create-action with signAndProcess false must be
signed (POST /wallet/sign-action) within 24 hours and before the node restarts; at a restart an
unsigned action is aborted and the outputs it reserved are spendable again.

every command accepts -config <path> (default: the same as "anvil info") and -json`)
}

// walletValueFlags are the flags that take a value, so splitWalletArgs does
// not mistake their value for the subcommand.
var walletValueFlags = map[string]bool{"config": true, "address": true, "basket": true, "public-key": true}

// splitWalletArgs finds the subcommand anywhere among the arguments, so
// `anvil wallet -config X scan` works, and returns the arguments without it.
// Everything after a "--" is left alone.
func splitWalletArgs(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			name := strings.TrimLeft(arg, "-")
			if !strings.Contains(name, "=") && walletValueFlags[name] {
				i++
			}
			continue
		}
		rest := append(append([]string{}, args[:i]...), args[i+1:]...)
		return arg, rest
	}
	return "", args
}

// cmdWallet is `anvil wallet`: the operator surface over the node's
// /wallet routes. It adds no money logic of its own; each command calls the
// running node and prints what the route answered.
func cmdWallet(args []string) {
	sub, rest := splitWalletArgs(args)
	var err error
	switch sub {
	case "":
		err = walletShow(rest)
	case "scan":
		err = walletScan(rest)
	case "outputs":
		err = walletOutputs(rest)
	case "send":
		err = walletSend(rest)
	case "withdraw":
		err = walletWithdraw(rest)
	default:
		printWalletUsage()
		commandExit(1)
		return
	}
	if errors.Is(err, flag.ErrHelp) {
		printWalletUsage()
		return
	}
	if err != nil {
		fatal(err.Error())
	}
}

type walletFlags struct {
	configPath *string
	jsonOut    *bool
	fs         *flag.FlagSet
}

func newWalletFlags(name string) walletFlags {
	fs := flag.NewFlagSet("wallet "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return walletFlags{
		configPath: fs.String("config", defaultConfigPath(), "path to config file"),
		jsonOut:    fs.Bool("json", false, "output as JSON"),
		fs:         fs,
	}
}

// parseWalletArgs parses flags that may come before or after the positional
// arguments, so `send ADDR 1000 --yes` works as well as `send --yes ADDR 1000`.
// A "--" ends flag parsing; what follows is positional.
func parseWalletArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var tail []string
	for i, arg := range args {
		if arg == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return append(positional, tail...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// noPositional refuses an unexpected positional argument instead of dropping it.
func noPositional(command string, positional []string) error {
	if len(positional) > 0 {
		return fmt.Errorf("unexpected argument %q: %s takes no arguments", positional[0], command)
	}
	return nil
}

// loadWalletNode loads the config (and its env file) and builds the node client.
func loadWalletNode(configPath string) (*config.Config, *walletNode, error) {
	loadEnvFile(configPath)
	cfg, err := loadConfigCLI(configPath)
	if err != nil {
		return nil, nil, fmt.Errorf("config: %w", err)
	}
	node, err := newWalletNode(cfg)
	if err != nil {
		return nil, nil, err
	}
	return cfg, node, nil
}

type walletOutputsAnswer struct {
	TotalOutputs int `json:"totalOutputs"`
	Outputs      []struct {
		Satoshis  uint64 `json:"satoshis"`
		Spendable bool   `json:"spendable"`
		Outpoint  string `json:"outpoint"`
	} `json:"outputs"`
}

// walletSummary is the output of bare `anvil wallet`.
type walletSummary struct {
	Address          string      `json:"address"`
	SpendableSats    uint64      `json:"spendable_sats"`
	SpendableOutputs int         `json:"spendable_outputs"`
	ListedOutputs    int         `json:"listed_outputs"`
	TotalOutputs     int         `json:"total_outputs"`
	BondSats         *int        `json:"bond_sats"`
	BondError        string      `json:"bond_error,omitempty"`
	Bond             bondDisplay `json:"bond"`
}

// identityAddress derives the funding address, which is the identity address.
func identityAddress(cfg *config.Config) (*ec.PrivateKey, string, error) {
	if cfg.Identity.WIF == "" {
		return nil, "", fmt.Errorf("no identity: ANVIL_IDENTITY_WIF not configured")
	}
	key, err := ec.PrivateKeyFromWif(cfg.Identity.WIF)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WIF")
	}
	addr, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		return nil, "", fmt.Errorf("address derivation failed: %w", err)
	}
	return key, addr.AddressString, nil
}

func walletShow(args []string) error {
	f := newWalletFlags("")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if err := noPositional("anvil wallet", positional); err != nil {
		return err
	}
	cfg, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	key, address, err := identityAddress(cfg)
	if err != nil {
		return err
	}
	balance, err := node.callOK("GET", "/wallet/outputs?basket="+walletBalanceBasket, nil, walletReadTimeout)
	if err != nil {
		return err
	}
	var balanceAnswer walletOutputsAnswer
	if err := json.Unmarshal(balance, &balanceAnswer); err != nil {
		return fmt.Errorf("the node's balance answer is not JSON")
	}
	bondListing, err := node.callOK("GET", "/wallet/outputs?basket=bond", nil, walletReadTimeout)
	if err != nil {
		return err
	}
	var bondAnswer walletOutputsAnswer
	if err := json.Unmarshal(bondListing, &bondAnswer); err != nil {
		return fmt.Errorf("the node's bond answer is not JSON")
	}
	listing, err := node.callOK("GET", "/wallet/outputs", nil, walletReadTimeout)
	if err != nil {
		return err
	}
	var answer walletOutputsAnswer
	if err := json.Unmarshal(listing, &answer); err != nil {
		return fmt.Errorf("the node's outputs answer is not JSON")
	}
	summary := walletSummary{
		Address: address, SpendableSats: uint64(balanceAnswer.TotalOutputs),
		ListedOutputs: len(answer.Outputs), TotalOutputs: answer.TotalOutputs,
	}
	summary.Bond.HeldSats = basketSatoshis(bondAnswer)
	summary.Bond.RequiredSats, summary.Bond.PeersChecked, summary.Bond.PeersUnreached = peerBondRequirement(cfg)
	for _, o := range answer.Outputs {
		if o.Spendable {
			summary.SpendableOutputs++
		}
	}
	if bond, err := walletBondLookup(cfg, key.PubKey()); err != nil {
		summary.BondError = "lookup failed"
	} else {
		summary.BondSats = &bond
	}
	if *f.jsonOut {
		return printJSON(summary)
	}
	fmt.Printf("Funding address:   %s\n", summary.Address)
	fmt.Printf("Spendable:         %d sats (change basket)\n", summary.SpendableSats)
	fmt.Printf("Outputs:           %d spendable of %d listed by the node\n", summary.SpendableOutputs, summary.ListedOutputs)
	if summary.BondSats != nil {
		fmt.Printf("Confirmed at identity address (the bond peers see): %d sats\n", *summary.BondSats)
	} else {
		fmt.Printf("Confirmed at identity address (the bond peers see): unavailable (%s)\n", summary.BondError)
	}
	fmt.Printf("Bond pot:          %d sats held; largest peer requirement: %d sats\n", summary.Bond.HeldSats, summary.Bond.RequiredSats)
	return nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// printRaw prints a route's JSON body re-indented, so --json output matches
// the route's own answer.
func printRaw(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("the node's answer is not JSON")
	}
	return printJSON(v)
}
