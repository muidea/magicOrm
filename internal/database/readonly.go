package database

import cd "github.com/muidea/magicCommon/def"

// ReadOnlyTransactionExecutor 在首个读取之前建立只读事务。
type ReadOnlyTransactionExecutor interface {
	BeginReadOnlyTransaction() *cd.Error
}
