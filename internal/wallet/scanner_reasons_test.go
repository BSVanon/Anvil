package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type scanReasonWallet struct {
	earningsInternalizer
	insert func(context.Context) (*sdk.InternalizeActionResult, error)
}

func (w scanReasonWallet) InternalizeAction(ctx context.Context, _ sdk.InternalizeActionArgs, _ string) (*sdk.InternalizeActionResult, error) {
	return w.insert(ctx)
}

type scanReasonStorage struct {
	wdk.WalletStorage
	err error
}

func (s scanReasonStorage) InternalizeAction(context.Context, wdk.InternalizeActionArgs) (*wdk.InternalizeActionResult, error) {
	return nil, s.err
}

func scanStorageFailure(cause error) scanReasonWallet {
	store := &initializingWalletStorage{WalletStorage: scanReasonStorage{err: cause}, settings: &wdk.TableSettings{}}
	return scanReasonWallet{insert: func(ctx context.Context) (*sdk.InternalizeActionResult, error) {
		_, err := store.InternalizeAction(ctx, wdk.InternalizeActionArgs{})
		return nil, fmt.Errorf("wallet fixture: %w", err)
	}}
}

func TestScanCoinFailureReasons(t *testing.T) {
	wrongRoot := func(t *testing.T, coin *scannerPaymentFixture) {
		t.Helper()
		// Keep the raw tx and stored header, but supply a different sibling hash.
		proof, err := json.Marshal([]tscProof{{TxOrID: coin.utxo.TxHash, Nodes: []string{zeroTxID}}})
		require.NoError(t, err)
		coin.proof = string(proof)
	}
	const proofNotVerified = "proof not verified against this node's block headers"
	for _, test := range []struct {
		name, reason string
		setFailure   func(*testing.T, *NodeWallet, *scannerPaymentFixture, error)
	}{
		{"pending sweep", "sweep pending, retried on the next scan", func(_ *testing.T, nw *NodeWallet, _ *scannerPaymentFixture, _ error) {
			nw.scanner.rawTxs = &fakeSpentReader{sweeps: []string{zeroTxID}}
		}},
		{"wallet read", "wallet read failed", func(_ *testing.T, nw *NodeWallet, _ *scannerPaymentFixture, cause error) {
			nw.scanner.rawTxs = &fakeSpentReader{statesErr: cause}
		}},
		{"wallet refusal", "wallet refused the coin", func(_ *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, _ error) {
			nw.scanner.bondSats = coin.utxo.Value
			nw.scanner.insertInto = scanReasonWallet{insert: func(context.Context) (*sdk.InternalizeActionResult, error) {
				return &sdk.InternalizeActionResult{Accepted: false}, nil
			}}
		}},
		{"wallet storage", "wallet storage failed", func(_ *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, cause error) {
			nw.scanner.bondSats = coin.utxo.Value
			nw.scanner.insertInto = scanStorageFailure(fmt.Errorf("%v: %w", cause, sqlite3.Error{Code: sqlite3.ErrBusy}))
		}},
		{"sweep build", "could not complete the sweep", func(_ *testing.T, nw *NodeWallet, _ *scannerPaymentFixture, cause error) {
			nw.scanner.createAction = func(context.Context, sdk.CreateActionArgs, string) (*sdk.CreateActionResult, error) {
				return nil, cause
			}
		}},
		{"unclassified insertion", "could not internalize coin", func(_ *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, _ error) {
			nw.scanner.bondSats = coin.utxo.Value
			nw.scanner.insertInto = scanStorageFailure(errors.New(ErrBasketOutputRefused.Error()))
		}},
		{"toolbox proof refusal", proofNotVerified, func(t *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, _ error) {
			nw.scanner.bondSats = coin.utxo.Value
			wrongRoot(t, coin)
		}},
		{"toolbox proof missing header", proofNotVerified, func(t *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, _ error) {
			nw.scanner.bondSats = coin.utxo.Value
			require.NoError(t, nw.services.headerStore.Rollback(uint32(coin.utxo.Height)-1))
		}},
		{"toolbox sweep proof refusal", "could not complete the sweep", func(t *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, _ error) {
			nw.scanner.bondSats = 0
			wrongRoot(t, coin)
		}},
		{"toolbox storage with refusal text", "wallet storage failed", func(t *testing.T, nw *NodeWallet, coin *scannerPaymentFixture, _ error) {
			nw.scanner.bondSats = coin.utxo.Value
			cause := fmt.Errorf("provided beef is not valid: %w", sqlite3.Error{Code: sqlite3.ErrIoErr})
			require.NoError(t, nw.provider.Database.DB.Callback().Create().
				Before("gorm:create").Register("test:scanner-storage-failure", func(tx *gorm.DB) {
				if isTransactionMutation(tx) {
					_ = tx.AddError(cause)
				}
			}))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			nw, _ := newStorageBroadcastWallet(t)
			coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 30_000)
			cause := fmt.Errorf("private failure for %s at %s", coin.utxo.TxHash, coin.address)
			test.setFailure(t, nw, &coin, cause)
			setScannerFixture(t, nw.scanner, coin)
			result, err := nw.scanner.Scan(t.Context())
			if err != nil || result.UTXOsFound != 1 || result.Errors != 1 || result.Internalized != 0 ||
				result.AlreadyKnown != 0 || result.TotalSatoshis != 0 || len(result.Details) != 1 {
				t.Fatalf("scan = %+v, %v; want one coin error", result, err)
			}
			for _, detail := range result.Details {
				if !allowedScanReason(detail.Error) {
					t.Errorf("scan emitted unknown reason %q", detail.Error)
				}
			}
			want := ScanDetail{TxID: coin.utxo.TxHash, Vout: coin.utxo.TxPos, Satoshis: coin.utxo.Value, Status: "error", Error: test.reason}
			if got := result.Details[0]; got != want {
				t.Errorf("detail = %+v; want %+v", got, want)
			}
		})
	}
}

