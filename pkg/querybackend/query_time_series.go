package querybackend

import (
	"strings"
	"sync"
	"time"

	"github.com/grafana/dskit/runutil"
	"github.com/parquet-go/parquet-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	"github.com/grafana/pyroscope/v2/pkg/iter"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/model/attributetable"
	"github.com/grafana/pyroscope/v2/pkg/model/timeseries"
	"github.com/grafana/pyroscope/v2/pkg/model/timeseriescompact"
	parquetquery "github.com/grafana/pyroscope/v2/pkg/phlaredb/query"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
)

func init() {
	registerQueryType(
		queryv1.QueryType_QUERY_TIME_SERIES,
		queryv1.ReportType_REPORT_TIME_SERIES,
		queryTimeSeries,
		newTimeSeriesAggregator,
		false,
		[]block.Section{
			block.SectionTSDB,
			block.SectionProfiles,
		}...,
	)
	registerQueryType(
		queryv1.QueryType_QUERY_TIME_SERIES_COMPACT,
		queryv1.ReportType_REPORT_TIME_SERIES_COMPACT,
		queryTimeSeriesCompact,
		newTimeSeriesCompactAggregator,
		false,
		[]block.Section{
			block.SectionTSDB,
			block.SectionProfiles,
		}...,
	)
}

type timeSeriesQueryResult struct {
	series        []*typesv1.Series
	exemplarCount int
}

