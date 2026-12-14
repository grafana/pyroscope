package queryfrontend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	"github.com/grafana/pyroscope/api/gen/proto/go/querier/v1/querierv1connect"
	connectapi "github.com/grafana/pyroscope/v2/pkg/api/connect"
	"github.com/grafana/pyroscope/v2/pkg/frontend/async"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/util/spanlogger"
)

func requireThroughput(t *testing.T, w *ThroughputWrapper, want float64, labels ...string) {
	t.Helper()
	var m dto.Metric
	require.NoError(t, w.throughput.WithLabelValues(labels...).(prometheus.Histogram).Write(&m))
	require.Equal(t, uint64(1), m.GetHistogram().GetSampleCount(), "labels %v", labels)
	require.Equal(t, want, m.GetHistogram().GetSampleSum())
}

func TestThroughputWrapper_observe(t *testing.T) {
	for _, tc := range []struct {
		name           string
		async          bool
		asyncTimeout   time.Duration
		latency        time.Duration
		bytes          uint64
		err            error
		statusCode     string
		durationBucket string
		throughput     float64
	}{
		{name: "fast", latency: 2 * time.Second, bytes: 1000, statusCode: "200", durationBucket: "10s", throughput: 500},
		{name: "bucket bounds are inclusive", latency: 10 * time.Second, bytes: 1000, statusCode: "200", durationBucket: "10s", throughput: 100},
		{name: "15s", latency: 15 * time.Second, statusCode: "200", durationBucket: "15s"},
		{name: "30s", latency: 20 * time.Second, bytes: 1 << 30, statusCode: "200", durationBucket: "30s", throughput: (1 << 30) / 20.0},
		{name: "60s", latency: time.Minute, statusCode: "200", durationBucket: "60s"},
		{name: "+Inf", latency: time.Minute + 1, statusCode: "200", durationBucket: "+Inf"},
		{name: "async", async: true, asyncTimeout: time.Hour, latency: 2 * time.Second, bytes: 1000, statusCode: "200", durationBucket: "10s", throughput: 500},
		{name: "async zero timeout", async: true, latency: 2 * time.Second, bytes: 1000, statusCode: "200", durationBucket: "10s", throughput: 500},
		{name: "async negative timeout", async: true, asyncTimeout: -time.Second, latency: 2 * time.Second, bytes: 1000, statusCode: "200", durationBucket: "10s", throughput: 500},
		{name: "connect error", latency: time.Second, err: connect.NewError(connect.CodeInvalidArgument, errors.New("bad")), statusCode: "400", durationBucket: "10s"},
		{name: "timeout", latency: 31 * time.Second, err: context.DeadlineExceeded, statusCode: "504", durationBucket: "60s"},
		{name: "unknown error", latency: time.Second, err: errors.New("boom"), statusCode: "500", durationBucket: "10s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := NewThroughputWrapper(nil, prometheus.NewRegistry())
			ctx := tenant.InjectTenantID(t.Context(), "tenant-a")
			isAsync := "false"
			if tc.async {
				ctx = async.WithQueryTimeout(ctx, tc.asyncTimeout)
				isAsync = "true"
			}

			w.observe(ctx, "Diff", &spanlogger.QueryStats{ObjectStorageBytes: tc.bytes}, tc.latency, tc.err)

			requireThroughput(t, w, tc.throughput, "tenant-a", "Diff", tc.statusCode, isAsync, tc.durationBucket)
		})
	}
}

type fakeQuerier struct {
	querierv1connect.QuerierServiceClient
	bytes uint64
	err   error
}

func (f fakeQuerier) SelectMergeStacktraces(ctx context.Context, _ *connect.Request[querierv1.SelectMergeStacktracesRequest]) (*connect.Response[querierv1.SelectMergeStacktracesResponse], error) {
	stats := spanlogger.QueryStatsFromContext(ctx)
	stats.Mu.Lock()
	stats.ObjectStorageBytes += f.bytes
	stats.Mu.Unlock()
	return connect.NewResponse(&querierv1.SelectMergeStacktracesResponse{}), f.err
}

