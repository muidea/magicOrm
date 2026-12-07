package orm

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/muidea/magicOrm/internal/database"
)

type statsPoolStub struct {
	database.Pool
	stats database.PoolStats
}

func (s *statsPoolStub) GetStats() database.PoolStats {
	return s.stats
}

func TestLogPoolStatsOnlyLogsOnWaitCountIncreaseOrForce(t *testing.T) {
	origLogger := slog.Default()
	defer slog.SetDefault(origLogger)

	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	const owner = "pool-stats-log-test-owner"
	defer name2LastPoolStats.Delete(owner)

	pool := &statsPoolStub{
		stats: database.PoolStats{
			MaxOpenConnections: 10,
			OpenConnections:    4,
			InUse:              1,
			Idle:               3,
			WaitCount:          1,
			WaitDuration:       5 * time.Millisecond,
		},
	}

	// First observation logs once.
	logPoolStats(owner, "acquire_executor", pool, false)
	if count := strings.Count(buf.String(), "ORM pool stats"); count != 1 {
		t.Fatalf("expected 1 initial log, got %d: %s", count, buf.String())
	}

	// Subsequent calls with WaitCount unchanged (even with WaitCount > 0) must not log.
	buf.Reset()
	logPoolStats(owner, "acquire_executor", pool, false)
	logPoolStats(owner, "acquire_executor", pool, false)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 logs when WaitCount is unchanged, got: %s", buf.String())
	}

	// WaitCount increment triggers one log.
	pool.stats.WaitCount = 2
	pool.stats.WaitDuration = 9 * time.Millisecond
	logPoolStats(owner, "acquire_executor", pool, false)
	if count := strings.Count(buf.String(), "ORM pool stats"); count != 1 {
		t.Fatalf("expected 1 log when WaitCount increases, got %d: %s", count, buf.String())
	}
}
