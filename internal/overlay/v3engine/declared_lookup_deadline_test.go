package v3engine

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type compiledDeadlineLookup struct{ recordingLookup }

func (compiledDeadlineLookup) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return nil, context.DeadlineExceeded
}

type deadlineAfterChecks struct {
	calls int
	after int
}

func (*deadlineAfterChecks) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*deadlineAfterChecks) Done() <-chan struct{}       { return nil }
func (c *deadlineAfterChecks) Err() error {
	c.calls++
	if c.calls > c.after {
		return context.DeadlineExceeded
	}
	return nil
}
func (*deadlineAfterChecks) Value(any) any { return nil }

func TestDeclaredLookupDeadlineMatchesCompiledRouteAnswer(t *testing.T) {
	eng, db := newTestEngine(t)
	data, err := migration.FS.ReadFile("tm_dex_swap.json")
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := declared.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	manager := admission.NewTopicManager(declaration)
	service, err := declaredlookup.New(declaration, db, manager, declaredlookup.Options{Namespace: "deadline-route"})
	if err != nil {
		t.Fatal(err)
	}
	files, err := differential.Load(filepath.Join("..", "declared", "testdata", "differential"))
	if err != nil {
		t.Fatal(err)
	}
	record := files["offer"].Records[0]
	items := make([]declaredlookup.ReindexItem, 64)
	for i := range items {
		tx := transaction.NewTransaction()
		tx.LockTime = uint32(i)
		for _, output := range record.Outputs {
			locking := script.Script(bytes.Clone(output.Script))
			tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
		}
		items[i] = declaredlookup.ReindexItem{Transaction: tx, Vout: record.Vout}
	}
	if err := service.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: items}); err != nil {
		t.Fatal(err)
	}
	eng.RegisterLookupService(declaration.Service, service)
	eng.RegisterLookupService("ls_compiled_deadline", compiledDeadlineLookup{recordingLookup{seen: recorder{}}})
	handlers := NewHandlers(eng)

	compiled := runDeadlineLookupRoute(t, handlers, "ls_compiled_deadline", context.Background())
	deadlineCtx := &deadlineAfterChecks{after: 5}
	declaredAnswer := runDeadlineLookupRoute(t, handlers, declaration.Service, deadlineCtx)
	if deadlineCtx.calls <= deadlineCtx.after {
		t.Fatalf("declared query made %d context checks; deadline did not expire inside the query", deadlineCtx.calls)
	}
	if compiled.Code != declaredAnswer.Code || !bytes.Equal(compiled.Body.Bytes(), declaredAnswer.Body.Bytes()) {
		t.Fatalf("declared deadline answer=%d %s, compiled=%d %s", declaredAnswer.Code, declaredAnswer.Body.Bytes(), compiled.Code, compiled.Body.Bytes())
	}
	if !errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("declared query context error=%v", deadlineCtx.Err())
	}
}

func runDeadlineLookupRoute(t testing.TB, handlers *Handlers, service string, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	body := bytes.NewBufferString(`{"service":"` + service + `","query":{"list":"all"}}`)
	request := httptest.NewRequest(http.MethodPost, "/lookup", body).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handlers.Lookup(response, request)
	return response
}
