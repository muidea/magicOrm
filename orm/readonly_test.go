package orm

import (
	"testing"

	cd "github.com/muidea/magicCommon/def"
)

type readOnlyORMExecutor struct {
	fakeExecutor
	readOnlyCalls int
	err           *cd.Error
}

func (s *readOnlyORMExecutor) BeginReadOnlyTransaction() *cd.Error {
	s.readOnlyCalls++
	return s.err
}

type readOnlyFallbackStub struct {
	Orm
	txCalls int
}

func (s *readOnlyFallbackStub) BeginTransaction() *cd.Error {
	s.txCalls++
	return nil
}

func TestReadOnlyTransactionCapabilityAndFallback(t *testing.T) {
	for _, handler := range []Orm{nil, (*impl)(nil), &impl{}} {
		if BeginReadOnlyTransaction(handler) == nil {
			t.Fatal("nil handler or missing executor accepted")
		}
	}

	// Custom Orm stub without BeginReadOnlyTransaction falls back cleanly to BeginTransaction.
	stub := &readOnlyFallbackStub{}
	if err := BeginReadOnlyTransaction(stub); err != nil || stub.txCalls != 1 {
		t.Fatalf("expected BeginTransaction fallback, got err=%v calls=%d", err, stub.txCalls)
	}

	// impl without ReadOnlyTransactionExecutor falls back to executor.BeginTransaction().
	basicExec := &fakeExecutor{}
	if err := BeginReadOnlyTransaction(&impl{executor: basicExec}); err != nil {
		t.Fatalf("expected fakeExecutor BeginTransaction fallback, got %v", err)
	}

	// impl with ReadOnlyTransactionExecutor calls BeginReadOnlyTransaction().
	roExec := &readOnlyORMExecutor{}
	handler := &impl{executor: roExec}
	if err := BeginReadOnlyTransaction(handler); err != nil || roExec.readOnlyCalls != 1 {
		t.Fatalf("expected ReadOnlyTransactionExecutor invocation, got err=%v calls=%d", err, roExec.readOnlyCalls)
	}
	roExec.err = cd.NewError(cd.InvalidOperation, "begin rejected")
	if err := BeginReadOnlyTransaction(handler); err != roExec.err || roExec.readOnlyCalls != 2 {
		t.Fatalf("expected error propagation without retry, got err=%v calls=%d", err, roExec.readOnlyCalls)
	}
}
