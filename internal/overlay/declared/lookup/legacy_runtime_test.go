package lookup

import (
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestCompatibilityRuntimeSources(t *testing.T) {
	declaration := fixtureDeclaration()
	outpointSource, admissionSource := declared.LegacyRuntimeOutpoint, declared.LegacyRuntimeAdmissionTime
	declaration.Lookup.Legacy = declared.Legacy{Metadata: "fields", Fields: []declared.LegacyField{
		{Name: "outpoint", Runtime: &outpointSource},
		{Name: "admittedAt", Runtime: &admissionSource},
	}}
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, declaration, Options{})
	tx := fixtureTx(t, `{"tag":"a","group":"b","rank":1}`)
	admitFixture(t, service, tx, 0)
	outpoint := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	metadata, present, err := service.CompatibilityMetadata(outpoint)
	if err != nil || !present {
		t.Fatalf("metadata present=%v err=%v", present, err)
	}
	want, err := json.Marshal(struct {
		Outpoint   string `json:"outpoint"`
		AdmittedAt string `json:"admittedAt"`
	}{outpoint.Txid.String() + "_0", "1970-01-01T00:01:40Z"})
	if err != nil {
		t.Fatal(err)
	}
	if string(metadata) != string(want) {
		t.Fatalf("metadata = %s, want %s", metadata, want)
	}
}
