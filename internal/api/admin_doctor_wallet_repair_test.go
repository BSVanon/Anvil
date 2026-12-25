package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// TestAdminDoctorWalletRepairFields is item 5 on GET /admin/doctor: the
// wallet.balance row carries the repair's real backlog and terminal count
// while the reconciler runs, both declared row fields that pass the
// sanitizer; with no reconciler the row's fields are as before.
func TestAdminDoctorWalletRepairFields(t *testing.T) {
	s := &Server{admin: &adminState{}}
	fields := map[string]any{"satoshis": uint64(103_389)}
	s.addWalletRepairFields(fields)
	if !reflect.DeepEqual(fields, map[string]any{"satoshis": uint64(103_389)}) {
		t.Fatalf("no reconciler hook: %v", fields)
	}
	s.admin.cfg.WalletRepair = func() (int64, int64, bool) { return 0, 0, false }
	s.addWalletRepairFields(fields)
	if len(fields) != 1 {
		t.Fatalf("a disabled reconciler added fields: %v", fields)
	}
	s.admin.cfg.WalletRepair = func() (int64, int64, bool) { return 14, 53_000, true }
	s.addWalletRepairFields(fields)
	clean, ok := doctor.SanitizeResult(doctor.Result{ID: "wallet.balance", Status: doctor.StatusOK, Fields: fields})
	if !ok {
		t.Fatal("the sanitizer refused the wallet.balance row")
	}
	want := map[string]any{"satoshis": uint64(103_389), "repair_outstanding": int64(14), "repair_terminal": int64(53_000)}
	if !reflect.DeepEqual(clean.Fields, want) {
		t.Fatalf("fields %v, want %v", clean.Fields, want)
	}
}

// outputsFailWallet is a wallet whose output listing fails, or waits for the
// caller's deadline when hang is set.
type outputsFailWallet struct {
	sdk.Interface
	hang bool
}

func (w outputsFailWallet) ListOutputs(ctx context.Context, _ sdk.ListOutputsArgs, _ string) (*sdk.ListOutputsResult, error) {
	if w.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("output walk failed")
}

// TestAdminDoctorWalletRepairFieldsWithoutBalance is fix 3 item 7, through
// the handler: with the reconciler enabled and the default-basket walk
// failed or out of time, the wallet.balance row warns that the balance is
// unavailable and still carries the repair's figures.
func TestAdminDoctorWalletRepairFieldsWithoutBalance(t *testing.T) {
	for _, hang := range []bool{false, true} {
		_, _, keyWallet := newKeyWallet(t)
		srv := NewServer(ServerConfig{AuthToken: "token", Wallet: outputsFailWallet{Interface: keyWallet, hang: hang},
			Admin: AdminConfig{
				Doctor:       doctor.Inputs{Configured: true, ConfigLoaded: true, WalletConfigured: true},
				WalletRepair: func() (int64, int64, bool) { return 14, 53_000, true },
			}})
		t.Cleanup(srv.Close)
		recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		var response struct {
			Results []doctor.Result `json:"results"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		var row *doctor.Result
		for i := range response.Results {
			if response.Results[i].ID == "wallet.balance" {
				row = &response.Results[i]
			}
		}
		want := map[string]any{"repair_outstanding": float64(14), "repair_terminal": float64(53_000)}
		if row == nil || row.Status != doctor.StatusWarn || !reflect.DeepEqual(row.Fields, want) {
			t.Fatalf("hang %v: wallet.balance %+v, want a warning with fields %v", hang, row, want)
		}
	}
}
