package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// walletOutputsDefaultLimit is how many outputs `outputs --list` prints.
const walletOutputsDefaultLimit = 100

// fetchSummary reads the node's count-only summary.
func (n *walletNode) fetchSummary() (*anvilwallet.WalletSummary, error) {
	data, err := n.callOK("GET", "/wallet/summary", nil, walletReadTimeout)
	if err != nil {
		return nil, err
	}
	var summary anvilwallet.WalletSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return nil, fmt.Errorf("the node's summary answer is not JSON")
	}
	return &summary, nil
}

// sortedCounts renders the nonzero counts of a status map, in name order.
func sortedCounts(counts map[string]int64) string {
	names := make([]string, 0, len(counts))
	for name, n := range counts {
		if n > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("%s %d", name, counts[name])
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// walletRepairText is the one-line state of the wallet reconciler.
func walletRepairText(s *anvilwallet.WalletSummary) string {
	rec := s.Reconcile
	switch {
	case !rec.Enabled:
		return "reconciler disabled"
	case s.RepairActive && rec.RecheckingAfterRestart:
		return fmt.Sprintf("re-checking after restart, %d failed transactions left in backfill", rec.BackfillBacklog)
	case s.RepairActive:
		return fmt.Sprintf("running, %d transactions left to examine (the first pass on a large wallet can take hours)", rec.Backlog)
	default:
		return "settled"
	}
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
	counts, err := node.fetchSummary()
	if err != nil {
		return err
	}
	summary := walletSummary{
		Address: address, SpendableSats: counts.Balances["default"],
		Balances: counts.Balances, Partial: counts.Partial, Transactions: counts.Transactions,
		RepairActive: counts.RepairActive, Reconcile: counts.Reconcile, Unfundable: counts.Unfundable,
	}
	summary.Bond.HeldSats = counts.Balances[anvilwallet.BondBasket]
	summary.Bond.RequiredSats, summary.Bond.PeersChecked, summary.Bond.PeersUnreached = peerBondRequirement(cfg)
	if bond, err := walletBondLookup(cfg, key.PubKey()); err != nil {
		summary.BondError = "lookup failed"
	} else {
		summary.BondSats = &bond
	}
	if *f.jsonOut {
		return printJSON(summary)
	}
	fmt.Printf("Funding address:   %s\n", summary.Address)
	if len(summary.Partial) > 0 {
		fmt.Printf("Partial balances:  %s hold more outputs than one summary reads; their sats are a lower bound\n", strings.Join(summary.Partial, ", "))
	}
	if summary.RepairActive {
		fmt.Printf("Spendable:         %d sats (change basket; not yet checked against the chain: wallet repair is running)\n", summary.SpendableSats)
	} else {
		fmt.Printf("Spendable:         %d sats (change basket)\n", summary.SpendableSats)
	}
	fmt.Printf("Unfundable:        %d sats in %d default-basket outputs (not selectable for funding)\n", summary.Unfundable.Satoshis, summary.Unfundable.Count)
	fmt.Printf("Transactions:      %s\n", sortedCounts(summary.Transactions))
	fmt.Printf("Wallet repair:     %s\n", walletRepairText(counts))
	if summary.BondSats != nil {
		fmt.Printf("Confirmed at identity address (the bond peers see): %d sats\n", *summary.BondSats)
	} else {
		fmt.Printf("Confirmed at identity address (the bond peers see): unavailable (%s)\n", summary.BondError)
	}
	fmt.Printf("Bond pot:          %d sats held; largest peer requirement: %d sats\n", summary.Bond.HeldSats, summary.Bond.RequiredSats)
	return nil
}

// walletOutputs is `anvil wallet outputs`. By default it prints the sats per
// basket from the count-only summary. With --list it prints one page of the
// full output listing (GET /wallet/outputs); the node answers the whole
// listing and the CLI shows the page asked for.
func walletOutputs(args []string) error {
	f := newWalletFlags("outputs")
	basket := f.fs.String("basket", "", "one basket")
	list := f.fs.Bool("list", false, "list the outputs themselves, one page at a time")
	limit := f.fs.Int("limit", walletOutputsDefaultLimit, "with --list: outputs per page")
	offset := f.fs.Int("offset", 0, "with --list: outputs to skip")
	positional, err := parseWalletArgs(f.fs, args)
	if err != nil {
		return err
	}
	if err := noPositional("anvil wallet outputs", positional); err != nil {
		return err
	}
	if *limit < 1 || *offset < 0 {
		return fmt.Errorf("--limit must be at least 1 and --offset at least 0")
	}
	_, node, err := loadWalletNode(*f.configPath)
	if err != nil {
		return err
	}
	if !*list {
		return walletBasketBalances(node, *basket, *f.jsonOut)
	}
	path := "/wallet/outputs"
	if *basket != "" {
		path += "?basket=" + url.QueryEscape(*basket)
	}
	data, err := node.callOK("GET", path, nil, walletReadTimeout)
	if err != nil {
		return err
	}
	var full map[string]json.RawMessage
	var answer walletOutputsAnswer
	if err := json.Unmarshal(data, &full); err != nil {
		return fmt.Errorf("the node's outputs answer is not JSON")
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return fmt.Errorf("the node's outputs answer is not JSON")
	}
	start := min(*offset, len(answer.Outputs))
	end := min(start+*limit, len(answer.Outputs))
	if *f.jsonOut {
		var page []json.RawMessage
		if raw, ok := full["outputs"]; ok {
			_ = json.Unmarshal(raw, &page)
		}
		if page != nil {
			paged, _ := json.Marshal(page[min(start, len(page)):min(end, len(page))])
			full["outputs"] = paged
		}
		out, _ := json.Marshal(full)
		return printRaw(out)
	}
	for _, o := range answer.Outputs[start:end] {
		fmt.Printf("%-70s %12d sats  spendable=%t\n", o.Outpoint, o.Satoshis, o.Spendable)
	}
	fmt.Printf("%d of %d outputs shown (offset %d)\n", end-start, answer.TotalOutputs, start)
	return nil
}

// walletBasketBalances prints the sats per basket, counts only.
func walletBasketBalances(node *walletNode, basket string, jsonOut bool) error {
	counts, err := node.fetchSummary()
	if err != nil {
		return err
	}
	balances := counts.Balances
	if basket != "" {
		sats, known := balances[basket]
		if !known {
			return fmt.Errorf("the summary does not cover basket %q: use --list to list its outputs", basket)
		}
		balances = map[string]uint64{basket: sats}
	}
	if jsonOut {
		return printJSON(map[string]any{"balances": balances, "partial": counts.Partial, "repair_active": counts.RepairActive})
	}
	names := make([]string, 0, len(balances))
	for name := range balances {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Printf("%-24s %d sats\n", name, balances[name])
	}
	for _, name := range counts.Partial {
		fmt.Printf("%s: a lower bound, the basket holds more outputs than one summary reads\n", name)
	}
	if counts.RepairActive {
		fmt.Println("not yet checked against the chain: wallet repair is running")
	}
	fmt.Println("outputs are not listed by default: add --list (--limit, --offset) to list them")
	return nil
}
