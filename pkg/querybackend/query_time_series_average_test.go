package querybackend

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
)

const gib = 1 << 30

var averageTestLabels = []*typesv1.LabelPair{{Name: "service_name", Value: "billing-api"}}

func averageAggregation() *typesv1.TimeSeriesAggregationType {
	a := typesv1.TimeSeriesAggregationType_TIME_SERIES_AGGREGATION_TYPE_AVERAGE
	return &a
}

// snapshots returns one raw series with a point of the given value at each timestamp.
func snapshots(value float64, timestamps ...int64) []*typesv1.Series {
	points := make([]*typesv1.Point, len(timestamps))
	for i, ts := range timestamps {
		points[i] = &typesv1.Point{Timestamp: ts, Value: value}
	}
	return []*typesv1.Series{{Labels: averageTestLabels, Points: points}}
}

// snapshot is one profile of a pod, as a block's rows deliver it.
type snapshot struct {
	pod   string
	ts    int64
	value float64
}

// buildBlock runs a block's rows through the builder and buckets them, as
// queryTimeSeries does. Every pod is its own source series.
func buildBlock(query *queryv1.TimeSeriesQuery, start, end int64, rows ...snapshot) []*typesv1.Series {
	builder := newTimeSeriesBuilder(query.GroupBy, query.Aggregation)
	for _, r := range rows {
		lbs := phlaremodel.Labels{
			{Name: "pod", Value: r.pod},
			{Name: "service_name", Value: "billing-api"},
		}
		builder.Add(model.Fingerprint(lbs.Hash()), lbs, r.ts, r.value, schemav1.Annotations{}, "")
	}
	return bucketTimeSeries(builder.Build(), start, end, query.Step, query.Aggregation)
}

// mergeReports runs the reports through a timeSeriesAggregator, as a query
// backend node does with the reports of its blocks or of other nodes.
func mergeReports(t *testing.T, query *queryv1.TimeSeriesQuery, start, end int64, reports ...[]*typesv1.Series) []*typesv1.Series {
	t.Helper()
	agg := newTimeSeriesAggregator(&queryv1.InvokeRequest{StartTime: start, EndTime: end})
	for _, series := range reports {
		require.NoError(t, agg.aggregate(&queryv1.Report{
			TimeSeries: &queryv1.TimeSeriesReport{Query: query, TimeSeries: series},
		}))
	}
	return agg.build().TimeSeries.TimeSeries
}

// finalize runs the root invocation's finalize step.
func finalize(query *queryv1.TimeSeriesQuery, series []*typesv1.Series) []*typesv1.Series {
	report := &queryv1.TimeSeriesReport{Query: query, TimeSeries: series}
	finalizeTimeSeries(report)
	return report.TimeSeries
}

func pointValues(series []*typesv1.Series) []float64 {
	var values []float64
	for _, s := range series {
		for _, p := range s.Points {
			values = append(values, p.Value)
		}
	}
	return values
}

func TestTimeSeriesAverage_SplitAcrossBlocks(t *testing.T) {
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}

	// One step holds six snapshots in one block and two in another. The
	// average of all eight is (6*10 + 2*50) / 8 = 20. Averaging each block
	// first would give (10 + 50) / 2 = 30.
	blockA := bucketTimeSeries(snapshots(10, 1000, 2000, 3000, 4000, 5000, 6000), start, end, step, query.Aggregation)
	blockB := bucketTimeSeries(snapshots(50, 7000, 8000), start, end, step, query.Aggregation)

	merged := finalize(query, mergeReports(t, query, start, end, blockA, blockB))
	assert.Equal(t, []float64{20}, pointValues(merged))
}

func TestTimeSeriesAverage_MergedAtSeveralLevels(t *testing.T) {
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}

	blockA := bucketTimeSeries(snapshots(10, 1000, 2000, 3000, 4000, 5000, 6000), start, end, step, query.Aggregation)
	blockB := bucketTimeSeries(snapshots(50, 7000, 8000), start, end, step, query.Aggregation)
	blockC := bucketTimeSeries(snapshots(110, 9000), start, end, step, query.Aggregation)

	// A node merges blocks A and B, and its result is merged with block C
	// by another node: (60 + 100 + 110) / 9 = 30.
	node := mergeReports(t, query, start, end, blockA, blockB)
	root := finalize(query, mergeReports(t, query, start, end, node, blockC))
	assert.Equal(t, []float64{30}, pointValues(root))
}

func TestTimeSeriesAverage_SingleBlockNotMerged(t *testing.T) {
	// A single report is returned to the frontend without being aggregated.
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}
	series := finalize(query, bucketTimeSeries(snapshots(10, 1000, 2000, 3000), start, end, step, query.Aggregation))
	assert.Equal(t, []float64{10}, pointValues(series))
}

