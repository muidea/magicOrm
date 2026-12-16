package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/lib/pq"
	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicOrm/internal/database"
)

type lifecycleConnector struct {
	begins, commits, rollbacks, statements int
	failBegin, failCommit, failRollback    bool
}
type lifecycleConnection struct{ owner *lifecycleConnector }
type lifecycleTransaction struct{ owner *lifecycleConnector }

func (c *lifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	return &lifecycleConnection{c}, nil
}
func (*lifecycleConnector) Driver() driver.Driver { return serializableDriver{} }
func (*lifecycleConnection) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (*lifecycleConnection) Close() error { return nil }
func (c *lifecycleConnection) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *lifecycleConnection) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.owner.begins++
	if c.owner.failBegin {
		c.owner.failBegin = false
		return nil, errors.New("begin failure")
	}
	return &lifecycleTransaction{c.owner}, nil
}
func (c *lifecycleConnection) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	c.owner.statements++
	return driver.RowsAffected(1), nil
}
func (tx *lifecycleTransaction) Commit() error {
	tx.owner.commits++
	if tx.owner.failCommit {
		return errors.New("commit result unknown")
	}
	return nil
}
func (tx *lifecycleTransaction) Rollback() error {
	tx.owner.rollbacks++
	if tx.owner.failRollback {
		return errors.New("rollback failure")
	}
	return nil
}
func TestOrdinaryTransactionLifecycle(t *testing.T) {
	for _, kind := range []string{"host", "connection"} {
		for _, mode := range []string{"deferred", "begin-failure", "nested-success", "nested-rollback", "commit-failure", "rollback-failure", "released"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				c := &lifecycleConnector{failBegin: mode == "begin-failure", failCommit: mode == "commit-failure", failRollback: mode == "rollback-failure"}
				db := sql.OpenDB(c)
				defer db.Close()
				var e database.Executor = &HostExecutor{dbHandle: db, executeContetxt: context.Background()}
				if kind == "connection" {
					conn, err := db.Conn(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					e = &ConnExecutor{dbConnPtr: conn, executeContetxt: context.Background()}
				}
				defer e.Release()
				if mode == "released" {
					e.Release()
					if e.BeginTransaction() == nil || e.CommitTransaction() == nil || e.RollbackTransaction() == nil {
						t.Fatal("released executor accepted transaction")
					}
					return
				}
				if mode == "begin-failure" {
					if e.BeginTransaction() == nil {
						t.Fatal("missing begin failure")
					}
				}
				if err := e.BeginTransaction(); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "nested-success":
					if err := e.BeginTransaction(); err != nil {
						t.Fatal(err)
					}
					if err := e.CommitTransaction(); err != nil {
						t.Fatal(err)
					}
					if c.commits != 0 {
						t.Fatal("inner commit reached driver")
					}
					if _, err := e.Execute("statement"); err != nil {
						t.Fatal(err)
					}
				case "nested-rollback":
					if err := e.BeginTransaction(); err != nil {
						t.Fatal(err)
					}
					if err := e.RollbackTransaction(); err != nil {
						t.Fatal(err)
					}
					if e.BeginTransaction() == nil {
						t.Fatal("rollback-only Begin accepted")
					}
					if _, err := e.Query("statement", false); err == nil {
						t.Fatal("rollback-only Query accepted")
					}
					if _, err := e.Execute("statement"); err == nil {
						t.Fatal("rollback-only Execute accepted")
					}
					if e.CommitTransaction() == nil || c.commits != 0 || c.rollbacks != 1 || c.statements != 0 {
						t.Fatal("rollback-only transaction committed", c)
					}
				case "rollback-failure":
					if err := e.RollbackTransaction(); err == nil {
						t.Fatal("rollback failure lost")
					}
				default:
				}
				if mode != "nested-rollback" && mode != "rollback-failure" {
					err := e.CommitTransaction()
					if mode == "commit-failure" {
						if err == nil || err.Code != cd.Unexpected {
							t.Fatal("unknown commit changed", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				}
				if err := e.RollbackTransaction(); err != nil {
					t.Fatal(err)
				}
				c.failCommit, c.failRollback = false, false
				before := c.begins
				if err := e.BeginTransaction(); err != nil {
					t.Fatal(err)
				}
				if c.begins != before+1 {
					t.Fatal("success without physical transaction", c)
				}
				if err := e.RollbackTransaction(); err != nil {
					t.Fatal(err)
				}
				if e.CommitTransaction() == nil {
					t.Fatal("idle commit accepted")
				}
			})
		}
	}
}

func TestTransactionThreeScopesAndCanceledBegin(t *testing.T) {
	for _, kind := range []string{"host", "connection"} {
		t.Run(kind, func(t *testing.T) {
			recorder := &lifecycleConnector{}
			db := sql.OpenDB(recorder)
			defer db.Close()
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			var executor database.Executor = &HostExecutor{dbHandle: db, executeContetxt: canceled}
			if kind == "connection" {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				executor = &ConnExecutor{dbConnPtr: conn, executeContetxt: canceled}
			}
			defer executor.Release()
			if executor.BeginTransaction() == nil {
				t.Fatal("canceled begin admitted")
			}
			if err := executor.RollbackTransaction(); err != nil {
				t.Fatal(err)
			}
			switch value := executor.(type) {
			case *HostExecutor:
				value.executeContetxt = context.Background()
			case *ConnExecutor:
				value.executeContetxt = context.Background()
			}
			for range 3 {
				if err := executor.BeginTransaction(); err != nil {
					t.Fatal(err)
				}
			}
			if err := executor.RollbackTransaction(); err != nil {
				t.Fatal(err)
			}
			if err := executor.CommitTransaction(); err == nil {
				t.Fatal("middle rollback-only commit accepted")
			}
			if recorder.rollbacks != 0 || recorder.commits != 0 {
				t.Fatal("middle finalization ended physical transaction")
			}
			if _, err := executor.Execute("must reject"); err == nil {
				t.Fatal("rollback-only fell back to autocommit")
			}
			if err := executor.CommitTransaction(); err == nil || recorder.rollbacks != 1 || recorder.commits != 0 {
				t.Fatal("outer finalization did not roll back", err)
			}
			if err := executor.BeginTransaction(); err != nil {
				t.Fatal(err)
			}
			if err := executor.CommitTransaction(); err != nil {
				t.Fatal(err)
			}
			if recorder.begins != 2 || recorder.commits != 1 {
				t.Fatal("reuse did not establish actual new transaction", recorder)
			}
		})
	}
}

type abortLatchConnector struct {
	queryErr error
}

type abortLatchConn struct {
	owner *abortLatchConnector
}

type abortLatchTx struct{}

func (c *abortLatchConnector) Connect(context.Context) (driver.Conn, error) {
	return &abortLatchConn{owner: c}, nil
}
func (*abortLatchConnector) Driver() driver.Driver { return serializableDriver{} }
func (*abortLatchConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (*abortLatchConn) Close() error              { return nil }
func (*abortLatchConn) Begin() (driver.Tx, error) { return abortLatchTx{}, nil }
func (*abortLatchConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return abortLatchTx{}, nil
}
func (c *abortLatchConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, c.owner.queryErr
}
func (c *abortLatchConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, &pq.Error{Code: "25P02", Message: "current transaction is aborted"}
}
func (abortLatchTx) Commit() error   { return pq.ErrInFailedTransaction }
func (abortLatchTx) Rollback() error { return nil }

func TestTransactionAbortLatchesInitialSerializationConflict(t *testing.T) {
	for _, kind := range []string{"host", "connection"} {
		t.Run(kind, func(t *testing.T) {
			db := sql.OpenDB(&abortLatchConnector{
				queryErr: &pq.Error{Code: "40001", Message: "could not serialize access due to concurrent update"},
			})
			defer db.Close()
			var executor database.Executor = &HostExecutor{dbHandle: db, executeContetxt: context.Background()}
			if kind == "connection" {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				executor = &ConnExecutor{dbConnPtr: conn, executeContetxt: context.Background()}
			}
			defer executor.Release()

			if err := executor.(database.SerializableTransactionExecutor).BeginSerializableTransaction(); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Query("SELECT 1", false); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected VersionConflict from initial 40001, got %v", err)
			}
			if _, err := executor.Execute("UPDATE t SET v = 1"); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected latched VersionConflict on follow-up execute, got %v", err)
			}
			if err := executor.CommitTransaction(); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected latched VersionConflict on commit, got %v", err)
			}
			if err := executor.RollbackTransaction(); err != nil {
				t.Fatalf("unexpected error on post-abort rollback: %v", err)
			}
		})
	}
}

