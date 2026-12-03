package orm

import (
	"strings"

	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicOrm/internal/database"
)

// AcquireTransactionLock acquires a transaction-scoped advisory mutex keyed by
// an opaque string without embedding platform policy. Callers must already be
// inside an active transaction.
func AcquireTransactionLock(handler Orm, key string) *cd.Error {
	capability, ok := handler.(interface {
		AcquireTransactionLock(string) *cd.Error
	})
	if !ok || capability == nil {
		return cd.NewError(cd.InvalidOperation, "ORM does not support transaction advisory locks")
	}
	return capability.AcquireTransactionLock(key)
}

func (s *impl) AcquireTransactionLock(key string) *cd.Error {
	if s == nil || s.executor == nil {
		return cd.NewError(cd.InvalidOperation, "transaction lock requires an executor")
	}
	if err := s.checkContext(); err != nil {
		return err
	}
	if strings.TrimSpace(key) == "" {
		return cd.NewError(cd.IllegalParam, "transaction lock key must not be empty")
	}
	executor, ok := s.executor.(database.TransactionLockExecutor)
	if !ok {
		return cd.NewError(cd.InvalidOperation, "executor does not support transaction advisory locks")
	}
	return executor.AcquireTransactionLock(key)
}
