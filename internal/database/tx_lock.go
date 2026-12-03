package database

import cd "github.com/muidea/magicCommon/def"

// TransactionLockExecutor provides a transaction-scoped advisory mutex lock
// keyed by an opaque string without embedding platform domain policy.
type TransactionLockExecutor interface {
	AcquireTransactionLock(key string) *cd.Error
}
