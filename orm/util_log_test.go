package orm

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	cd "github.com/muidea/magicCommon/def"
)

type capturedOrmLog struct {
	level slog.Level
	msg   string
}

type captureOrmSlogHandler struct {
	mu      *sync.Mutex
	records *[]capturedOrmLog
}

func (h *captureOrmSlogHandler) Enabled(_ context.Context, _ slog.Level) bool {
	return true
}

func (h *captureOrmSlogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, capturedOrmLog{level: r.Level, msg: r.Message})
	return nil
}

func (h *captureOrmSlogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureOrmSlogHandler) WithGroup(_ string) slog.Handler      { return h }

func TestLogOrmErrorLevels(t *testing.T) {
	var mu sync.Mutex
	var records []capturedOrmLog
	orig := slog.Default()
	slog.SetDefault(slog.New(&captureOrmSlogHandler{mu: &mu, records: &records}))
	t.Cleanup(func() {
		slog.SetDefault(orig)
	})

	logOrmError(cd.NewError(cd.VersionConflict, "could not serialize access"), "Update failed")
	logOrmError(cd.NewError(cd.Unexpected, "connection reset"), "Update failed")

	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %+v", records)
	}
	if records[0].level != slog.LevelDebug {
		t.Fatalf("expected VersionConflict at Debug, got %v", records[0].level)
	}
	if records[1].level != slog.LevelError {
		t.Fatalf("expected Unexpected at Error, got %v", records[1].level)
	}
}
