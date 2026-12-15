package wallet

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"gorm.io/gorm"
)

// registerReconcileMutationHooks makes a toolbox write visible to persisted
// settlement before the write reaches SQLite. The generation counter closes
// the boot-time gap between reading a marker's generation and publishing it;
// the active reconciler is cleared synchronously for writes after startup.
func registerReconcileMutationHooks(provider *storage.Provider, state *nodeReconcile) error {
	if provider == nil || provider.Database == nil || provider.Database.DB == nil || state == nil {
		return fmt.Errorf("wallet mutation hook has no storage")
	}
	db := provider.Database.DB
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("open wallet mutation observer: %w", err)
	}
	pool := &reconcileConnPool{ConnPool: db.ConnPool, sqlDB: sqlDB, state: state}
	db.ConnPool = pool
	db.Statement.ConnPool = pool

	hook := func(tx *gorm.DB, update bool) {
		changesPassRows := update && isTransactionMutation(tx)
		relevant := changesPassRows || createdInReconcileScope(tx)
		if tx != nil && tx.Statement != nil {
			if observed := observeReconcileTransaction(tx, state); observed != nil {
				observed.observeReconcileMutation(relevant)
			}
		}
		if relevant {
			state.invalidateActiveReconcile()
		}
	}
	for _, registration := range []struct {
		name string
		add  func(string, func(*gorm.DB)) error
	}{
		{"create", func(name string, fn func(*gorm.DB)) error {
			return db.Callback().Create().Before("gorm:create").Register(name, fn)
		}},
		{"update", func(name string, fn func(*gorm.DB)) error {
			return db.Callback().Update().Before("gorm:update").Register(name, fn)
		}},
		{"delete", func(name string, fn func(*gorm.DB)) error {
			return db.Callback().Delete().Before("gorm:delete").Register(name, fn)
		}},
	} {
		update := registration.name != "create"
		if err := registration.add("anvil:reconcile:"+registration.name, func(tx *gorm.DB) { hook(tx, update) }); err != nil {
			return fmt.Errorf("register %s hook: %w", registration.name, err)
		}
	}
	return nil
}

// observeReconcileTransaction also covers GORM handles cloned by the toolbox
// before the root pool was wrapped. At this callback point their default SQL
// transaction is open but has not executed its write yet.
func observeReconcileTransaction(tx *gorm.DB, state *nodeReconcile) *reconcileObservedTx {
	if observed, ok := tx.Statement.ConnPool.(*reconcileObservedTx); ok {
		return observed
	}
	committer, ok := tx.Statement.ConnPool.(gorm.TxCommitter)
	if !ok {
		return nil
	}
	state.inFlight.Add(1)
	observed := &reconcileObservedTx{ConnPool: tx.Statement.ConnPool, committer: committer, state: state}
	tx.Statement.ConnPool = observed
	return observed
}

// reconcileConnPool observes the real SQL transaction boundary. GORM's write
// callbacks run before an enclosing toolbox transaction commits, so callbacks
// alone cannot distinguish a committed write from one still in flight.
type reconcileConnPool struct {
	gorm.ConnPool
	sqlDB *sql.DB
	state *nodeReconcile
}

func (p *reconcileConnPool) GetDBConn() (*sql.DB, error) { return p.sqlDB, nil }

func (p *reconcileConnPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	p.state.inFlight.Add(1)
	var (
		pool gorm.ConnPool
		err  error
	)
	switch beginner := p.ConnPool.(type) {
	case gorm.TxBeginner:
		pool, err = beginner.BeginTx(ctx, opts)
	case gorm.ConnPoolBeginner:
		pool, err = beginner.BeginTx(ctx, opts)
	default:
		err = gorm.ErrInvalidTransaction
	}
	if err != nil {
		p.state.inFlight.Add(-1)
		return nil, err
	}
	committer, ok := pool.(gorm.TxCommitter)
	if !ok {
		p.state.inFlight.Add(-1)
		return nil, gorm.ErrInvalidTransaction
	}
	return &reconcileObservedTx{ConnPool: pool, committer: committer, state: p.state}, nil
}

// ExecContext covers the uncommon root-level raw write. Toolbox unit-of-work
// writes go through BeginTx and reconcileObservedTx instead.
func (p *reconcileConnPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if !isSQLMutation(query) {
		return p.ConnPool.ExecContext(ctx, query, args...)
	}
	p.state.inFlight.Add(1)
	p.state.invalidateActiveReconcile()
	result, err := p.ConnPool.ExecContext(ctx, query, args...)
	if err == nil {
		p.state.mutations.Add(1)
	}
	p.state.inFlight.Add(-1)
	return result, err
}

