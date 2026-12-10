package main

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// gaspRootPrecheck is an optional admission capability. Its registry is kept
// deliberately narrow: these managers decide an output from that output alone;
// every other manager retains the existing complete-graph path.
type gaspRootPrecheck struct {
	manager engine.TopicManager
}

func newGASPRootPrecheck(eng *engine.Engine, topic string) *gaspRootPrecheck {
	if topic != "tm_ship" && topic != "tm_slap" {
		return nil
	}
	manager, ok := eng.GetTopicManager(topic)
	if !ok {
		return nil
	}
	return &gaspRootPrecheck{manager: manager}
}

// admits asks the registered manager, rather than reproducing its protocol
// rules, about a BEEF containing just the fetched root transaction. The nil
// previous-coin list is intentional: this capability is only registered for
// output-local managers.
func (p *gaspRootPrecheck) admits(ctx context.Context, node *transaction.Transaction, index uint32) (bool, error) {
	beef := transaction.NewBeef()
	_, err := beef.MergeTransaction(node)
	if err != nil {
		return false, err
	}
	txid := node.TxID()
	instructions, err := p.manager.IdentifyAdmissibleOutputs(ctx, beef, txid, nil)
	if err != nil {
		return false, err
	}
	for _, output := range instructions.OutputsToAdmit {
		if output == index {
			return true, nil
		}
	}
	return false, nil
}

func (p *gaspRootPrecheck) check(ctx context.Context, rawTx string, index uint32) (bool, error) {
	if p == nil {
		return true, nil
	}
	tx, err := transaction.NewTransactionFromHex(rawTx)
	if err != nil {
		return false, fmt.Errorf("parse root transaction: %w", err)
	}
	return p.admits(ctx, tx, index)
}

type gaspRootPrecheckKey struct{}

func withGASPRootPrecheck(ctx context.Context, precheck *gaspRootPrecheck) context.Context {
	return context.WithValue(ctx, gaspRootPrecheckKey{}, precheck)
}

func gaspRootPrecheckFrom(ctx context.Context) *gaspRootPrecheck {
	precheck, _ := ctx.Value(gaspRootPrecheckKey{}).(*gaspRootPrecheck)
	return precheck
}