type unclosedRowsConflictConnector struct {
	mode string // "close-40001", "lock-40001", "no-rows"
}
type unclosedRowsConflictConn struct {
	owner *unclosedRowsConflictConnector
}
type unclosedRowsConflictTx struct {
	rollbacks int
	commits   int
}
type conflictCloseRows struct {
	cols     []string
	nextErr  error
	closeErr error
	returned bool
}

func (r *conflictCloseRows) Columns() []string { return r.cols }
func (r *conflictCloseRows) Close() error      { return r.closeErr }
func (r *conflictCloseRows) Next(dest []driver.Value) error {
	if r.nextErr != nil {
		return r.nextErr
	}
	if r.returned {
		return io.EOF
	}
	r.returned = true
	return r.closeErr
}

func (c *unclosedRowsConflictConnector) Connect(context.Context) (driver.Conn, error) {
	return &unclosedRowsConflictConn{owner: c}, nil
}
func (*unclosedRowsConflictConnector) Driver() driver.Driver { return serializableDriver{} }
func (*unclosedRowsConflictConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (*unclosedRowsConflictConn) Close() error { return nil }
func (*unclosedRowsConflictConn) Begin() (driver.Tx, error) {
	return &unclosedRowsConflictTx{}, nil
}
func (*unclosedRowsConflictConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &unclosedRowsConflictTx{}, nil
}
func (c *unclosedRowsConflictConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.owner.mode == "close-40001" {
		return &conflictCloseRows{
			cols:     []string{"id"},
			closeErr: &pq.Error{Code: "40001", Message: "could not serialize access on close"},
		}, nil
	}
	return &conflictCloseRows{cols: []string{"id"}, nextErr: io.EOF}, nil
}
func (c *unclosedRowsConflictConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if c.owner.mode == "lock-40001" {
		return nil, &pq.Error{Code: "40001", Message: "lock serialization conflict"}
	}
	return driver.RowsAffected(1), nil
}
func (tx *unclosedRowsConflictTx) Commit() error {
	tx.commits++
	return nil
}
func (tx *unclosedRowsConflictTx) Rollback() error {
	tx.rollbacks++
	return nil
}

func TestCommitAndLockLatchTxAbortErrors(t *testing.T) {
	for _, kind := range []string{"host", "connection"} {
		t.Run(kind+"/unclosed-rows-commit-latches-40001", func(t *testing.T) {
			db := sql.OpenDB(&unclosedRowsConflictConnector{mode: "close-40001"})
			defer db.Close()
			var executor database.Executor = &HostExecutor{dbHandle: db, executeContetxt: context.Background()}
			if kind == "connection" {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				executor = &ConnExecutor{dbConnPtr: conn, executeContetxt: context.Background()}
			}
			defer executor.Release()

			if err := executor.BeginTransaction(); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Query("SELECT id FROM t", true); err != nil {
				t.Fatal(err)
			}
			if err := executor.(database.TransactionLockExecutor).AcquireTransactionLock("k1"); err != nil {
				t.Fatal(err)
			}
			if err := executor.CommitTransaction(); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected VersionConflict from unclosed rows Finish on commit, got %v", err)
			}
		})

		t.Run(kind+"/lock-returns-latched-abort-and-latches-40001", func(t *testing.T) {
			db := sql.OpenDB(&abortLatchConnector{
				queryErr: &pq.Error{Code: "40001", Message: "conflict"},
			})
			defer db.Close()
			var executor database.Executor = &HostExecutor{dbHandle: db, executeContetxt: context.Background()}
			if kind == "connection" {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				executor = &ConnExecutor{dbConnPtr: conn, executeContetxt: context.Background()}
			}
			defer executor.Release()

			_ = executor.BeginTransaction()
			_, _ = executor.Query("SELECT 1", false)
			if err := executor.(database.TransactionLockExecutor).AcquireTransactionLock("k1"); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected latched VersionConflict on AcquireTransactionLock, got %v", err)
			}

			db2 := sql.OpenDB(&unclosedRowsConflictConnector{mode: "lock-40001"})
			defer db2.Close()
			var ex2 database.Executor = &HostExecutor{dbHandle: db2, executeContetxt: context.Background()}
			if kind == "connection" {
				conn, err := db2.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				ex2 = &ConnExecutor{dbConnPtr: conn, executeContetxt: context.Background()}
			}
			defer ex2.Release()

			_ = ex2.BeginTransaction()
			if err := ex2.(database.TransactionLockExecutor).AcquireTransactionLock("k1"); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected VersionConflict from lock execution, got %v", err)
			}
			if err := ex2.CommitTransaction(); err == nil || err.Code != cd.VersionConflict {
				t.Fatalf("expected latched VersionConflict on commit after failed lock, got %v", err)
			}
		})

		t.Run(kind+"/execute-insert-err-no-rows-preserves-tx", func(t *testing.T) {
			db := sql.OpenDB(&unclosedRowsConflictConnector{mode: "no-rows"})
			defer db.Close()
			var executor database.Executor = &HostExecutor{dbHandle: db, executeContetxt: context.Background()}
			if kind == "connection" {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				executor = &ConnExecutor{dbConnPtr: conn, executeContetxt: context.Background()}
			}
			defer executor.Release()

			if err := executor.BeginTransaction(); err != nil {
				t.Fatal(err)
			}
			var id string
			if err := executor.ExecuteInsert("INSERT INTO t(id) VALUES('a') ON CONFLICT DO NOTHING RETURNING id", &id); err == nil {
				t.Fatal("expected error from sql.ErrNoRows")
			}
			if err := executor.CommitTransaction(); err != nil {
				t.Fatalf("expected CommitTransaction to succeed after ErrNoRows, got %v", err)
			}
		})
	}
}
