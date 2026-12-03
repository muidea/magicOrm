package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"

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

func releaseMySQLTransactionLocks(ctx context.Context, tx *sql.Tx, lockNames []string) {
	if tx == nil || len(lockNames) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for i := len(lockNames) - 1; i >= 0; i-- {
		var released sql.NullInt64
		_ = tx.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockNames[i]).Scan(&released)
	}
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