type reconcileObservedTx struct {
	gorm.ConnPool
	committer gorm.TxCommitter
	state     *nodeReconcile
	once      sync.Once
	mu        sync.Mutex
	writes    uint64
	observed  uint64
	relevant  bool
}

func (t *reconcileObservedTx) observeReconcileMutation(relevant bool) {
	t.mu.Lock()
	t.observed++
	t.relevant = t.relevant || relevant
	t.mu.Unlock()
}

func (t *reconcileObservedTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	t.recordSQLMutation(query)
	return t.ConnPool.ExecContext(ctx, query, args...)
}

func (t *reconcileObservedTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	t.recordSQLMutation(query) // SQLite uses QueryContext for INSERT ... RETURNING.
	return t.ConnPool.QueryContext(ctx, query, args...)
}

func (t *reconcileObservedTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	t.recordSQLMutation(query)
	return t.ConnPool.QueryRowContext(ctx, query, args...)
}

func (t *reconcileObservedTx) recordSQLMutation(query string) {
	if !isSQLMutation(query) {
		return
	}
	t.mu.Lock()
	t.writes++
	t.mu.Unlock()
}

func isSQLMutation(query string) bool {
	fields := strings.Fields(query)
	if len(fields) == 0 {
		return false
	}
	switch strings.ToUpper(fields[0]) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	default:
		return false
	}
}

func (t *reconcileObservedTx) Commit() error {
	err := t.committer.Commit()
	t.finish(err == nil)
	return err
}

func (t *reconcileObservedTx) Rollback() error {
	err := t.committer.Rollback()
	t.finish(false)
	return err
}

func (t *reconcileObservedTx) finish(committed bool) {
	t.once.Do(func() {
		t.mu.Lock()
		wrote := t.writes > 0
		relevant := t.relevant || t.writes > t.observed
		t.mu.Unlock()
		if committed && wrote {
			t.state.mutations.Add(1)
			if relevant {
				t.state.invalidateActiveReconcile()
			}
		}
		t.state.inFlight.Add(-1)
	})
}

func (n *nodeReconcile) invalidateActiveReconcile() {
	if n != nil {
		if r := n.active.Load(); r != nil {
			r.invalidatePersistedGeneration()
		}
	}
}

func isTransactionMutation(tx *gorm.DB) bool {
	if tx == nil || tx.Statement == nil {
		return false
	}
	table := tx.Statement.Table
	if tx.Statement.Schema != nil {
		table = tx.Statement.Schema.Table
	}
	return strings.Contains(table, "transaction") && !strings.Contains(table, "known")
}

func createdInReconcileScope(tx *gorm.DB) bool {
	if !isTransactionMutation(tx) {
		return false
	}
	return valueHasReconcileStatus(reflect.ValueOf(tx.Statement.Dest))
}

func valueHasReconcileStatus(value reflect.Value) bool {
	for value.IsValid() && (value.Kind() == reflect.Pointer || value.Kind() == reflect.Interface) {
		if value.IsNil() {
			return false
		}
		value = value.Elem()
	}
	switch value.Kind() {
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if valueHasReconcileStatus(value.Index(i)) {
				return true
			}
		}
	case reflect.Struct:
		if status := value.FieldByName("Status"); status.IsValid() && status.Kind() == reflect.String {
			return mutationStatusNeedsReconcile(status.String())
		}
	case reflect.Map:
		iter := value.MapRange()
		for iter.Next() {
			if strings.EqualFold(fmt.Sprint(iter.Key().Interface()), "status") {
				return mutationStatusNeedsReconcile(fmt.Sprint(iter.Value().Interface()))
			}
		}
	}
	return false
}

func mutationStatusNeedsReconcile(status string) bool {
	parsed := wdk.TxStatus(status)
	return parsed == wdk.TxStatusFailed || inReconcileScope(parsed)
}

// invalidatePersistedGeneration is called before a real wallet mutation. It
// makes repair observable before the changed row can be committed.
func (r *Reconciler) invalidatePersistedGeneration() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidatePersistedGenerationLocked()
}

func (r *Reconciler) invalidatePersistedGenerationLocked() {
	if r.persistence == nil || !r.persistence.loaded && !r.persistence.retryPersist {
		return
	}
	r.persistence.loaded = false
	r.persistence.retryPersist = false
	r.persistence.inconclusive = 0
	r.mainSettled, r.fillSettled = false, false
	r.reorgSettled, r.reorgCaught = false, false
	r.snap.Settled = false
	r.snap.RecheckingAfterRestart = false
}
