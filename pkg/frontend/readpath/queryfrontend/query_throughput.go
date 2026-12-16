package queryfrontend

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	"github.com/grafana/pyroscope/api/gen/proto/go/querier/v1/querierv1connect"
	"github.com/grafana/pyroscope/v2/pkg/frontend/async"
	"github.com/grafana/pyroscope/v2/pkg/util/connectgrpc"
	httputil "github.com/grafana/pyroscope/v2/pkg/util/http"
	"github.com/grafana/pyroscope/v2/pkg/util/spanlogger"
)

// ThroughputWrapper records the throughput of profile queries.
type ThroughputWrapper struct {
	querierv1connect.QuerierServiceClient
	throughput *prometheus.HistogramVec
}

func NewThroughputWrapper(client querierv1connect.QuerierServiceClient, reg prometheus.Registerer) *ThroughputWrapper {
	return &ThroughputWrapper{
		QuerierServiceClient: client,
		throughput: promauto.With(reg).NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "pyroscope_query_frontend_profile_query_throughput_bytes_per_second",
			Help:                            "Object storage bytes fetched per second of query duration, per profile query. Failed queries are observed as 0. duration_bucket is the upper bound of the duration range the query fell in; the ranges do not overlap.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"tenant", "method", "status_code", "async", "duration_bucket"}),
	}
}

func (w *ThroughputWrapper) SelectMergeStacktraces(ctx context.Context, c *connect.Request[querierv1.SelectMergeStacktracesRequest]) (*connect.Response[querierv1.SelectMergeStacktracesResponse], error) {
	ctx, stats := spanlogger.ContextWithQueryStats(ctx)
	start := time.Now()
	resp, err := w.QuerierServiceClient.SelectMergeStacktraces(ctx, c)
	w.observe(ctx, "SelectMergeStacktraces", stats, time.Since(start), err)
	return resp, err
}

func (w *ThroughputWrapper) SelectMergeSpanProfile(ctx context.Context, c *connect.Request[querierv1.SelectMergeSpanProfileRequest]) (*connect.Response[querierv1.SelectMergeSpanProfileResponse], error) {
	ctx, stats := spanlogger.ContextWithQueryStats(ctx)
	start := time.Now()
	resp, err := w.QuerierServiceClient.SelectMergeSpanProfile(ctx, c) //nolint:staticcheck // Required querier.v1 compatibility wrapper.
	w.observe(ctx, "SelectMergeSpanProfile", stats, time.Since(start), err)
	return resp, err
}

func (w *ThroughputWrapper) SelectMergeProfile(ctx context.Context, c *connect.Request[querierv1.SelectMergeProfileRequest]) (*connect.Response[profilev1.Profile], error) {
	ctx, stats := spanlogger.ContextWithQueryStats(ctx)
	start := time.Now()
	resp, err := w.QuerierServiceClient.SelectMergeProfile(ctx, c) //nolint:staticcheck // Required querier.v1 compatibility wrapper.
	w.observe(ctx, "SelectMergeProfile", stats, time.Since(start), err)
	return resp, err
}

func (w *ThroughputWrapper) Diff(ctx context.Context, c *connect.Request[querierv1.DiffRequest]) (*connect.Response[querierv1.DiffResponse], error) {
	ctx, stats := spanlogger.ContextWithQueryStats(ctx)
	start := time.Now()
	resp, err := w.QuerierServiceClient.Diff(ctx, c)
	w.observe(ctx, "Diff", stats, time.Since(start), err)
	return resp, err
}

func (w *ThroughputWrapper) observe(ctx context.Context, method string, stats *spanlogger.QueryStats, latency time.Duration, err error) {
	var throughput float64
	if err == nil && latency > 0 {
		stats.Mu.Lock()
		throughput = float64(stats.ObjectStorageBytes) / latency.Seconds()
		stats.Mu.Unlock()
	}
	tenantIDs, _ := tenant.TenantIDs(ctx)
	w.throughput.WithLabelValues(
		tenant.JoinTenantIDs(tenantIDs),
		method,
		strconv.Itoa(httpStatus(err)),
		strconv.FormatBool(async.IsAsyncQuery(ctx)),
		durationBucket(latency),
	).Observe(throughput)
}

func durationBucket(d time.Duration) string {
	switch {
	case d <= 10*time.Second:
		return "10s"
	case d <= 15*time.Second:
		return "15s"
	case d <= 30*time.Second:
		return "30s"
	case d <= time.Minute:
		return "60s"
	default:
		return "+Inf"
	}
}

// httpStatus returns the HTTP status code the error is reported to clients as.
func httpStatus(err error) int {
	if connectErr, ok := errors.AsType[*connect.Error](err); ok {
		// The legacy transport mapping differs from Connect for these codes.
		switch connectErr.Code() {
		case connect.CodeFailedPrecondition:
			return http.StatusBadRequest
		case connect.CodeUnimplemented:
			return http.StatusNotImplemented
		}
		return int(connectgrpc.CodeToHTTP(connectErr.Code()))
	}
	code, _ := httputil.ClientHTTPStatusAndError(err)
	return code
}
