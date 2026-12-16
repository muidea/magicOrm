package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicOrm/internal/metrics/metricsdb"
	metrics "github.com/muidea/magicOrm/internal/metrics/shared"
	"github.com/stretchr/testify/assert"
)

func TestRecordDatabaseQuery(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	RecordDatabaseQuery(DatabasePostgreSQL, "SELECT * FROM users", 25*time.Millisecond, nil)
	RecordDatabaseQuery(DatabasePostgreSQL, "WITH cte AS (SELECT 1) SELECT * FROM users", 30*time.Millisecond, cd.NewError(cd.Unexpected, errors.New("connection reset").Error()))

	assert.Equal(t, int64(1), collector.GetQueryCounters()[metrics.BuildKey(DatabasePostgreSQL, "select", "success")])
	assert.Equal(t, int64(1), collector.GetQueryCounters()[metrics.BuildKey(DatabasePostgreSQL, "select", "error")])
	assert.Equal(t, int64(1), collector.GetErrorCounters()[metrics.BuildKey(DatabasePostgreSQL, "select", string(metrics.ErrorTypeConnection))])
}

func TestRecordDatabaseQueryTreatsTypedNilErrorAsSuccess(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	var typedNilErr *cd.Error
	RecordDatabaseQuery(DatabasePostgreSQL, "SELECT * FROM users", 25*time.Millisecond, typedNilErr)

	assert.Equal(t, int64(1), collector.GetQueryCounters()[metrics.BuildKey(DatabasePostgreSQL, "select", "success")])
	assert.Empty(t, collector.GetErrorCounters())
}

func TestRecordDatabaseExecution(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	RecordDatabaseExecution(DatabaseMySQL, "INSERT INTO users(name) VALUES(?)", true)
	RecordDatabaseExecution(DatabaseMySQL, "ALTER TABLE users ADD COLUMN age INT", false)

	assert.Equal(t, int64(1), collector.GetExecutionCounters()[metrics.BuildKey(DatabaseMySQL, "insert", "success")])
	assert.Equal(t, int64(1), collector.GetExecutionCounters()[metrics.BuildKey(DatabaseMySQL, "alter", "error")])
}

func TestUpdateDatabaseConnectionStats(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	dbHandle := &sql.DB{}
	UpdateDatabaseConnectionStats(DatabasePostgreSQL, dbHandle)

	stats := collector.GetConnectionStats()
	assert.Equal(t, int64(0), stats[metrics.BuildKey(DatabasePostgreSQL, "active")])
	assert.Equal(t, int64(0), stats[metrics.BuildKey(DatabasePostgreSQL, "idle")])
	assert.Equal(t, int64(0), stats[metrics.BuildKey(DatabasePostgreSQL, "open")])
	assert.Equal(t, int64(0), stats[metrics.BuildKey(DatabasePostgreSQL, "max")])
}

func TestRecordDatabaseTransaction(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	RecordDatabaseTransaction(DatabasePostgreSQL, "begin", true)
	RecordDatabaseTransaction(DatabasePostgreSQL, "rollback", false)

	assert.Equal(t, int64(1), collector.GetTransactionCounters()[metrics.BuildKey(DatabasePostgreSQL, "begin", "success")])
	assert.Equal(t, int64(1), collector.GetTransactionCounters()[metrics.BuildKey(DatabasePostgreSQL, "rollback", "error")])
}

func TestNormalizeDatabaseOperation(t *testing.T) {
	tests := []struct {
		name     string
		sqlText  string
		fallback string
		want     string
	}{
		{name: "blank sql", sqlText: "   ", fallback: "query", want: "query"},
		{name: "leading whitespace", sqlText: "\n\t  select * FROM users", fallback: "query", want: "select"},
		{name: "simple select", sqlText: "SELECT * FROM users", fallback: "query", want: "select"},
		{name: "mixed case update", sqlText: "UpDaTe users SET name = $1", fallback: "execute", want: "update"},
		{name: "uppercase ddl", sqlText: "ALTER TABLE users ADD COLUMN age INT", fallback: "execute", want: "alter"},
		{name: "cte select", sqlText: "WITH cte AS (SELECT 1) SELECT * FROM users", fallback: "query", want: "select"},
		{name: "cte column list select", sqlText: "WITH cte(a, b) AS (SELECT 1, 2) SELECT * FROM cte", fallback: "query", want: "select"},
		{name: "cte column list materialized insert", sqlText: "WITH RECURSIVE c1(a) AS MATERIALIZED (SELECT 1), c2(b) AS NOT MATERIALIZED (SELECT 2) INSERT INTO t SELECT * FROM c2", fallback: "execute", want: "insert"},
		{name: "cte update", sqlText: "  with cte as (select 1) DELETE FROM users", fallback: "execute", want: "delete"},
		{name: "unknown statement", sqlText: "VACUUM users", fallback: "execute", want: "execute"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeDatabaseOperation(tt.sqlText, tt.fallback))
		})
	}
}

