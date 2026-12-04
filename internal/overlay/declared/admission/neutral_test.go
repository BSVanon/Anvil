package admission

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	crypto "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type neutralVector struct {
	Declaration string   `json:"declaration"`
	Builder     string   `json:"builder"`
	Good        []uint32 `json:"good"`
	Bad         []uint32 `json:"bad"`
}

func TestNeutralTopicVectorsAndExtractorAgreement(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "valid", "neutral.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []neutralVector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	builders := map[string]func(*testing.T) (*transaction.Transaction, *transaction.Transaction){
		"signed":      signedTransactions,
		"template":    templateTransactions,
		"tagged":      taggedTransactions,
		"certificate": certificateTransactions,
	}
	for _, vector := range vectors {
		vector := vector
		t.Run(vector.Builder, func(t *testing.T) {
			declaration := loadDeclaration(t, vector.Declaration)
			manager := NewTopicManager(declaration)
			good, bad := builders[vector.Builder](t)
			assertAgreement(t, manager, good, vector.Good)
			assertAgreement(t, manager, bad, vector.Bad)
		})
	}
}

func TestTopicManagerMetadataAndSpentInputs(t *testing.T) {
	declaration := loadDeclaration(t, "tm_test_tagged.json")
	manager := NewTopicManager(declaration)
	if got := manager.GetDocumentation(); got != declaration.Documentation {
		t.Fatalf("documentation = %q", got)
	}
	metadata := manager.GetMetaData()
	if metadata == nil || metadata.Name != declaration.Metadata.Name || metadata.Description != declaration.Metadata.ShortDescription {
		t.Fatalf("metadata = %#v", metadata)
	}
	good, _ := taggedTransactions(t)
	beef := beefFor(t, good)
	instructions, err := manager.IdentifyAdmissibleOutputs(context.Background(), beef, good.TxID(), []uint32{3, 1})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(instructions.CoinsRemoved, []uint32{3, 1}) || instructions.CoinsToRetain != nil {
		t.Fatalf("remove instructions = %#v", instructions)
	}
	declaration.Admission.SpentInputs = "retain"
	manager = NewTopicManager(declaration)
	instructions, err = manager.IdentifyAdmissibleOutputs(context.Background(), beef, good.TxID(), []uint32{3, 1})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(instructions.CoinsToRetain, []uint32{3, 1}) || instructions.CoinsRemoved != nil {
		t.Fatalf("retain instructions = %#v", instructions)
	}
	needed, err := manager.IdentifyNeededInputs(context.Background(), beef, good.TxID())
	if err != nil || needed != nil {
		t.Fatalf("needed inputs = %v, %v", needed, err)
	}
}

func TestTopicManager_PureRemovalMarksEmptyRetention(t *testing.T) {
	declaration := loadDeclaration(t, "tm_test_tagged.json")
	manager := NewTopicManager(declaration)
	_, bad := taggedTransactions(t)
	beef := beefFor(t, bad)
	instructions, err := manager.IdentifyAdmissibleOutputs(context.Background(), beef, bad.TxID(), []uint32{3, 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(instructions.OutputsToAdmit) != 0 {
		t.Fatalf("expected pure removal, got admitted outputs %v", instructions.OutputsToAdmit)
	}
	if instructions.CoinsToRetain == nil || len(instructions.CoinsToRetain) != 0 {
		t.Fatalf("expected non-nil empty CoinsToRetain, got %#v", instructions.CoinsToRetain)
	}
	if !reflect.DeepEqual(instructions.CoinsRemoved, []uint32{3, 1}) {
		t.Fatalf("expected removed vins [3 1], got %v", instructions.CoinsRemoved)
	}
}

func loadDeclaration(t testing.TB, name string) *declared.Declaration {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "valid", name))
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := declared.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return declaration
}