// executeTimeSeriesQuery is shared by both query types to avoid duplication.
func executeTimeSeriesQuery(q *queryContext, groupBy []string, exemplarType typesv1.ExemplarType, aggregation *typesv1.TimeSeriesAggregationType) (*timeSeriesQueryResult, error) {
	includeExemplars, err := validateExemplarType(exemplarType)
	if err != nil {
		return nil, err
	}

	otelSpan := trace.SpanFromContext(q.ctx)
	otelSpan.SetAttributes(
		attribute.Bool("exemplars.enabled", includeExemplars),
		attribute.String("exemplars.type", exemplarType.String()),
	)

	opts := []profileIteratorOption{withFetchPartition(false)}
	if includeExemplars {
		opts = append(opts, withAllLabels(), withFetchProfileIDs(true))
	} else {
		opts = append(opts, withGroupByLabels(groupBy...))
	}
	if !q.includeStripped {
		opts = append(opts, withExcludeSampled())
	}

	entries, err := profileEntryIterator(q, opts...)
	if err != nil {
		return nil, err
	}
	defer runutil.CloseWithErrCapture(&err, entries, "failed to close profile entry iterator")

	column, err := schemav1.ResolveColumnByPath(q.ds.Profiles().Schema(), strings.Split("TotalValue", "."))
	if err != nil {
		return nil, err
	}

	annotationKeysColumn, _ := schemav1.ResolveColumnByPath(q.ds.Profiles().Schema(), schemav1.AnnotationKeyColumnPath)
	annotationValuesColumn, _ := schemav1.ResolveColumnByPath(q.ds.Profiles().Schema(), schemav1.AnnotationValueColumnPath)

	rows := parquetquery.NewRepeatedRowIteratorBatchSize(q.ctx, entries, q.ds.Profiles().RowGroups(), bigBatchSize, column.ColumnIndex, annotationKeysColumn.ColumnIndex, annotationValuesColumn.ColumnIndex)
	defer runutil.CloseWithErrCapture(&err, rows, "failed to close column iterator")

	builder := newTimeSeriesBuilder(groupBy, aggregation)
	for rows.Next() {
		row := rows.At()
		annotations := schemav1.Annotations{Keys: make([]string, 0), Values: make([]string, 0)}
		stripped := row.Row.Labels.Get(phlaremodel.LabelNameSampled) == "true"
		for _, e := range row.Values {
			if e[0].Column() == annotationKeysColumn.ColumnIndex && e[0].Kind() == parquet.ByteArray {
				annotations.Keys = append(annotations.Keys, e[0].String())
			}
			if e[0].Column() == annotationValuesColumn.ColumnIndex && e[0].Kind() == parquet.ByteArray {
				annotations.Values = append(annotations.Values, e[0].String())
			}
		}
		exemplarID := row.Row.ID
		if stripped {
			exemplarID = ""
		}
		builder.Add(
			row.Row.Fingerprint,
			row.Row.Labels,
			int64(row.Row.Timestamp),
			float64(row.Values[0][0].Int64()),
			annotations,
			exemplarID,
		)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	var series []*typesv1.Series
	if includeExemplars {
		series = builder.BuildWithExemplars()
	} else {
		series = builder.Build()
	}

	return &timeSeriesQueryResult{series: series, exemplarCount: builder.ExemplarCount()}, nil
}

func queryTimeSeries(q *queryContext, query *queryv1.Query) (r *queryv1.Report, err error) {
	result, err := executeTimeSeriesQuery(q, query.TimeSeries.GroupBy, query.TimeSeries.ExemplarType, query.TimeSeries.Aggregation)
	if err != nil {
		return nil, err
	}

	if result.exemplarCount > 0 {
		trace.SpanFromContext(q.ctx).SetAttributes(attribute.Int("exemplars.raw_count", result.exemplarCount))
	}

	series := bucketTimeSeries(result.series, q.req.src.StartTime, q.req.src.EndTime, query.TimeSeries.GetStep(), query.TimeSeries.Aggregation)

	return &queryv1.Report{
		TimeSeries: &queryv1.TimeSeriesReport{
			Query:      query.TimeSeries.CloneVT(),
			TimeSeries: series,
		},
	}, nil
}

func queryTimeSeriesCompact(q *queryContext, query *queryv1.Query) (r *queryv1.Report, err error) {
	result, err := executeTimeSeriesQuery(q, query.TimeSeriesCompact.GroupBy, query.TimeSeriesCompact.ExemplarType, nil)
	if err != nil {
		return nil, err
	}

	if result.exemplarCount > 0 {
		trace.SpanFromContext(q.ctx).SetAttributes(attribute.Int("exemplars.raw_count", result.exemplarCount))
	}

	bucketed := bucketTimeSeries(result.series, q.req.src.StartTime, q.req.src.EndTime, query.TimeSeriesCompact.GetStep(), nil)

	at := attributetable.New()
	series := make([]*queryv1.Series, len(bucketed))
	for i, s := range bucketed {
		series[i] = &queryv1.Series{
			AttributeRefs: at.Refs(phlaremodel.Labels(s.Labels), nil),
			Points:        convertPoints(s.Points, at),
		}
	}

	return &queryv1.Report{
		TimeSeriesCompact: &queryv1.TimeSeriesCompactReport{
			Query:          query.TimeSeriesCompact.CloneVT(),
			TimeSeries:     series,
			AttributeTable: at.Build(nil),
		},
	}, nil
}

// bucketTimeSeries aggregates raw dataset points into query steps immediately,
// selecting top exemplars and deduplicating annotations per step before the
// report is interned into an AttributeTable or sent over gRPC.
func bucketTimeSeries(series []*typesv1.Series, startTime, endTime int64, step float64, aggregation *typesv1.TimeSeriesAggregationType) []*typesv1.Series {
	if len(series) == 0 || timeseries.ValidateStep(step) != nil {
		return series
	}
	stepMilli := time.Duration(step * float64(time.Second)).Milliseconds()
	if stepMilli <= 0 {
		return series
	}
	return rangeTimeSeries(timeseries.NewTimeSeriesMergeIterator(series), startTime+stepMilli, endTime, stepMilli, aggregation)
}

func isAverage(aggregation *typesv1.TimeSeriesAggregationType) bool {
	return aggregation != nil && *aggregation == typesv1.TimeSeriesAggregationType_TIME_SERIES_AGGREGATION_TYPE_AVERAGE
}

// newTimeSeriesBuilder returns the builder for a block's rows. An AVERAGE
// query keeps a series per source series, because each source is averaged
// on its own before the sources of a group are summed.
func newTimeSeriesBuilder(groupBy []string, aggregation *typesv1.TimeSeriesAggregationType) *timeseries.Builder {
	builder := timeseries.NewBuilder(groupBy...)
	if isAverage(aggregation) {
		builder.SeparateSources()
	}
	return builder
}

// rangeTimeSeries buckets points into steps. Reports are merged at several
// levels of the query plan, so an average is never computed here: each point
// keeps its sum and count, and finalizeTimeSeries divides once at the root.
func rangeTimeSeries(it iter.Iterator[timeseries.Value], start, end, step int64, aggregation *typesv1.TimeSeriesAggregationType) []*typesv1.Series {
	if isAverage(aggregation) {
		return timeseries.RangeSeriesPartial(it, start, end, step)
	}
	sum := typesv1.TimeSeriesAggregationType_TIME_SERIES_AGGREGATION_TYPE_SUM
	return timeseries.RangeSeries(it, start, end, step, &sum)
}

// finalizeTimeSeries turns the partial sums of an AVERAGE query into averages
// and folds the source series back into their groups. It runs once, on the
// root invocation, after all reports are merged.
func finalizeTimeSeries(report *queryv1.TimeSeriesReport) {
	if q := report.GetQuery(); q != nil && isAverage(q.Aggregation) {
		report.TimeSeries = timeseries.FinalizeAverage(report.TimeSeries)
	}
}

func convertPoints(points []*typesv1.Point, at *attributetable.Table) []*queryv1.Point {
	result := make([]*queryv1.Point, len(points))
	for i, p := range points {
		result[i] = &queryv1.Point{Value: p.Value, Timestamp: p.Timestamp}
		if len(p.Annotations) > 0 {
			keys := make([]string, len(p.Annotations))
			values := make([]string, len(p.Annotations))
			for j, a := range p.Annotations {
				keys[j] = a.Key
				values[j] = a.Value
			}
			result[i].AnnotationRefs = at.AnnotationRefs(keys, values, nil)
		}
		if len(p.Exemplars) > 0 {
			result[i].Exemplars = make([]*queryv1.Exemplar, len(p.Exemplars))
			for j, ex := range p.Exemplars {
				result[i].Exemplars[j] = &queryv1.Exemplar{
					Timestamp:     ex.Timestamp,
					ProfileId:     ex.ProfileId,
					SpanId:        ex.SpanId,
					Value:         ex.Value,
					AttributeRefs: at.Refs(phlaremodel.Labels(ex.Labels), nil),
				}
			}
		}
	}
	return result
}

type timeSeriesAggregator struct {
	init      sync.Once
	startTime int64
	endTime   int64
	query     *queryv1.TimeSeriesQuery
	series    *timeseries.Merger
}

func newTimeSeriesAggregator(req *queryv1.InvokeRequest) aggregator {
	return &timeSeriesAggregator{
		startTime: req.StartTime,
		endTime:   req.EndTime,
	}
}

func (a *timeSeriesAggregator) aggregate(report *queryv1.Report) error {
	r := report.TimeSeries
	a.init.Do(func() {
		a.series = timeseries.NewMerger(true)
		a.query = r.Query.CloneVT()
	})
	a.series.MergeTimeSeries(r.TimeSeries)
	return nil
}

func (a *timeSeriesAggregator) build() *queryv1.Report {
	stepMilli := time.Duration(a.query.GetStep() * float64(time.Second)).Milliseconds()
	seriesIterator := timeseries.NewTimeSeriesMergeIterator(a.series.TimeSeries())
	series := rangeTimeSeries(seriesIterator, a.startTime+stepMilli, a.endTime, stepMilli, a.query.Aggregation)
	return &queryv1.Report{
		TimeSeries: &queryv1.TimeSeriesReport{
			Query:      a.query,
			TimeSeries: series,
		},
	}
}

type timeSeriesCompactAggregator struct {
	init      sync.Once
	startTime int64
	endTime   int64
	query     *queryv1.TimeSeriesQuery
	merger    *timeseriescompact.Merger
}

func newTimeSeriesCompactAggregator(req *queryv1.InvokeRequest) aggregator {
	return &timeSeriesCompactAggregator{
		startTime: req.StartTime,
		endTime:   req.EndTime,
	}
}

func (a *timeSeriesCompactAggregator) aggregate(report *queryv1.Report) error {
	r := report.TimeSeriesCompact
	a.init.Do(func() {
		a.merger = timeseriescompact.NewMerger()
		a.query = r.Query.CloneVT()
	})
	a.merger.MergeReport(r)
	return nil
}

func (a *timeSeriesCompactAggregator) build() *queryv1.Report {
	stepMilli := time.Duration(a.query.GetStep() * float64(time.Second)).Milliseconds()
	seriesIterator := a.merger.Iterator()
	series := timeseriescompact.RangeSeries(seriesIterator, a.startTime+stepMilli, a.endTime, stepMilli)
	return &queryv1.Report{
		TimeSeriesCompact: &queryv1.TimeSeriesCompactReport{
			Query:          a.query,
			TimeSeries:     series,
			AttributeTable: a.merger.BuildAttributeTable(),
		},
	}
}

func validateExemplarType(exemplarType typesv1.ExemplarType) (bool, error) {
	switch exemplarType {
	case typesv1.ExemplarType_EXEMPLAR_TYPE_UNSPECIFIED, typesv1.ExemplarType_EXEMPLAR_TYPE_NONE:
		return false, nil
	case typesv1.ExemplarType_EXEMPLAR_TYPE_INDIVIDUAL:
		return true, nil
	case typesv1.ExemplarType_EXEMPLAR_TYPE_SPAN:
		return false, status.Error(codes.Unimplemented, "exemplar type span is not implemented")
	default:
		return false, status.Errorf(codes.InvalidArgument, "unknown exemplar type: %v", exemplarType)
	}
}
