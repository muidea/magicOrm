package postgres

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/lib/pq"
	cd "github.com/muidea/magicCommon/def"
)

type capturedLog struct {
	level slog.Level
	msg   string
}

type captureSlogHandler struct {
	mu      *sync.Mutex
	records *[]capturedLog
}

func (h *captureSlogHandler) Enabled(_ context.Context, _ slog.Level) bool {
	return true
}

func (h *captureSlogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, capturedLog{level: r.Level, msg: r.Message})
	return nil
}

func (h *captureSlogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureSlogHandler) WithGroup(_ string) slog.Handler      { return h }

func TestLogExecutionFailureDowngradesSerializationConflicts(t *testing.T) {
	var mu sync.Mutex
	var records []capturedLog
	orig := slog.Default()
	slog.SetDefault(slog.New(&captureSlogHandler{mu: &mu, records: &records}))
	t.Cleanup(func() {
		slog.SetDefault(orig)
	})

	cases := []struct {
		name      string
		err       *cd.Error
		wantLevel slog.Level
	}{
		{
			name:      "40001 serialization failure logs debug",
			err:       databaseError(&pq.Error{Code: "40001", Message: "could not serialize access due to read/write dependencies among transactions"}),
			wantLevel: slog.LevelDebug,
		},
		{
			name:      "40P01 deadlock detected logs debug",
			err:       databaseError(&pq.Error{Code: "40P01", Message: "deadlock detected"}),
			wantLevel: slog.LevelDebug,
		},
		{
			name:      "53300 too many connections logs error",
			err:       databaseError(&pq.Error{Code: "53300", Message: "too many connections"}),
			wantLevel: slog.LevelError,
		},
	}

	for _, tc := range cases {
		records = nil
		logExecutionFailure(tc.err, "Execute failed", "error", tc.err.Error())
		if len(records) != 1 || records[0].level != tc.wantLevel {
			t.Fatalf("%s: got records=%+v want single level=%v", tc.name, records, tc.wantLevel)
		}
	}
}