func TestTimeSeriesAverage_DoesNotDependOnStep(t *testing.T) {
	// A steady 37 MB heap pushed every 10 seconds for two minutes.
	const heap = 37_000_000
	var timestamps []int64
	for ts := int64(10_000); ts <= 120_000; ts += 10_000 {
		timestamps = append(timestamps, ts)
	}
	for _, step := range []float64{10, 15, 60} {
		query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}
		series := finalize(query, bucketTimeSeries(snapshots(heap, timestamps...), 0, 120_000, step, query.Aggregation))
		values := pointValues(series)
		require.NotEmpty(t, values)
		for _, v := range values {
			assert.Equal(t, float64(heap), v, "step %v", step)
		}
	}
}

func TestTimeSeriesAverage_SumsSourceSeries(t *testing.T) {
	// Two pods hold 1 GiB each and are queried without a group-by. Each pod
	// averages to 1 GiB, so the service holds 2 GiB. An average over all
	// four profiles would give 1 GiB.
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}
	block := buildBlock(query, start, end,
		snapshot{"pod-a", 1000, gib}, snapshot{"pod-a", 6000, gib},
		snapshot{"pod-b", 1000, gib}, snapshot{"pod-b", 6000, gib},
	)

	series := finalize(query, block)
	require.Len(t, series, 1)
	assert.Empty(t, series[0].Labels)
	assert.Equal(t, []float64{2 * gib}, pointValues(series))
}

func TestTimeSeriesAverage_SourceSeriesSplitAcrossBlocks(t *testing.T) {
	// pod-a has one snapshot in each block, pod-b has two in block A.
	// pod-a averages to 1 GiB over both blocks, and pod-b to 3 GiB: 4 GiB.
	// Averaging pod-a in each block and summing would give 5 GiB.
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}
	blockA := buildBlock(query, start, end,
		snapshot{"pod-a", 1000, gib},
		snapshot{"pod-b", 1000, 3 * gib}, snapshot{"pod-b", 6000, 3 * gib},
	)
	blockB := buildBlock(query, start, end, snapshot{"pod-a", 6000, gib})

	node := mergeReports(t, query, start, end, blockA)
	root := finalize(query, mergeReports(t, query, start, end, node, blockB))
	assert.Equal(t, []float64{4 * gib}, pointValues(root))
}

func TestTimeSeriesAverage_DifferentScrapeIntervals(t *testing.T) {
	// pod-a pushes six 2 GiB snapshots in the step and pod-b one 0.5 GiB
	// snapshot. The service holds 2.5 GiB, however often each pod pushes.
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, Aggregation: averageAggregation()}
	rows := []snapshot{{"pod-b", 5000, gib / 2}}
	for ts := int64(1000); ts <= 6000; ts += 1000 {
		rows = append(rows, snapshot{"pod-a", ts, 2 * gib})
	}

	series := finalize(query, buildBlock(query, start, end, rows...))
	assert.Equal(t, []float64{2.5 * gib}, pointValues(series))
}

func TestTimeSeriesAverage_GroupBy(t *testing.T) {
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step, GroupBy: []string{"pod"}, Aggregation: averageAggregation()}
	block := buildBlock(query, start, end,
		snapshot{"pod-a", 1000, gib}, snapshot{"pod-a", 6000, 3 * gib},
		snapshot{"pod-b", 1000, gib},
	)

	series := finalize(query, mergeReports(t, query, start, end, block))
	require.Len(t, series, 2)
	assert.Equal(t, []*typesv1.LabelPair{{Name: "pod", Value: "pod-a"}}, series[0].Labels)
	assert.Equal(t, []*typesv1.LabelPair{{Name: "pod", Value: "pod-b"}}, series[1].Labels)
	assert.Equal(t, []float64{2 * gib, gib}, pointValues(series))
}

func TestTimeSeriesSum_Unchanged(t *testing.T) {
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step}

	blockA := bucketTimeSeries(snapshots(10, 1000, 2000, 3000, 4000, 5000, 6000), start, end, step, nil)
	blockB := bucketTimeSeries(snapshots(50, 7000, 8000), start, end, step, nil)

	merged := finalize(query, mergeReports(t, query, start, end, blockA, blockB))
	assert.Equal(t, []float64{160}, pointValues(merged))
	for _, s := range merged {
		for _, p := range s.Points {
			assert.Zero(t, p.Count)
		}
	}
}

func TestTimeSeriesSum_KeepsSourceSeriesTogether(t *testing.T) {
	// A SUM query adds every profile, as before: 4 GiB for two pods with two
	// 1 GiB snapshots each.
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step}
	block := buildBlock(query, start, end,
		snapshot{"pod-a", 1000, gib}, snapshot{"pod-a", 6000, gib},
		snapshot{"pod-b", 1000, gib}, snapshot{"pod-b", 6000, gib},
	)

	series := finalize(query, block)
	require.Len(t, series, 1)
	assert.Equal(t, []float64{4 * gib}, pointValues(series))
}
