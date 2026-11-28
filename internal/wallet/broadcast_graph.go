package wallet

import (
	"context"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type walletBroadcastNode struct {
	txid    string
	tx      *transaction.Transaction
	parents []string
}

func walletBroadcastOrder(beef *transaction.Beef, txids []string) []*walletBroadcastNode {
	nodes := make([]*walletBroadcastNode, 0, len(txids))
	byID := make(map[string]*walletBroadcastNode, len(txids))
	for _, txid := range txids {
		if _, duplicate := byID[txid]; duplicate {
			continue
		}
		node := &walletBroadcastNode{txid: txid, tx: beef.FindTransaction(txid)}
		byID[txid] = node
		nodes = append(nodes, node)
	}
	for _, node := range nodes {
		if node.tx == nil {
			continue
		}
		seen := make(map[string]struct{})
		for _, input := range node.tx.Inputs {
			if input.SourceTXID == nil {
				continue
			}
			parent := input.SourceTXID.String()
			if parentNode := byID[parent]; parentNode != nil && parent != node.txid {
				if _, duplicate := seen[parent]; !duplicate {
					node.parents = append(node.parents, parent)
					seen[parent] = struct{}{}
				}
			}
		}
	}

	ordered := make([]*walletBroadcastNode, 0, len(nodes))
	placed := make(map[string]bool, len(nodes))
	for len(ordered) < len(nodes) {
		var next *walletBroadcastNode
		for _, node := range nodes {
			if placed[node.txid] {
				continue
			}
			ready := true
			for _, parent := range node.parents {
				if !placed[parent] {
					ready = false
					break
				}
			}
			if ready {
				next = node
				break
			}
		}
		if next == nil {
			// A transaction dependency cycle is malformed. Keep caller order;
			// PostFromBEEF will make every unresolved branch ambiguous.
			for _, node := range nodes {
				if !placed[node.txid] {
					next = node
					break
				}
			}
		}
		placed[next.txid] = true
		ordered = append(ordered, next)
	}
	return ordered
}

func (s *AnvilServices) postWalletNode(
	ctx context.Context,
	node *walletBroadcastNode,
	results map[string]wdk.PostedTxID,
) wdk.PostedTxID {
	for _, parent := range node.parents {
		parentResult, resolved := results[parent]
		if !resolved {
			return s.ambiguousResult(ctx, node.txid, fmt.Sprintf("requested ancestor %s is unresolved", parent))
		}
		if parentResult.Result == wdk.PostedTxIDResultSuccess {
			continue
		}
		if parentResult.Error == nil {
			detail := boundedWalletAnswer(fmt.Sprintf("requested ancestor %s was refused: %s", parent, parentResult.Data))
			return wdk.PostedTxID{
				Result: wdk.PostedTxIDResultError,
				TxID:   node.txid,
				Data:   detail,
				Notes: wdk.HistoryNotes{&wdk.HistoryNote{
					When: time.Now(), What: "walletAncestorRefused",
					Attributes: map[string]any{"message": detail},
				}},
			}
		}
		return s.ambiguousResult(ctx, node.txid, fmt.Sprintf("requested ancestor %s is still sending: %s", parent, parentResult.Data))
	}

	if node.tx == nil {
		return s.ambiguousResult(ctx, node.txid, fmt.Sprintf("tx %s not found in BEEF", node.txid))
	}
	result := s.broadcasts.do(node.txid, func() wdk.PostedTxID {
		return s.runWalletPost(ctx, node.txid, func() wdk.PostedTxID {
			return s.postWalletTransaction(ctx, node.txid, node.tx)
		})
	})
	if result.Result == wdk.PostedTxIDResultSuccess && s.broadcaster != nil &&
		s.broadcaster.Mempool() != nil && !s.broadcaster.Mempool().Has(node.txid) {
		// Sticky acceptance skips the network walk, but local admission and
		// mesh announcement still occur once the toolbox supplies the BEEF.
		// A panic there is logged; the recorded acceptance still stands.
		_ = s.runWalletPost(ctx, node.txid, func() wdk.PostedTxID {
			_, _ = s.broadcaster.BroadcastRaw(node.tx.Bytes())
			return result
		})
	}
	return result
}
