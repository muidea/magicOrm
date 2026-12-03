package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
)

type lockTestRecorder struct {
	mu          sync.Mutex
	ops         []string
	releaseResp int64
	connClosed  int
}

func (r *lockTestRecorder) record(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, op)
}

type lockTestConnector struct {
	rec *lockTestRecorder
}

func (c *lockTestConnector) Connect(context.Context) (driver.Conn, error) {
	return &lockTestConn{rec: c.rec}, nil
}

func (c *lockTestConnector) Driver() driver.Driver { return nil }

type lockTestConn struct {
	rec *lockTestRecorder
}

func (c *lockTestConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (c *lockTestConn) Close() error {
	c.rec.mu.Lock()
	c.rec.connClosed++
	c.rec.mu.Unlock()
	return nil
}
func (c *lockTestConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *lockTestConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.rec.record("BEGIN")
	return &lockTestTx{rec: c.rec}, nil
}
func (c *lockTestConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "GET_LOCK") {
		c.rec.record("GET_LOCK")
		return &lockTestRows{val: 1}, nil
	}
	if strings.Contains(query, "RELEASE_LOCK") {
		c.rec.record("RELEASE_LOCK")
		return &lockTestRows{val: c.rec.releaseResp}, nil
	}
	return &lockTestRows{val: 1}, nil
}

type lockTestTx struct {
	rec *lockTestRecorder
}

func (t *lockTestTx) Commit() error {
	t.rec.record("COMMIT")
	return nil
}
func (t *lockTestTx) Rollback() error {
	t.rec.record("ROLLBACK")
	return nil
}

type lockTestRows struct {
	val  int64
	done bool
}

func (r *lockTestRows) Columns() []string { return []string{"res"} }
func (r *lockTestRows) Close() error      { return nil }
func (r *lockTestRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

func TestMySQLTransactionLockReleasedAfterCommitAndRollback(t *testing.T) {
	rec := &lockTestRecorder{releaseResp: 1}
	db := sql.OpenDB(&lockTestConnector{rec: rec})
	defer db.Close()

	// 1. HostExecutor: COMMIT must precede RELEASE_LOCK
	hostExec := &HostExecutor{executeContetxt: context.Background(), dbHandle: db}
	if err := hostExec.BeginTransaction(); err != nil {
		t.Fatalf("BeginTransaction failed: %v", err)
	}
	if err := hostExec.AcquireTransactionLock("booking:room:1"); err != nil {
		t.Fatalf("AcquireTransactionLock failed: %v", err)
	}
	if err := hostExec.CommitTransaction(); err != nil {
		t.Fatalf("CommitTransaction failed: %v", err)
	}
	wantCommitOrder := []string{"BEGIN", "GET_LOCK", "COMMIT", "RELEASE_LOCK"}
	if !slices.Equal(rec.ops, wantCommitOrder) {
		t.Fatalf("unexpected HostExecutor op order: got %v, want %v", rec.ops, wantCommitOrder)
	}

	// 2. ConnExecutor with canceled request context: ROLLBACK precedes RELEASE_LOCK and RELEASE_LOCK still runs
	rec.ops = nil
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	connExec := &ConnExecutor{executeContetxt: ctx, dbConnPtr: conn}
	if bErr := connExec.BeginTransaction(); bErr != nil {
		t.Fatalf("ConnExecutor.BeginTransaction failed: %v", bErr)
	}
	if lErr := connExec.AcquireTransactionLock("booking:room:2"); lErr != nil {
		t.Fatalf("ConnExecutor.AcquireTransactionLock failed: %v", lErr)
	}
	cancel()
	if rErr := connExec.RollbackTransaction(); rErr != nil {
		t.Fatalf("ConnExecutor.RollbackTransaction failed: %v", rErr)
	}
	wantRollbackOrder := []string{"BEGIN", "GET_LOCK", "ROLLBACK", "RELEASE_LOCK"}
	if !slices.Equal(rec.ops, wantRollbackOrder) {
		t.Fatalf("unexpected ConnExecutor rollback op order: got %v, want %v", rec.ops, wantRollbackOrder)
	}

	// 3. Failed RELEASE_LOCK closes underlying connection so locked session is not returned to pool
	rec.releaseResp = 0
	rec.ops = nil
	closedBefore := rec.connClosed
	conn2, err2 := db.Conn(context.Background())
	if err2 != nil {
		t.Fatal(err2)
	}
	connExec2 := &ConnExecutor{executeContetxt: context.Background(), dbConnPtr: conn2}
	if bErr := connExec2.BeginTransaction(); bErr != nil {
		t.Fatalf("BeginTransaction failed: %v", bErr)
	}
	if lErr := connExec2.AcquireTransactionLock("booking:room:3"); lErr != nil {
		t.Fatalf("AcquireTransactionLock failed: %v", lErr)
	}
	if cErr := connExec2.CommitTransaction(); cErr != nil {
		t.Fatalf("CommitTransaction failed: %v", cErr)
	}
	if rec.connClosed <= closedBefore {
		t.Fatalf("expected failed RELEASE_LOCK to force-close driver connection (closed before=%d after=%d)", closedBefore, rec.connClosed)
	}
}
