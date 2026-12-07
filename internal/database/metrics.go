package database

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicCommon/foundation/profiling"
	"github.com/muidea/magicOrm/internal/metrics/metricsdb"
)

const (
	DatabasePostgreSQL = "postgresql"
	DatabaseMySQL      = "mysql"
)

type connectionStatsSnapshot struct {
	active int64
	idle   int64
	open   int64
	max    int64
}

var (
	connectionStatsMu        sync.Mutex
	databasePoolStats        = make(map[string]map[*sql.DB]connectionStatsSnapshot)
	lastAggregatedStats      = make(map[string]connectionStatsSnapshot)
	normalizedOperationCache sync.Map
)

func RecordDatabaseQuery(databaseName string, sqlText string, duration time.Duration, err *cd.Error) {
	if profiling.Enabled() {
		profiling.Record("sql-query", databaseName+":"+normalizeDatabaseOperation(sqlText, "query"), duration, err != nil)
	}
	collector := metricsdb.GetDatabaseMetricsCollector()
	if collector == nil {
		return
	}

	collector.RecordQuery(databaseName, cachedDatabaseOperation(sqlText, "query"), duration, cd.ToStdError(err))
}

func RecordDatabaseExecution(databaseName string, sqlText string, success bool, durations ...time.Duration) {
	var duration time.Duration
	if len(durations) > 0 {
		duration = durations[0]
	}
	if profiling.Enabled() {
		profiling.Record("sql-execute", databaseName+":"+normalizeDatabaseOperation(sqlText, "execute"), duration, !success)
	}
	collector := metricsdb.GetDatabaseMetricsCollector()
	if collector == nil {
		return
	}

	collector.RecordExecution(databaseName, cachedDatabaseOperation(sqlText, "execute"), success)
}

func RecordDatabaseTransaction(databaseName string, txType string, success bool) {
	profiling.Record("transaction", databaseName+":"+txType, 0, !success)
	collector := metricsdb.GetDatabaseMetricsCollector()
	if collector == nil {
		return
	}

	collector.RecordTransaction(databaseName, txType, success)
}

func aggregateConnectionStatsLocked(databaseName string) connectionStatsSnapshot {
	var agg connectionStatsSnapshot
	for _, snap := range databasePoolStats[databaseName] {
		agg.active += snap.active
		agg.idle += snap.idle
		agg.open += snap.open
		agg.max += snap.max
	}
	return agg
}

func UpdateDatabaseConnectionStats(databaseName string, dbHandle *sql.DB) {
	collector := metricsdb.GetDatabaseMetricsCollector()
	if collector == nil || dbHandle == nil {
		return
	}

	stats := dbHandle.Stats()
	current := connectionStatsSnapshot{
		active: int64(stats.InUse),
		idle:   int64(stats.Idle),
		open:   int64(stats.OpenConnections),
		max:    int64(stats.MaxOpenConnections),
	}

	connectionStatsMu.Lock()
	defer connectionStatsMu.Unlock()
	pools := databasePoolStats[databaseName]
	if pools == nil {
		pools = make(map[*sql.DB]connectionStatsSnapshot)
		databasePoolStats[databaseName] = pools
	}
	pools[dbHandle] = current
	agg := aggregateConnectionStatsLocked(databaseName)
	if prev, ok := lastAggregatedStats[databaseName]; ok && prev == agg {
		return
	}
	lastAggregatedStats[databaseName] = agg

	// Publish inside connectionStatsMu so concurrent updates never reorder snapshots.
	collector.UpdateConnectionStats(databaseName, "active", agg.active)
	collector.UpdateConnectionStats(databaseName, "idle", agg.idle)
	collector.UpdateConnectionStats(databaseName, "open", agg.open)
	collector.UpdateConnectionStats(databaseName, "max", agg.max)
}

// RemoveDatabaseConnectionStats removes a closed pool handle and republishes the aggregate.
func RemoveDatabaseConnectionStats(databaseName string, dbHandle *sql.DB) {
	if dbHandle == nil {
		return
	}

	collector := metricsdb.GetDatabaseMetricsCollector()

	connectionStatsMu.Lock()
	defer connectionStatsMu.Unlock()
	pools := databasePoolStats[databaseName]
	if pools != nil {
		delete(pools, dbHandle)
		if len(pools) == 0 {
			delete(databasePoolStats, databaseName)
		}
	}
	agg := aggregateConnectionStatsLocked(databaseName)
	prev, ok := lastAggregatedStats[databaseName]
	if ok && prev == agg {
		return
	}
	lastAggregatedStats[databaseName] = agg

	if collector == nil {
		return
	}
	collector.UpdateConnectionStats(databaseName, "active", agg.active)
	collector.UpdateConnectionStats(databaseName, "idle", agg.idle)
	collector.UpdateConnectionStats(databaseName, "open", agg.open)
	collector.UpdateConnectionStats(databaseName, "max", agg.max)
}

func normalizeDatabaseOperation(sqlText string, fallback string) string {
	sqlText = strings.TrimSpace(strings.ToLower(sqlText))
	if sqlText == "" {
		return fallback
	}

	if strings.HasPrefix(sqlText, "with ") {
		if idx := strings.LastIndex(sqlText, ")"); idx >= 0 && idx+1 < len(sqlText) {
			remaining := strings.TrimSpace(sqlText[idx+1:])
			if remaining != "" {
				sqlText = remaining
			}
		}
	}

	fields := strings.Fields(sqlText)
	if len(fields) == 0 {
		return fallback
	}

	switch fields[0] {
	case "select", "insert", "update", "delete", "create", "drop", "alter", "truncate", "replace", "show", "describe", "explain":
		return fields[0]
	default:
		return fallback
	}
}

func cachedDatabaseOperation(sqlText string, fallback string) string {
	if sqlText == "" {
		return fallback
	}

	cacheKey := fallback + "\x00" + sqlText
	if op, ok := normalizedOperationCache.Load(cacheKey); ok {
		return op.(string)
	}

	op := normalizeDatabaseOperation(sqlText, fallback)
	normalizedOperationCache.Store(cacheKey, op)
	return op
}

// AcquireConnection measures sql.DB.Conn, including pool waiting and any new
// connection establishment. It is not a pure pool-wait timer. Labels contain
// only the database engine; tenant names, DSNs and credentials are excluded.
func AcquireConnection(ctx context.Context, db *sql.DB, engine string) (*sql.Conn, error) {
	if !profiling.Enabled() {
		return db.Conn(ctx)
	}
	started := time.Now()
	conn, err := db.Conn(ctx)
	profiling.Record("connection-acquire", engine, time.Since(started), err != nil)
	return conn, err
}
