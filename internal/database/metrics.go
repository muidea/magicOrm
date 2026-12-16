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
	connectionStatsMu   sync.Mutex
	databasePoolStats   = make(map[string]map[*sql.DB]connectionStatsSnapshot)
	lastAggregatedStats = make(map[string]connectionStatsSnapshot)
)

func RecordDatabaseQuery(databaseName string, sqlText string, duration time.Duration, err *cd.Error) {
	op := normalizeDatabaseOperation(sqlText, "query")
	if profiling.Enabled() {
		profiling.Record("sql-query", databaseName+":"+op, duration, err != nil)
	}
	collector := metricsdb.GetDatabaseMetricsCollector()
	if collector == nil {
		return
	}

	collector.RecordQuery(databaseName, op, duration, cd.ToStdError(err))
}

func RecordDatabaseExecution(databaseName string, sqlText string, success bool, durations ...time.Duration) {
	var duration time.Duration
	if len(durations) > 0 {
		duration = durations[0]
	}
	op := normalizeDatabaseOperation(sqlText, "execute")
	if profiling.Enabled() {
		profiling.Record("sql-execute", databaseName+":"+op, duration, !success)
	}
	collector := metricsdb.GetDatabaseMetricsCollector()
	if collector == nil {
		return
	}

	collector.RecordExecution(databaseName, op, success)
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

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func skipASCIIWhitespace(sqlText string, pos int) int {
	for pos < len(sqlText) && isASCIIWhitespace(sqlText[pos]) {
		pos++
	}
	return pos
}

func scanTokenAt(sqlText string, pos int) (string, int) {
	start := skipASCIIWhitespace(sqlText, pos)
	end := start
	for end < len(sqlText) && !isASCIIWhitespace(sqlText[end]) && sqlText[end] != '(' {
		end++
	}
	return sqlText[start:end], end
}

func skipParenthesizedBlock(sqlText string, pos int) (int, bool) {
	depth := 0
	inSingleQuote := false
	inDoubleQuote := false
	for i := pos; i < len(sqlText); i++ {
		ch := sqlText[i]
		if inSingleQuote {
			if ch == '\'' {
				if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if inDoubleQuote {
			if ch == '"' {
				if i+1 < len(sqlText) && sqlText[i+1] == '"' {
					i++
				} else {
					inDoubleQuote = false
				}
			}
			continue
		}
		switch ch {
		case '\'':
			inSingleQuote = true
		case '"':
			inDoubleQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return len(sqlText), false
}

func scanCTEMainToken(sqlText string, pos int) string {
	for {
		parenStart := strings.IndexByte(sqlText[pos:], '(')
		if parenStart < 0 {
			return ""
		}
		afterParen, closed := skipParenthesizedBlock(sqlText, pos+parenStart)
		if !closed {
			return ""
		}
		next := skipASCIIWhitespace(sqlText, afterParen)
		if next >= len(sqlText) {
			return ""
		}
		if sqlText[next] == ',' {
			pos = next + 1
			continue
		}
		token, end := scanTokenAt(sqlText, next)
		if strings.EqualFold(token, "as") {
			pos = end
			continue
		}
		return token
	}
}

func matchKnownSQLVerb(token string) (string, bool) {
	switch {
	case strings.EqualFold(token, "select"):
		return "select", true
	case strings.EqualFold(token, "insert"):
		return "insert", true
	case strings.EqualFold(token, "update"):
		return "update", true
	case strings.EqualFold(token, "delete"):
		return "delete", true
	case strings.EqualFold(token, "create"):
		return "create", true
	case strings.EqualFold(token, "drop"):
		return "drop", true
	case strings.EqualFold(token, "alter"):
		return "alter", true
	case strings.EqualFold(token, "truncate"):
		return "truncate", true
	case strings.EqualFold(token, "replace"):
		return "replace", true
	case strings.EqualFold(token, "show"):
		return "show", true
	case strings.EqualFold(token, "describe"):
		return "describe", true
	case strings.EqualFold(token, "explain"):
		return "explain", true
	default:
		return "", false
	}
}

func normalizeDatabaseOperation(sqlText string, fallback string) string {
	token, end := scanTokenAt(sqlText, 0)
	if token == "" {
		return fallback
	}
	if strings.EqualFold(token, "with") {
		if mainToken := scanCTEMainToken(sqlText, end); mainToken != "" {
			token = mainToken
		}
	}
	if verb, ok := matchKnownSQLVerb(token); ok {
		return verb
	}
	return fallback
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
