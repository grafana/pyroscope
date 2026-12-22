package querybackend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
)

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

	merged := mergeReports(t, query, start, end, blockA, blockB)
	finalizeTimeSeries(&queryv1.TimeSeriesReport{TimeSeries: merged})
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
	root := mergeReports(t, query, start, end, node, blockC)
	finalizeTimeSeries(&queryv1.TimeSeriesReport{TimeSeries: root})
	assert.Equal(t, []float64{30}, pointValues(root))
}

func TestTimeSeriesAverage_SingleBlockNotMerged(t *testing.T) {
	// A single report is returned to the frontend without being aggregated.
	const start, end, step = 0, 10_000, 10.0
	series := bucketTimeSeries(snapshots(10, 1000, 2000, 3000), start, end, step, averageAggregation())
	finalizeTimeSeries(&queryv1.TimeSeriesReport{TimeSeries: series})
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
		series := bucketTimeSeries(snapshots(heap, timestamps...), 0, 120_000, step, averageAggregation())
		finalizeTimeSeries(&queryv1.TimeSeriesReport{TimeSeries: series})
		values := pointValues(series)
		require.NotEmpty(t, values)
		for _, v := range values {
			assert.Equal(t, float64(heap), v, "step %v", step)
		}
	}
}

func TestTimeSeriesSum_Unchanged(t *testing.T) {
	const start, end, step = 0, 10_000, 10.0
	query := &queryv1.TimeSeriesQuery{Step: step}

	blockA := bucketTimeSeries(snapshots(10, 1000, 2000, 3000, 4000, 5000, 6000), start, end, step, nil)
	blockB := bucketTimeSeries(snapshots(50, 7000, 8000), start, end, step, nil)

	merged := mergeReports(t, query, start, end, blockA, blockB)
	finalizeTimeSeries(&queryv1.TimeSeriesReport{TimeSeries: merged})
	assert.Equal(t, []float64{160}, pointValues(merged))
	for _, s := range merged {
		for _, p := range s.Points {
			assert.Zero(t, p.Count)
		}
	}
}
