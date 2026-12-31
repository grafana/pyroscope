package queryfrontend

import (
	"context"
	"math"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/go-kit/log"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/frontend"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockfrontend"
	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockmetastorev1"
	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockqueryfrontend"
)

// Invalid steps must be rejected before duration conversion or backend dispatch.
func TestSelectSeries_RejectsInvalidStep(t *testing.T) {
	for _, tc := range []struct {
		name string
		step float64
	}{
		{"zero", 0},
		{"negative", -1},
		{"0.1ms", 0.0001},
		{"0.5ms", 0.0005},
		{"just below 1ms", 0.0009999},
		{"NaN", math.NaN()},
		{"positive infinity", math.Inf(1)},
		{"negative infinity", math.Inf(-1)},
		{"duration overflow", 1e10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := mockfrontend.NewMockLimits(t)
			limits.On("MaxQueryLookback", "test-tenant").Return(time.Duration(0)).Maybe()
			limits.On("MaxQueryLength", "test-tenant").Return(time.Duration(0)).Maybe()

			qf := NewQueryFrontend(log.NewNopLogger(), limits, frontend.Config{}, 30*time.Second, nil, nil, nil, nil, nil)
			ctx := tenant.InjectTenantID(context.Background(), "test-tenant")

			_, err := qf.SelectSeries(ctx, connect.NewRequest(&querierv1.SelectSeriesRequest{
				ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
				LabelSelector: "{}",
				Start:         1000,
				End:           2000,
				Step:          tc.step,
			}))

			require.Error(t, err)
			require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		})
	}
}

func TestSelectSeries_ForwardsAggregation(t *testing.T) {
	limits := mockfrontend.NewMockLimits(t)
	limits.On("MaxQueryLookback", "test").Return(time.Duration(0))
	limits.On("MaxQueryLength", "test").Return(time.Duration(0))
	limits.On("QuerySanitizeOnMerge", "test").Return(false)

	metadata := mockmetastorev1.NewMockMetadataQueryServiceClient(t)
	metadata.On("QueryMetadata", mock.Anything, mock.Anything).Return(&metastorev1.QueryMetadataResponse{
		Blocks: []*metastorev1.BlockMeta{{Id: "block-a"}},
	}, nil)

	average := typesv1.TimeSeriesAggregationType_TIME_SERIES_AGGREGATION_TYPE_AVERAGE
	backend := mockqueryfrontend.NewMockQueryBackend(t)
	backend.On("Invoke", mock.Anything, mock.MatchedBy(func(req *queryv1.InvokeRequest) bool {
		return len(req.Query) == 1 &&
			req.Query[0].QueryType == queryv1.QueryType_QUERY_TIME_SERIES &&
			req.Query[0].TimeSeries.GetAggregation() == average
	})).Return(&queryv1.InvokeResponse{}, nil).Once()

	qf := NewQueryFrontend(log.NewNopLogger(), limits, frontend.Config{}, 30*time.Second, metadata, nil, backend, nil, nil)
	_, err := qf.SelectSeries(tenant.InjectTenantID(context.Background(), "test"), connect.NewRequest(&querierv1.SelectSeriesRequest{
		ProfileTypeID: "memory:inuse_space:bytes:space:bytes",
		LabelSelector: "{}",
		Start:         1000,
		End:           8000,
		Step:          1,
		Aggregation:   &average,
	}))
	require.NoError(t, err)
}

func TestSelectHeatmap_RejectsSubMillisecondStep(t *testing.T) {
	for _, step := range []float64{0, 0.0001, 0.0005, 0.0009999} {
		t.Run("step="+formatStep(step), func(t *testing.T) {
			limits := mockfrontend.NewMockLimits(t)
			qf := NewQueryFrontend(log.NewNopLogger(), limits, frontend.Config{}, 30*time.Second, nil, nil, nil, nil, nil)
			ctx := tenant.InjectTenantID(context.Background(), "test-tenant")

			_, err := qf.SelectHeatmap(ctx, connect.NewRequest(&querierv1.SelectHeatmapRequest{
				ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
				LabelSelector: "{}",
				Start:         1000,
				End:           2000,
				Step:          step,
			}))

			require.Error(t, err)
			require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			require.Contains(t, err.Error(), "step must be >= 1ms")
		})
	}
}

func TestAnalyzeSeries_RejectsSubMillisecondStep(t *testing.T) {
	limits := mockfrontend.NewMockLimits(t)
	limits.On("MaxQueryLookback", "test-tenant").Return(time.Duration(0)).Maybe()
	limits.On("MaxQueryLength", "test-tenant").Return(time.Duration(0)).Maybe()
	qf := NewQueryFrontend(log.NewNopLogger(), limits, frontend.Config{}, 30*time.Second, nil, nil, nil, nil, nil)
	ctx := tenant.InjectTenantID(context.Background(), "test-tenant")

	_, err := qf.QueryAnomalies(ctx, connect.NewRequest(&querierv1.QueryAnomaliesRequest{
		AnomalyTypes:  []querierv1.AnomalyType{querierv1.AnomalyType_ANOMALY_TYPE_TIME_SERIES},
		ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
		LabelSelector: "{}",
		Start:         1000,
		End:           2000,
		TimeSeries:    &querierv1.AnomalyTimeSeriesRequest{Step: 0.0005},
	}))

	require.Error(t, err)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.Contains(t, err.Error(), "step must be >= 1ms")
}

func formatStep(s float64) string {
	if s == 0 {
		return "0"
	}
	return time.Duration(s * float64(time.Second)).String()
}