func assertAgreement(t *testing.T, manager *TopicManager, tx *transaction.Transaction, want []uint32) {
	t.Helper()
	beef := beefFor(t, tx)
	instructions, err := manager.IdentifyAdmissibleOutputs(context.Background(), beef, tx.TxID(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(instructions.OutputsToAdmit, want) {
		t.Fatalf("IdentifyAdmissibleOutputs = %v, want %v", instructions.OutputsToAdmit, want)
	}
	got := make([]uint32, 0)
	for vout := range tx.Outputs {
		_, ok, err := manager.Extract(context.Background(), tx, uint32(vout))
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			got = append(got, uint32(vout))
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Extract targets = %v, want %v", got, want)
	}
}

func beefFor(t *testing.T, tx *transaction.Transaction) *transaction.Beef {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef
}

func transactionWithScripts(scripts ...[]byte) *transaction.Transaction {
	tx := transaction.NewTransaction()
	for _, bytes := range scripts {
		locking := script.Script(append([]byte(nil), bytes...))
		tx.Outputs = append(tx.Outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	}
	return tx
}

func templateTransactions(t *testing.T) (*transaction.Transaction, *transaction.Transaction) {
	privateKey, _ := ec.PrivateKeyFromBytes([]byte{1})
	publicKey := privateKey.PubKey().Compressed()
	digest := crypto.Hash160(publicKey)
	goodScript := append([]byte{0x51, 0x21}, publicKey...)
	goodScript = append(goodScript, 0x14)
	goodScript = append(goodScript, digest...)
	badScript := append([]byte(nil), goodScript...)
	badScript[len(badScript)-1] ^= 1
	return transactionWithScripts(goodScript), transactionWithScripts(badScript)
}

func taggedTransactions(*testing.T) (*transaction.Transaction, *transaction.Transaction) {
	spendable := []byte{0x51}
	goodTag := append([]byte{0x00, 0x6a, 0x08}, []byte("test_tag")...)
	badTag := append([]byte{0x00, 0x6a, 0x07}, []byte("bad_tag")...)
	return transactionWithScripts(spendable, goodTag), transactionWithScripts(spendable, badTag)
}

func signedTransactions(t *testing.T) (*transaction.Transaction, *transaction.Transaction) {
	return signedTransactionsTB(t)
}

func signedTransactionsTB(t testing.TB) (*transaction.Transaction, *transaction.Transaction) {
	wallet := testWallet(t)
	identityResult, err := wallet.GetPublicKey(context.Background(), wallet2IdentityArgs(), "")
	if err != nil {
		t.Fatal(err)
	}
	identity := identityResult.PublicKey.Compressed()
	good := signedPushDrop(t, wallet, identity, "test signed records")
	bad := signedPushDrop(t, wallet, identity, "other signed records")
	return transactionWithScripts(good), transactionWithScripts(bad)
}

func signedPushDrop(t testing.TB, signer wallet.Interface, identity []byte, protocolName string) []byte {
	t.Helper()
	locking, err := (&pushdrop.PushDrop{Wallet: signer}).Lock(
		context.Background(), [][]byte{identity, []byte("payload")},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: protocolName}, "1",
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore,
	)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(*locking)
}

func certificateTransactions(t *testing.T) (*transaction.Transaction, *transaction.Transaction) {
	return certificateTransactionsTB(t)
}

func certificateTransactionsTB(t testing.TB) (*transaction.Transaction, *transaction.Transaction) {
	certifier := testWallet(t)
	identity, err := certifier.GetPublicKey(context.Background(), wallet2IdentityArgs(), "")
	if err != nil {
		t.Fatal(err)
	}
	typeBytes := make([]byte, 32)
	typeBytes[0] = 1
	serialBytes := make([]byte, 32)
	serialBytes[0] = 2
	certificate := certificates.Certificate{
		Type:               wallet.StringBase64(base64.StdEncoding.EncodeToString(typeBytes)),
		SerialNumber:       wallet.StringBase64(base64.StdEncoding.EncodeToString(serialBytes)),
		Subject:            *identity.PublicKey,
		RevocationOutpoint: &transaction.Outpoint{},
		Fields:             map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{},
	}
	if err := certificate.Sign(context.Background(), certifier); err != nil {
		t.Fatal(err)
	}
	goodJSON, err := json.Marshal(&certificate)
	if err != nil {
		t.Fatal(err)
	}
	certificate.Signature = nil
	badJSON, err := json.Marshal(&certificate)
	if err != nil {
		t.Fatal(err)
	}
	good := certificatePushDrop(t, certifier, goodJSON)
	bad := certificatePushDrop(t, certifier, badJSON)
	return transactionWithScripts(good), transactionWithScripts(bad)
}

func certificatePushDrop(t testing.TB, signer wallet.Interface, certificateJSON []byte) []byte {
	t.Helper()
	locking, err := (&pushdrop.PushDrop{Wallet: signer}).Lock(
		context.Background(), [][]byte{certificateJSON, []byte("detached")},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "test certificate lock"}, "1",
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, false, pushdrop.LockBefore,
	)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(*locking)
}

func testWallet(t testing.TB) wallet.Interface {
	t.Helper()
	privateKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	result, err := wallet.NewCompletedProtoWallet(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func wallet2IdentityArgs() wallet.GetPublicKeyArgs { return wallet.GetPublicKeyArgs{IdentityKey: true} }
