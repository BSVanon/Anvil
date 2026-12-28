package logaddr

import "testing"

func TestLogPrivacyPaymentAndPathSources(t *testing.T) {
	assertPeerSourceFindings(t, map[string]string{
		"internal/api/payment.go": `package api
import ("log/slog"; "net/http")
type brc121Payment struct { nonce string; vout uint32; price int }
type unrelated struct { nonce string }
type brc121Entry struct { TxID string; Kept int64 }
func parseBRC121Headers(http.Header) (*brc121Payment, string, error) {
	return &brc121Payment{}, "decoded", nil
}
func outputIndex(vout uint32) { slog.Warn("output index", "vout", vout) }
func Handle(p *brc121Payment, e *brc121Entry, r *http.Request, local unrelated) {
	slog.Warn("stored nonce", "nonce", p.nonce) // want
	index := p.vout
	outputIndex(index) // want
	slog.Warn("price", "price", p.price)
	slog.Warn("journal id", "txid", e.TxID) // want
	slog.Warn("journal time", "kept", e.Kept)
	slog.Warn("local nonce", "nonce", local.nonce)
	outputIndex(3)
	_, beef, err := parseBRC121Headers(r.Header)
	slog.Warn("parsed beef", "beef", beef) // want
	slog.Warn("parse error", "error", err) // want
	slog.Warn("parsed size", "bytes", len(beef)) // want
	slog.Warn("raw payment header", "time", r.Header.Get("x-bsv-time")) // want
	slog.Warn("header", "media", r.Header.Get("Accept"))
	path := r.PathValue("id")
	slog.Warn("path", "id", path) // want
	slog.Warn("pattern", "route", r.Pattern)
}`,
		"internal/content/serve.go": `package content
import "net/http"
type blockSource interface { FetchTxFromBlock(string, string) }
func BootstrapBlock(r *http.Request, source blockSource) {
	blockHash := r.PathValue("blockHash")
	source.FetchTxFromBlock("dummy", blockHash) // want
	source.FetchTxFromBlock("dummy", "0123456789abcdef")
}`,
		"internal/p2p/blockfetcher.go": `package p2p
import "log/slog"
type BlockTxFetcher struct { fetchBlockFn func(string) }
func NewFetcher() *BlockTxFetcher {
	f := &BlockTxFetcher{}
	f.fetchBlockFn = f.downloadBlock
	return f
}
func (f *BlockTxFetcher) FetchTxFromBlock(_ string, hash string) {
	f.fetchBlockFn(hash)
}
func (f *BlockTxFetcher) downloadBlock(hash string) {
	slog.Info("fetch", "block", hash[:16])
}`,
	})
}