func TestDatabaseMetricHelpersWithoutCollector(t *testing.T) {
	// A fresh process exercises startup before metric registration without a
	// production setter for test state. Other tests may register collectors.
	if os.Getenv("MAGICORM_METRICS_UNREGISTERED_TEST") != "Database" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDatabaseMetricHelpersWithoutCollector$")
		cmd.Env = append(os.Environ(), "MAGICORM_METRICS_UNREGISTERED_TEST=Database")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("unregistered metrics: %v\n%s", err, output)
		}
		return
	}
	if metricsdb.GetDatabaseMetricsCollector() != nil {
		t.Fatal("collector registered before startup check")
	}

	RecordDatabaseQuery(DatabasePostgreSQL, "SELECT 1", 0, nil)
	RecordDatabaseExecution(DatabaseMySQL, "INSERT INTO users(id) VALUES(1)", true)
	RecordDatabaseTransaction(DatabasePostgreSQL, "begin", true)
	UpdateDatabaseConnectionStats(DatabasePostgreSQL, nil)
}

func TestNormalizeDatabaseOperationZeroAllocs(t *testing.T) {
	allocs := testing.AllocsPerRun(200, func() {
		if op := normalizeDatabaseOperation("WITH cte AS (SELECT 1) SELECT * FROM users WHERE id IN ($1, $2, $3)", "query"); op != "select" {
			t.Fatalf("unexpected op %q", op)
		}
	})
	assert.Zero(t, allocs)
}

type noopConnector struct{}

func (noopConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("unused")
}

func (noopConnector) Driver() driver.Driver { return nil }

func TestUpdateAndRemoveDatabaseConnectionStatsAggregatesMultiplePools(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	connectionStatsMu.Lock()
	databasePoolStats = make(map[string]map[*sql.DB]connectionStatsSnapshot)
	lastAggregatedStats = make(map[string]connectionStatsSnapshot)
	connectionStatsMu.Unlock()

	db1 := sql.OpenDB(noopConnector{})
	defer db1.Close()
	db1.SetMaxOpenConns(10)

	db2 := sql.OpenDB(noopConnector{})
	defer db2.Close()
	db2.SetMaxOpenConns(15)

	UpdateDatabaseConnectionStats(DatabasePostgreSQL, db1)
	stats := collector.GetConnectionStats()
	assert.Equal(t, int64(10), stats[metrics.BuildKey(DatabasePostgreSQL, "max")])

	UpdateDatabaseConnectionStats(DatabasePostgreSQL, db2)
	stats = collector.GetConnectionStats()
	assert.Equal(t, int64(25), stats[metrics.BuildKey(DatabasePostgreSQL, "max")])

	RemoveDatabaseConnectionStats(DatabasePostgreSQL, db1)
	stats = collector.GetConnectionStats()
	assert.Equal(t, int64(15), stats[metrics.BuildKey(DatabasePostgreSQL, "max")])

	RemoveDatabaseConnectionStats(DatabasePostgreSQL, db2)
	stats = collector.GetConnectionStats()
	assert.Equal(t, int64(0), stats[metrics.BuildKey(DatabasePostgreSQL, "max")])
}

func TestConcurrentUpdateAndRemoveDatabaseConnectionStatsOrder(t *testing.T) {
	metricsdb.RegisterDatabaseMetrics()
	collector := metricsdb.GetDatabaseMetricsCollector()

	connectionStatsMu.Lock()
	databasePoolStats = make(map[string]map[*sql.DB]connectionStatsSnapshot)
	lastAggregatedStats = make(map[string]connectionStatsSnapshot)
	connectionStatsMu.Unlock()

	persistentDB := sql.OpenDB(noopConnector{})
	defer persistentDB.Close()
	persistentDB.SetMaxOpenConns(7)

	const workers = 16
	ephemeral := make([]*sql.DB, workers)
	for i := 0; i < workers; i++ {
		db := sql.OpenDB(noopConnector{})
		db.SetMaxOpenConns(5)
		ephemeral[i] = db
		defer db.Close()
	}

	var wg sync.WaitGroup
	wg.Add(workers + 1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			UpdateDatabaseConnectionStats(DatabasePostgreSQL, persistentDB)
		}
	}()
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			for r := 0; r < 20; r++ {
				UpdateDatabaseConnectionStats(DatabasePostgreSQL, ephemeral[idx])
				RemoveDatabaseConnectionStats(DatabasePostgreSQL, ephemeral[idx])
			}
		}(i)
	}
	wg.Wait()

	// Final publish with all ephemeral pools removed must equal persistentDB alone.
	UpdateDatabaseConnectionStats(DatabasePostgreSQL, persistentDB)
	stats := collector.GetConnectionStats()
	assert.Equal(t, int64(7), stats[metrics.BuildKey(DatabasePostgreSQL, "max")])
}