func TestThroughputWrapper_SelectMergeStacktraces(t *testing.T) {
	boom := errors.New("boom")
	w := NewThroughputWrapper(fakeQuerier{bytes: 1000, err: boom}, prometheus.NewRegistry())
	ctx := tenant.InjectTenantID(t.Context(), "tenant-a")

	resp, err := w.SelectMergeStacktraces(ctx, connect.NewRequest(&querierv1.SelectMergeStacktracesRequest{}))

	require.ErrorIs(t, err, boom)
	require.NotNil(t, resp)
	requireThroughput(t, w, 0, "tenant-a", "SelectMergeStacktraces", "500", "false", "10s")
}

func TestThroughputWrapper_statusMatchesClient(t *testing.T) {
	type testCase struct {
		name string
		err  error
	}
	tests := []testCase{
		{name: "success"},
		{name: "unknown error", err: errors.New("boom")},
		{name: "canceled", err: context.Canceled},
		{name: "deadline exceeded", err: context.DeadlineExceeded},
	}
	for _, code := range []connect.Code{
		connect.CodeCanceled,
		connect.CodeUnknown,
		connect.CodeInvalidArgument,
		connect.CodeDeadlineExceeded,
		connect.CodeNotFound,
		connect.CodeAlreadyExists,
		connect.CodePermissionDenied,
		connect.CodeResourceExhausted,
		connect.CodeFailedPrecondition,
		connect.CodeAborted,
		connect.CodeOutOfRange,
		connect.CodeUnimplemented,
		connect.CodeInternal,
		connect.CodeUnavailable,
		connect.CodeDataLoss,
		connect.CodeUnauthenticated,
	} {
		err := connect.NewError(code, errors.New("query failed"))
		tests = append(tests,
			testCase{name: code.String(), err: err},
			testCase{name: "wrapped " + code.String(), err: fmt.Errorf("query: %w", err)},
		)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := NewThroughputWrapper(fakeQuerier{err: tc.err}, prometheus.NewRegistry())
			_, handler := querierv1connect.NewQuerierServiceHandler(w, connectapi.DefaultHandlerOptions()...)
			req := httptest.NewRequest(http.MethodPost, querierv1connect.QuerierServiceSelectMergeStacktracesProcedure, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(tenant.InjectTenantID(t.Context(), "tenant-a"))
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			requireThroughput(t, w, 0, "tenant-a", "SelectMergeStacktraces", strconv.Itoa(resp.Code), "false", "10s")
		})
	}
}

func TestThroughputWrapper_sharesQueryStatsWithLogWrapper(t *testing.T) {
	for name, wrap := range map[string]func(querierv1connect.QuerierServiceClient, *ThroughputWrapper) querierv1connect.QuerierServiceClient{
		"throughput wrapper outside": func(next querierv1connect.QuerierServiceClient, w *ThroughputWrapper) querierv1connect.QuerierServiceClient {
			w.QuerierServiceClient = spanlogger.NewLogSpanParametersWrapper(next, log.NewNopLogger())
			return w
		},
		"throughput wrapper inside": func(next querierv1connect.QuerierServiceClient, w *ThroughputWrapper) querierv1connect.QuerierServiceClient {
			w.QuerierServiceClient = next
			return spanlogger.NewLogSpanParametersWrapper(w, log.NewNopLogger())
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := NewThroughputWrapper(nil, prometheus.NewRegistry())
			client := wrap(fakeQuerier{bytes: 1000}, w)
			ctx := tenant.InjectTenantID(t.Context(), "tenant-a")

			_, err := client.SelectMergeStacktraces(ctx, connect.NewRequest(&querierv1.SelectMergeStacktracesRequest{}))

			require.NoError(t, err)
			var m dto.Metric
			require.NoError(t, w.throughput.WithLabelValues("tenant-a", "SelectMergeStacktraces", "200", "false", "10s").(prometheus.Histogram).Write(&m))
			require.Equal(t, uint64(1), m.GetHistogram().GetSampleCount())
			require.Positive(t, m.GetHistogram().GetSampleSum())
		})
	}
}
