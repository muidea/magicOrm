package orm

import (
	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicOrm/internal/database"
)

// BeginReadOnlyTransaction opens a read-only database transaction when supported
// by the executor, falling back to BeginTransaction for custom stubs without
// ReadOnlyTransactionExecutor.
func BeginReadOnlyTransaction(handler Orm) *cd.Error {
	if handler == nil {
		return cd.NewError(cd.InvalidOperation, "read-only transaction requires an ORM handler")
	}
	if capability, ok := handler.(interface{ BeginReadOnlyTransaction() *cd.Error }); ok && capability != nil {
		return capability.BeginReadOnlyTransaction()
	}
	return handler.BeginTransaction()
}

func (s *impl) BeginReadOnlyTransaction() *cd.Error {
	if s == nil || s.executor == nil {
		return cd.NewError(cd.InvalidOperation, "read-only transaction requires an executor")
	}
	if executor, ok := s.executor.(database.ReadOnlyTransactionExecutor); ok {
		return executor.BeginReadOnlyTransaction()
	}
	return s.executor.BeginTransaction()
}
