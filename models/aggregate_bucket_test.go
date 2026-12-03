package models

import (
	"testing"
	"time"
)

func TestAggregateBucketBudgets(t *testing.T) {
	for _, scenario := range []string{"partial", "aligned", "timezone", "precision", "backwards", "buckets", "points", "long", "noncanonical", "group"} {
		t.Run(scenario, func(t *testing.T) {
			bucket := &AggregateBucket{Field: "stamp", Interval: "hour", Timezone: "UTC", From: "2026-10-14T00:30:00Z", To: "2026-10-14T02:30:00Z", MaxBuckets: 3, MaxPoints: 3}
			plan := AggregatePlan{APIVersion: AggregatePlanAPIVersion, MaxGroups: 3, Bucket: bucket, Metrics: []AggregateMetric{{Key: "all", Operation: "count"}}}
			switch scenario {
			case "aligned":
				bucket.From = "2026-10-14T00:00:00Z"
				bucket.To = "2026-10-14T03:00:00Z"
			case "timezone":
				bucket.Timezone = "Asia/Shanghai"
			case "precision":
				bucket.From = "2026-10-14T00:30:00.000001Z"
			case "backwards":
				bucket.To = bucket.From
			case "buckets":
				bucket.MaxBuckets = 2
			case "points":
				bucket.MaxPoints = 2
			case "long":
				bucket.To = "2026-11-15T00:00:00Z"
			case "noncanonical":
				bucket.From = "2026-10-14T00:30:00+00:00"
			case "group":
				plan.GroupBy = []string{"id"}
			}
			if err := ValidateAggregatePlan(plan); (err == nil) != (scenario == "partial" || scenario == "aligned") {
				t.Fatal(scenario, err)
			}
			if scenario == "partial" || scenario == "aligned" {
				starts, err := AggregateBucketStarts(bucket, 1)
				if err != nil || len(starts) != 3 || starts[0].Hour() != 0 || starts[2].Hour() != 2 {
					t.Fatal(starts, err)
				}
			}
		})
	}
}

func TestAggregateBucketMultiGranularities(t *testing.T) {
	cases := []struct {
		name     string
		bucket   *AggregateBucket
		wantLen  int
		wantHead string
		wantTail string
		wantErr  bool
	}{
		{
			name:     "day",
			bucket:   &AggregateBucket{Field: "stamp", Interval: "day", Timezone: "UTC", From: "2026-10-14T12:00:00Z", To: "2026-10-17T01:00:00Z", MaxBuckets: 10, MaxPoints: 10},
			wantLen:  4,
			wantHead: "2026-10-14T00:00:00Z",
			wantTail: "2026-10-17T00:00:00Z",
		},
		{
			name:     "week-iso-monday",
			bucket:   &AggregateBucket{Field: "stamp", Interval: "week", Timezone: "UTC", From: "2026-12-03T10:00:00Z", To: "2026-12-16T00:00:00Z", MaxBuckets: 5, MaxPoints: 10},
			wantLen:  3,
			wantHead: "2026-11-30T00:00:00Z",
			wantTail: "2026-12-14T00:00:00Z",
		},
		{
			name:     "month-leap-feb",
			bucket:   &AggregateBucket{Field: "stamp", Interval: "month", Timezone: "UTC", From: "2024-01-15T00:00:00Z", To: "2024-03-01T00:00:00Z", MaxBuckets: 5, MaxPoints: 10},
			wantLen:  2,
			wantHead: "2024-01-01T00:00:00Z",
			wantTail: "2024-02-01T00:00:00Z",
		},
		{
			name:    "invalid-interval",
			bucket:  &AggregateBucket{Field: "stamp", Interval: "minute", Timezone: "UTC", From: "2026-10-14T00:00:00Z", To: "2026-10-14T01:00:00Z", MaxBuckets: 10, MaxPoints: 10},
			wantErr: true,
		},
		{
			name:    "day-over-budget",
			bucket:  &AggregateBucket{Field: "stamp", Interval: "day", Timezone: "UTC", From: "2026-10-01T00:00:00Z", To: "2026-10-05T00:00:00Z", MaxBuckets: 3, MaxPoints: 10},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			starts, err := AggregateBucketStarts(tc.bucket, 1)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", starts)
				}
				return
			}
			if err != nil || len(starts) != tc.wantLen {
				t.Fatalf("got starts=%v err=%v", starts, err)
			}
			if got := starts[0].UTC().Format(time.RFC3339Nano); got != tc.wantHead {
				t.Fatalf("head=%s want %s", got, tc.wantHead)
			}
			if got := starts[len(starts)-1].UTC().Format(time.RFC3339Nano); got != tc.wantTail {
				t.Fatalf("tail=%s want %s", got, tc.wantTail)
			}
		})
	}
}
