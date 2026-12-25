package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (s *Scanner) fetchUTXOs(address string) ([]wocUTXO, error) {
	url := chainnet.Active().WhatsOnChainURL + "/address/" + address + "/unspent/all"
	resp, err := s.httpClient.Get(url)
	if err != nil {
		// A *url.Error carries the request URL, which holds the address.
		var urlErr *neturl.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("HTTP request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("WoC returned %d: %s", resp.StatusCode, string(body))
	}
	var wrapped wocUnspentResponse
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("parse UTXOs: %w", err)
	}
	if wrapped.Error != "" {
		return nil, fmt.Errorf("WoC error: %s", wrapped.Error)
	}
	return wrapped.Result, nil
}

func (s *Scanner) fetchRawTx(txid string) (string, error) {
	url := chainnet.Active().WhatsOnChainURL + "/tx/" + txid + "/hex"
	resp, err := s.httpClient.Get(url)
	if err != nil {
		return "", fmt.Errorf("HTTP request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("WoC returned %d: %s", resp.StatusCode, string(body))
	}
	return string(body), nil
}

func (s *Scanner) fetchMerkleProof(ctx context.Context, txid string, blockHeight uint32) (string, error) {
	if s.arcClient != nil {
		arcResp, err := s.arcClient.QueryStatusContext(ctx, txid)
		if err == nil && arcResp.MerklePath != "" {
			return arcResp.MerklePath, nil
		}
	}
	return s.fetchMerkleProofFromWoC(txid, blockHeight)
}

type tscProof struct {
	Index  uint64   `json:"index"`
	TxOrID string   `json:"txOrId"`
	Target string   `json:"target"`
	Nodes  []string `json:"nodes"`
}

func (s *Scanner) fetchMerkleProofFromWoC(txid string, blockHeight uint32) (string, error) {
	url := chainnet.Active().WhatsOnChainURL + "/tx/" + txid + "/proof/tsc"
	resp, err := s.httpClient.Get(url)
	if err != nil {
		return "", fmt.Errorf("WoC TSC request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read WoC TSC response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("WoC TSC returned %d: %s", resp.StatusCode, string(body))
	}
	var proofs []tscProof
	if err := json.Unmarshal(body, &proofs); err != nil {
		return "", fmt.Errorf("parse TSC proof: %w", err)
	}
	if len(proofs) == 0 {
		return "", fmt.Errorf("no TSC proof returned for %s", txid)
	}
	proof := proofs[0]
	path := make([][]*transaction.PathElement, len(proof.Nodes))
	offset := proof.Index
	txidHash, _ := chainhash.NewHashFromHex(proof.TxOrID)
	for level := range proof.Nodes {
		sibOffset := offset ^ 1
		if level == 0 {
			isTrue := true
			self := &transaction.PathElement{Offset: offset, Hash: txidHash, Txid: &isTrue}
			sibling := tscNodeToElement(proof.Nodes[level], sibOffset)
			if offset < sibOffset {
				path[level] = []*transaction.PathElement{self, sibling}
			} else {
				path[level] = []*transaction.PathElement{sibling, self}
			}
		} else {
			path[level] = []*transaction.PathElement{tscNodeToElement(proof.Nodes[level], sibOffset)}
		}
		offset /= 2
	}
	mp := transaction.NewMerklePath(blockHeight, path)
	return hex.EncodeToString(mp.Bytes()), nil
}

func tscNodeToElement(node string, offset uint64) *transaction.PathElement {
	if node == "*" {
		dup := true
		return &transaction.PathElement{Offset: offset, Duplicate: &dup}
	}
	nodeBytes, _ := hex.DecodeString(node)
	reverseBytes(nodeBytes)
	h, _ := chainhash.NewHash(nodeBytes)
	return &transaction.PathElement{Offset: offset, Hash: h}
}

func reverseBytes(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}

func fetchedTxMatches(raw []byte, requested string) bool {
	return strings.EqualFold(chainhash.DoubleHashH(raw).String(), requested)
}

func buildBEEFFromTx(tx *transaction.Transaction, merklePathHex string) ([]byte, error) {
	mp, err := transaction.NewMerklePathFromHex(merklePathHex)
	if err != nil {
		return nil, fmt.Errorf("parse merkle path: %w", err)
	}
	tx.MerklePath = mp
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, fmt.Errorf("build beef from tx: %w", err)
	}
	atomicBytes, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		return nil, fmt.Errorf("serialize atomic BEEF: %w", err)
	}
	return atomicBytes, nil
}
