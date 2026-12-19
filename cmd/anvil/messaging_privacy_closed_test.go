package main

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	anvilmsg "github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestClosedMeshPrivateHomeStartup(t *testing.T) {
	newKey := func() *ec.PrivateKey {
		key, err := ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	local, coHome, owner := newKey(), newKey(), newKey()
	coHomeID := hex.EncodeToString(coHome.PubKey().Compressed())
	now := time.Now()
	record := anvilmsg.PrivateHomeRecord{
		Kind: anvilmsg.PrivateHomeClaim, Member: hex.EncodeToString(owner.PubKey().Compressed()),
		Homes:    []string{hex.EncodeToString(local.PubKey().Compressed()), coHomeID},
		IssuedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).Unix(),
	}
	sort.Strings(record.Homes)
	signer, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: owner})
	if err != nil {
		t.Fatal(err)
	}
	signature, err := signer.CreateSignature(t.Context(), wallet.CreateSignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "anvil private home"},
			KeyID:      "1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
		},
		Data: anvilmsg.PrivateHomeCanonicalBytes(record),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	record.Signature = hex.EncodeToString(signature.Signature.Serialize())

	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	for _, tc := range []struct {
		name, sections, claimError string
		service                    bool
		ownerLimit                 int
	}{
		{name: "open defaults", service: true, ownerLimit: 20},
		{name: "closed defaults", sections: "[mesh]\nclosed = true\n"},
		{name: "closed private homes without members", sections: "[mesh]\nclosed = true\n[messaging]\nprivate_homes = true\n",
			service: true, claimError: "home is not an allowed peer"},
		{name: "closed private homes after adding first member", service: true,
			sections: fmt.Sprintf("[mesh]\nclosed = true\nallowed_peers = [%q]\n[messaging]\nprivate_homes = true\n", coHomeID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf("[identity]\nwif = %q\n%s", local.Wif(), tc.sections)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			storeDir := filepath.Join(dir, "closed-messages")
			if !cfg.Mesh.Closed {
				storeDir = t.TempDir()
			}
			store, err := anvilmsg.NewStore(storeDir, anvilmsg.Options{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			policy := buildStartupMessagingPolicy(cfg, nil, nil, store, nil, nil)
			if (policy.PrivateHomes != nil) != tc.service || policy.BackupHomeNewOwnersPerHour != tc.ownerLimit {
				t.Fatalf("home service=%t owner limit=%d", policy.PrivateHomes != nil, policy.BackupHomeNewOwnersPerHour)
			}
			if !tc.service {
				return
			}
			err = policy.PrivateHomes.ApplyLocal(t.Context(), record, nil, nil)
			if tc.claimError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.claimError) {
					t.Fatalf("local co-home claim = %v, want %q", err, tc.claimError)
				}
			} else if err != nil {
				t.Fatalf("local co-home claim: %v", err)
			}
		})
	}
}
