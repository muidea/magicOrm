package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"io"
	"strings"
	"time"

	cd "github.com/muidea/magicCommon/def"
)

func mysqlLockName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func acquireMySQLTransactionLock(ctx context.Context, tx *sql.Tx, released, rollbackOnly bool, key string) (string, *cd.Error) {
	if strings.TrimSpace(key) == "" {
		return "", cd.NewError(cd.IllegalParam, "transaction lock key must not be empty")
	}
	if released || rollbackOnly || tx == nil {
		return "", cd.NewError(cd.InvalidOperation, "transaction lock requires an active transaction")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", cd.NewError(cd.InvalidOperation, "transaction lock was canceled")
	}
	lockName := mysqlLockName(key)
	var acquired sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT GET_LOCK(?, 10)", lockName).Scan(&acquired); err != nil {
		return "", databaseError(err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		return "", cd.NewError(cd.Timeout, "failed to acquire MySQL transaction lock")
	}
	return lockName, nil
}

func releaseMySQLConnLocks(conn *sql.Conn, lockNames []string) bool {
	if conn == nil || len(lockNames) == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	allReleased := true
	for i := len(lockNames) - 1; i >= 0; i-- {
		var released sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockNames[i]).Scan(&released); err != nil || !released.Valid || released.Int64 != 1 {
			allReleased = false
		}
	}
	if !allReleased {
		// Force-close the driver session so MySQL drops any un-released session locks
		// instead of returning a locked session to the pool.
		_ = conn.Raw(func(driverConn any) error {
			if closer, ok := driverConn.(io.Closer); ok {
				_ = closer.Close()
			}
			return driver.ErrBadConn
		})
	}
	return allReleased
}

func (s *ConnExecutor) AcquireTransactionLock(key string) *cd.Error {
	lockName, err := acquireMySQLTransactionLock(s.executeContetxt, s.dbTx, s.released, s.dbRollbackOnly, key)
	if err != nil {
		return err
	}
	s.txLockNames = append(s.txLockNames, lockName)
	return nil
}

func (s *HostExecutor) AcquireTransactionLock(key string) *cd.Error {
	lockName, err := acquireMySQLTransactionLock(s.executeContetxt, s.dbTx, s.released, s.dbRollbackOnly, key)
	if err != nil {
		return err
	}
	s.txLockNames = append(s.txLockNames, lockName)
	return nil
}
