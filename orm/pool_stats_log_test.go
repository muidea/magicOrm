package orm

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muidea/magicOrm/internal/database"
)

type statsPoolStub struct {
	database.Pool
	mu    sync.Mutex
	stats database.PoolStats
}

func (s *statsPoolStub) GetStats() database.PoolStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

func TestLogPoolStatsOnlyLogsOnWaitCountIncreaseOrForce(t *testing.T) {
	origLogger := slog.Default()
	defer slog.SetDefault(origLogger)

	origNow := poolStatsNow
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	poolStatsNow = func() time.Time { return now }
	t.Cleanup(func() { poolStatsNow = origNow })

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

	// Subsequent calls with WaitCount unchanged (even after throttle interval) must not log.
	buf.Reset()
	now = now.Add(poolStatsThrottleInterval)
	logPoolStats(owner, "acquire_executor", pool, false)
	logPoolStats(owner, "acquire_executor", pool, false)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 logs when WaitCount is unchanged, got: %s", buf.String())
	}

	// Reset clock within throttle window relative to lastLoggedAt (which was initial T0),
	// or emit once at +15s and then test WaitCount increment inside the new window.
	pool.stats.WaitCount = 2
	pool.stats.WaitDuration = 9 * time.Millisecond
	logPoolStats(owner, "acquire_executor", pool, false)
	if count := strings.Count(buf.String(), "ORM pool stats"); count != 1 {
		t.Fatalf("expected 1 log once WaitCount increases after interval, got %d: %s", count, buf.String())
	}

	// WaitCount increment immediately within the new throttle interval must be suppressed.
	buf.Reset()
	now = now.Add(poolStatsThrottleInterval - time.Second)
	pool.stats.WaitCount = 3
	pool.stats.WaitDuration = 10 * time.Millisecond
	logPoolStats(owner, "acquire_executor", pool, false)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 logs for WaitCount increment inside throttle window, got: %s", buf.String())
	}

	// Once throttle interval elapses after lastLoggedAt, WaitCount increment emits once with latest stats.
	now = now.Add(time.Second)
	pool.stats.WaitCount = 4
	pool.stats.WaitDuration = 12 * time.Millisecond
	logPoolStats(owner, "acquire_executor", pool, false)
	if count := strings.Count(buf.String(), "ORM pool stats"); count != 1 {
		t.Fatalf("expected 1 log after throttle interval, got %d: %s", count, buf.String())
	}
	if !strings.Contains(buf.String(), "wait_count=4") {
		t.Fatalf("expected latest wait_count=4 in log, got: %s", buf.String())
	}

	// MaxOpenConnections change and force=true bypass throttle interval.
	buf.Reset()
	pool.stats.MaxOpenConnections = 32
	logPoolStats(owner, "acquire_executor", pool, false)
	if count := strings.Count(buf.String(), "ORM pool stats"); count != 1 {
		t.Fatalf("expected 1 immediate log when MaxOpenConnections changes, got %d: %s", count, buf.String())
	}

	buf.Reset()
	logPoolStats(owner, "reuse_pool", pool, true)
	if count := strings.Count(buf.String(), "ORM pool stats"); count != 1 {
		t.Fatalf("expected 1 immediate log when force=true, got %d: %s", count, buf.String())
	}
}

func TestLogPoolStatsConcurrent(t *testing.T) {
	origLogger := slog.Default()
	defer slog.SetDefault(origLogger)
	slog.SetDefault(slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError})))

	const owner = "pool-stats-log-concurrent-owner"
	defer name2LastPoolStats.Delete(owner)

	pool := &statsPoolStub{
		stats: database.PoolStats{
			MaxOpenConnections: 10,
			WaitCount:          1,
		},
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				pool.mu.Lock()
				pool.stats.WaitCount = int64(id*50 + i + 1)
				pool.mu.Unlock()
				logPoolStats(owner, "acquire_executor", pool, false)
			}
		}(g)
	}
	wg.Wait()
}
