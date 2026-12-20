package postgres

import (
	"database/sql"
	"errors"
	"log/slog"

	"github.com/lib/pq"
	cd "github.com/muidea/magicCommon/def"
)

func logExecutionFailure(err *cd.Error, msg string, args ...any) {
	if err != nil && err.Code == cd.VersionConflict {
		slog.Debug(msg, args...)
		return
	}
	slog.Error(msg, args...)
}

// databaseError classifies confirmed constraint/transaction conflicts without
// retrying them. Connection loss and unknown outcomes remain unexpected; only
// the operation owner can decide what a safe recovery query means.
func databaseError(err error) *cd.Error {
	if err == nil {
		return nil
	}
	var driverErr *pq.Error
	if errors.As(err, &driverErr) {
		switch driverErr.Code {
		case "23505":
			return cd.NewError(cd.Duplicated, err.Error())
		case "40001", "40P01":
			return cd.NewError(cd.VersionConflict, err.Error())
		}
	}
	return cd.NewError(cd.Unexpected, err.Error())
}

func isFailedTransactionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, pq.ErrInFailedTransaction) {
		return true
	}
	var driverErr *pq.Error
	return errors.As(err, &driverErr) && driverErr.Code == "25P02"
}

func isNoRowsError(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

func resolveTxError(latched **cd.Error, rollbackOnly *bool, rawErr error) *cd.Error {
	if rawErr == nil {
		return nil
	}
	dbErr := databaseError(rawErr)
	*rollbackOnly = true
	if isFailedTransactionError(rawErr) && *latched != nil {
		return *latched
	}
	if *latched == nil {
		*latched = dbErr
	}
	return dbErr
}

func latchRowsError(hasTx bool, rowsError, txAbortErr **cd.Error, rollbackOnly *bool, rawErr error) {
	if rawErr == nil {
		return
	}
	if hasTx {
		*rowsError = resolveTxError(txAbortErr, rollbackOnly, rawErr)
		return
	}
	*rowsError = databaseError(rawErr)
}

func rollbackOnlyError(released bool, txAbortErr *cd.Error) *cd.Error {
	if !released && txAbortErr != nil {
		return txAbortErr
	}
	return cd.NewError(cd.InvalidOperation, "executor is unavailable or transaction is rollback-only")
}
