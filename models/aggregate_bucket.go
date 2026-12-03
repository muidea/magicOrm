package models

import (
	"time"

	cd "github.com/muidea/magicCommon/def"
)

// AggregateBucket 是 UTC 日历时间桶（hour/day/week/month）；From/To 限制实际采样区间，边缘桶可以不完整。
type AggregateBucket struct {
	Field      string `json:"field"`
	Interval   string `json:"interval"`
	Timezone   string `json:"timezone"`
	From       string `json:"from"`
	To         string `json:"to"`
	MaxBuckets int    `json:"maxBuckets"`
	MaxPoints  int    `json:"maxPoints"`
}

// AggregateBucketAlign aligns a timestamp to the UTC calendar start of interval.
func AggregateBucketAlign(t time.Time, interval string) (time.Time, bool) {
	u := t.UTC()
	switch interval {
	case "hour":
		return u.Truncate(time.Hour), true
	case "day":
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC), true
	case "week":
		daysSinceMonday := (int(u.Weekday()) + 6) % 7
		dayStart := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
		return dayStart.AddDate(0, 0, -daysSinceMonday), true
	case "month":
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC), true
	default:
		return time.Time{}, false
	}
}

// AggregateBucketNext returns the exclusive end timestamp for a UTC bucket starting at start.
func AggregateBucketNext(start time.Time, interval string) (time.Time, bool) {
	u := start.UTC()
	switch interval {
	case "hour":
		return u.Add(time.Hour), true
	case "day":
		return u.AddDate(0, 0, 1), true
	case "week":
		return u.AddDate(0, 0, 7), true
	case "month":
		return u.AddDate(0, 1, 0), true
	default:
		return time.Time{}, false
	}
}

// AggregateBucketStarts 生成唯一 UTC 桶身份，不使用数据库会话时区或客户端标签分组。
func AggregateBucketStarts(bucket *AggregateBucket, metrics int) ([]time.Time, *cd.Error) {
	invalid := func() ([]time.Time, *cd.Error) {
		return nil, cd.NewError(cd.IllegalParam, "invalid or over-budget UTC aggregate bucket")
	}
	if bucket == nil || bucket.Field == "" || len(bucket.Field) > 128 || bucket.Timezone != "UTC" || bucket.MaxBuckets < 1 || bucket.MaxBuckets > 744 || bucket.MaxPoints < 1 || bucket.MaxPoints > 5000 || metrics < 1 || metrics > 16 {
		return invalid()
	}
	firstStart, ok := AggregateBucketAlign(time.Time{}, bucket.Interval)
	if !ok {
		return invalid()
	}
	_ = firstStart
	from, err := time.Parse(time.RFC3339Nano, bucket.From)
	if err != nil {
		return invalid()
	}
	to, err := time.Parse(time.RFC3339Nano, bucket.To)
	if err != nil || !from.Before(to) || bucket.Interval == "hour" && to.Sub(from) > 744*time.Hour || from.Year() < 1 || to.Year() > 9999 || from.UTC().Format(time.RFC3339Nano) != bucket.From || to.UTC().Format(time.RFC3339Nano) != bucket.To || !from.Equal(from.Truncate(time.Millisecond)) || !to.Equal(to.Truncate(time.Millisecond)) {
		return invalid()
	}
	alignedFrom, ok := AggregateBucketAlign(from, bucket.Interval)
	if !ok {
		return invalid()
	}
	starts := []time.Time{}
	for start := alignedFrom; start.Before(to); {
		if len(starts) >= bucket.MaxBuckets || (len(starts)+1)*metrics > bucket.MaxPoints {
			return invalid()
		}
		starts = append(starts, start)
		next, ok := AggregateBucketNext(start, bucket.Interval)
		if !ok || !next.After(start) {
			return invalid()
		}
		start = next
	}
	return starts, nil
}

// EmptyAggregateBucket 只填补无数据库分组的桶；count=0，其余指标为 null。
func EmptyAggregateBucket(plan AggregatePlan, start time.Time) AggregateRow {
	row := AggregateRow{BucketStart: start.UTC().Format(time.RFC3339Nano), Groups: []AggregateValue{}, Metrics: []AggregateValue{}}
	for _, metric := range plan.Metrics {
		value := AggregateValue{Key: metric.Key, Value: QueryScalar{Kind: "null"}}
		if metric.Operation == "count" {
			value.Value = QueryScalar{Kind: "integer", Number: "0"}
		}
		if metric.IncludeValidSampleCount {
			count := QueryScalar{Kind: "integer", Number: "0"}
			value.ValidSampleCount = &count
		}
		row.Metrics = append(row.Metrics, value)
	}
	return row
}
