package spanlogger

import (
	"context"
	"sync"
	"time"
)

// QueryStats is populated by the query-frontend during query execution and
// read by LogSpanParametersWrapper after the call returns, so that bytes
// fetched can be included in the query log line.
type QueryStats struct {
	// Mu protects all fields below; Diff shares stats between concurrent queries.
	Mu sync.Mutex

	ObjectStorageBytes uint64
	MetastoreBytes     uint64
	// EstimatedBytes is the pre-execution metadata size estimate (weight.Total())
	// derived from block dataset section offsets before the backend is invoked.
	EstimatedBytes uint64
	// Backend durations cover successful queries only. Failed queries do not
	// return the execution statistics needed for the critical-path breakdown.
	ProcessingDuration  time.Duration
	BackoffDuration     time.Duration
	UnaccountedDuration time.Duration
}

type queryStatsKey struct{}

// ContextWithQueryStats returns the QueryStats stored in ctx, attaching a
// fresh one if there is none, so that nested callers share the same stats.
func ContextWithQueryStats(ctx context.Context) (context.Context, *QueryStats) {
	if s := QueryStatsFromContext(ctx); s != nil {
		return ctx, s
	}
	s := &QueryStats{}
	return context.WithValue(ctx, queryStatsKey{}, s), s
}

// QueryStatsFromContext returns the QueryStats stored in ctx, or nil if none.
func QueryStatsFromContext(ctx context.Context) *QueryStats {
	s, _ := ctx.Value(queryStatsKey{}).(*QueryStats)
	return s
}