func scanReasonCases() []struct{ reason, want string } {
	return []struct{ reason, want string }{
		{scanUnconfirmed, "unconfirmed — need merkle proof for BEEF"},
		{scanRawUnavailable, "raw transaction unavailable"},
		{scanRawInvalidHex, "raw transaction is not valid hex"},
		{scanRawWrongTxID, "raw transaction does not match its txid"},
		{scanRawUnparseable, "raw transaction could not be parsed"},
		{scanHeightOutOfRange, "block height exceeds uint32 range"},
		{scanProofUnavailable, "proof unavailable"},
		{scanBEEFFailed, "could not build BEEF"},
		{scanInvoiceMismatch, "output does not pay the invoice address"},
		{scanPendingClearFailed, "payment was inserted but its pending marker could not be cleared"},
		{scanKnownClearFailed, "known payment's pending marker could not be cleared"},
		{scanLeftWallet, "left the wallet during the scan"},
		{scanSweepPending, "sweep pending, retried on the next scan"},
		{scanWalletReadFailed, "wallet read failed"},
		{scanWalletRefused, "wallet refused the coin"},
		{scanWalletStorageFailed, "wallet storage failed"},
		{scanSweepFailed, "could not complete the sweep"},
		{scanProofNotVerified, "proof not verified against this node's block headers"},
		{scanInternalizeFailed, "could not internalize coin"},
	}
}

func allowedScanReason(reason string) bool {
	return slices.ContainsFunc(scanReasonCases(), func(test struct{ reason, want string }) bool {
		return test.want == reason
	})
}

func TestScanReasonsClosedSet(t *testing.T) {
	for _, test := range scanReasonCases() {
		if test.reason != test.want {
			t.Errorf("scan reason = %q, want %q", test.reason, test.want)
		}
	}
}

func TestScanReasonEmissionUsesClosedSet(t *testing.T) {
	fset := token.NewFileSet()
	parse := func(path string) *ast.File {
		t.Helper()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	allowed := make(map[string]bool)
	for _, decl := range parse("scanner_reasons.go").Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, entry := range group.Specs {
			spec := entry.(*ast.ValueSpec)
			value, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
			allowed[spec.Names[0].Name] = err == nil && allowedScanReason(value)
		}
	}
	check := func(expr ast.Expr) {
		if reason, ok := expr.(*ast.Ident); !ok || !allowed[reason.Name] {
			t.Errorf("%s: use a constant from the scan reason set", fset.Position(expr.Pos()))
		}
	}
	for _, path := range []string{"scanner.go", "scanner_prepare.go", "scanner_spent_check.go"} {
		for _, decl := range parse(path).Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						if field, ok := lhs.(*ast.SelectorExpr); ok && field.Sel.Name == "Error" {
							if len(n.Lhs) != len(n.Rhs) {
								t.Errorf("%s: assign the scan reason directly", fset.Position(lhs.Pos()))
								continue
							}
							if id, ok := n.Rhs[i].(*ast.Ident); ok && id.Name == "reason" && fn.Name.Name == "failedScan" {
								continue // Its reason argument is checked at each call.
							}
							check(n.Rhs[i])
						}
					}
				case *ast.CallExpr:
					if name, ok := n.Fun.(*ast.Ident); ok && name.Name == "failedScan" {
						check(n.Args[2])
					}
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Error" {
						check(n.Value)
					}
				}
				return true
			})
		}
	}
}
