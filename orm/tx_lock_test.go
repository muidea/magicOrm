package orm

import (
	"context"
	"testing"

	cd "github.com/muidea/magicCommon/def"
)

type fakeTxLockExecutor struct {
	fakeExecutor
	txActive bool
	locks    []string
	lockErr  *cd.Error
}

func (s *fakeTxLockExecutor) AcquireTransactionLock(key string) *cd.Error {
	if !s.txActive {
		return cd.NewError(cd.InvalidOperation, "transaction lock requires an active transaction")
	}
	if s.lockErr != nil {
		return s.lockErr
	}
	s.locks = append(s.locks, key)
	return nil
}

type fakeUnsupportedORM struct {
	Orm
}

func TestAcquireTransactionLock(t *testing.T) {
	t.Run("rejects handler without capability", func(t *testing.T) {
		err := AcquireTransactionLock(&fakeUnsupportedORM{}, "k1")
		if err == nil || err.Code != cd.InvalidOperation {
			t.Fatalf("expected InvalidOperation, got %v", err)
		}
	})

	t.Run("rejects empty key and canceled context", func(t *testing.T) {
		exec := &fakeTxLockExecutor{txActive: true}
		runner := &impl{context: context.Background(), executor: exec}
		if err := AcquireTransactionLock(runner, "   "); err == nil || err.Code != cd.IllegalParam {
			t.Fatalf("expected IllegalParam for empty key, got %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		canceledRunner := &impl{context: ctx, executor: exec}
		if err := AcquireTransactionLock(canceledRunner, "k1"); err == nil {
			t.Fatal("expected error on canceled context")
		}
	})

	t.Run("rejects executor lacking TransactionLockExecutor", func(t *testing.T) {
		runner := &impl{context: context.Background(), executor: &fakeExecutor{}}
		err := AcquireTransactionLock(runner, "k1")
		if err == nil || err.Code != cd.InvalidOperation {
			t.Fatalf("expected InvalidOperation, got %v", err)
		}
	})

	t.Run("requires active tx and delegates lock keys in order", func(t *testing.T) {
		exec := &fakeTxLockExecutor{txActive: false}
		runner := &impl{context: context.Background(), executor: exec}
		if err := AcquireTransactionLock(runner, "room:1"); err == nil || err.Code != cd.InvalidOperation {
			t.Fatalf("expected inactive tx error, got %v", err)
		}

		exec.txActive = true
		if err := AcquireTransactionLock(runner, "room:1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := AcquireTransactionLock(runner, "room:2"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(exec.locks) != 2 || exec.locks[0] != "room:1" || exec.locks[1] != "room:2" {
			t.Fatalf("unexpected acquired locks: %#v", exec.locks)
		}
	})
}
