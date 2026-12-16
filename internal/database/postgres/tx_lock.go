package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"strings"

	cd "github.com/muidea/magicCommon/def"
)

func advisoryLockID(key string) int64 {
	sum := sha256.Sum256([]byte(key))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

func acquirePostgresTransactionLock(ctx context.Context, tx *sql.Tx, released bool, txAbortErr **cd.Error, rollbackOnly *bool, key string) *cd.Error {
	if strings.TrimSpace(key) == "" {
		return cd.NewError(cd.IllegalParam, "transaction lock key must not be empty")
	}
	if released || (rollbackOnly != nil && *rollbackOnly) {
		var latched *cd.Error
		if txAbortErr != nil {
			latched = *txAbortErr
		}
		return rollbackOnlyError(released, latched)
	}
	if tx == nil {
		return cd.NewError(cd.InvalidOperation, "transaction lock requires an active transaction")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return cd.NewError(cd.InvalidOperation, "transaction lock was canceled")
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", advisoryLockID(key)); err != nil {
		return resolveTxError(txAbortErr, rollbackOnly, err)
	}
	return nil
}

func (s *ConnExecutor) AcquireTransactionLock(key string) *cd.Error {
	return acquirePostgresTransactionLock(s.executeContetxt, s.dbTx, s.released, &s.txAbortErr, &s.dbRollbackOnly, key)
}

func (s *HostExecutor) AcquireTransactionLock(key string) *cd.Error {
	return acquirePostgresTransactionLock(s.executeContetxt, s.dbTx, s.released, &s.txAbortErr, &s.dbRollbackOnly, key)
}
