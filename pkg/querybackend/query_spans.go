package querybackend

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/parquet-go/parquet-go"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	"github.com/grafana/pyroscope/v2/pkg/model"
	pq "github.com/grafana/pyroscope/v2/pkg/phlaredb/query"
)

const spanColumn = "Samples.list.element.SpanID"
const traceColumn = "Samples.list.element.TraceID"
const valueColumn = "Samples.list.element.Value"

func init() {
	registerQueryType(queryv1.QueryType_QUERY_SPANS, queryv1.ReportType_REPORT_SPANS, querySpans, newSpansAggregator, false, block.SectionTSDB, block.SectionProfiles)
}

func newSpanPredicate(spans model.SpanSelector) *pq.SetPredicate[uint64] {
	return pq.NewSetPredicate(spans, false, func(v parquet.Value) (uint64, bool) {
		return v.Uint64(), true
	})
}

func newTracePredicate(traces model.TraceSelector, matchEmpty bool) *pq.SetPredicate[model.TraceID] {
	return pq.NewSetPredicate(traces, matchEmpty, func(v parquet.Value) (model.TraceID, bool) {
		var id model.TraceID
		b := v.ByteArray()
		if len(b) != len(id) {
			return id, false
		}
		copy(id[:], b)
		return id, true
	})
}

func querySpans(q *queryContext, query *queryv1.Query) (_ *queryv1.Report, err error) {
	r := query.Spans
	if r == nil || len(r.SpanSelector)+len(r.TraceIdSelector) == 0 {
		return nil, fmt.Errorf("at least one span or trace selector is required")
	}
	if r.IncludeMissingTraceId && len(r.SpanSelector) == 0 {
		return nil, fmt.Errorf("include_missing_trace_id requires a non-empty span_selector")
	}
	spans, err := model.NewSpanSelector(r.SpanSelector)
	if err != nil {
		return nil, err
	}
	traces, err := model.NewTraceSelector(r.TraceIdSelector)
	if err != nil {
		return nil, err
	}
	matchEmptyTrace := r.IncludeMissingTraceId
	hasSpanFilter := len(spans) > 0
	hasTraceFilter := len(traces) > 0 || matchEmptyTrace

	spanIndex, _ := pq.GetColumnIndexByPath(q.ds.Profiles().Root(), spanColumn)
	traceIndex, _ := pq.GetColumnIndexByPath(q.ds.Profiles().Root(), traceColumn)
	if (hasSpanFilter && spanIndex < 0) || (hasTraceFilter && !matchEmptyTrace && traceIndex < 0) {
		return &queryv1.Report{Spans: &queryv1.SpansReport{Query: r.CloneVT()}}, nil
	}
	entries, err := profileEntryIterator(q, withGroupByLabels(model.LabelNameProfileType), withFetchPartition(false))
	if err != nil {
		return nil, err
	}
	defer entries.Close()

	valueIndex, _ := pq.GetColumnIndexByPath(q.ds.Profiles().Root(), valueColumn)
	columns := []int{valueIndex}
	spanPosition, tracePosition := -1, -1
	if spanIndex >= 0 {
		spanPosition = len(columns)
		columns = append(columns, spanIndex)
	}
	if traceIndex >= 0 {
		tracePosition = len(columns)
		columns = append(columns, traceIndex)
	}

	spanPred := newSpanPredicate(spans)
	tracePred := newTracePredicate(traces, matchEmptyTrace)

	predicate := func(values [][]parquet.Value, i int) bool {
		if hasSpanFilter && !spanPred.KeepValue(values[spanPosition][i]) {
			return false
		}
		if hasTraceFilter && tracePosition >= 0 && !tracePred.KeepValue(values[tracePosition][i]) {
			return false
		}
		return true
	}
	options := []pq.RepeatedRowOption{pq.WithSamplePredicate(predicate)}
	if hasSpanFilter {
		options = append(options, pq.WithPagePredicate(spanIndex, spanPred))
	}
	if hasTraceFilter && !matchEmptyTrace && traceIndex >= 0 {
		options = append(options, pq.WithPagePredicate(traceIndex, tracePred))
	}

	it := pq.NewRepeatedRowIteratorWithOptions(q.ctx, entries, q.ds.Profiles().RowGroups(), columns, options...)
	defer func() {
		if e := it.Close(); err == nil {
			err = e
		}
	}()
	type sampleKey struct {
		span              uint64
		trace             model.TraceID
		hasSpan, hasTrace bool
		profileType       string
	}
	totals := make(map[sampleKey]int64)
	for it.Next() {
		result := it.At()
		vv := result.Values[0]
		var sv, tv []parquet.Value
		if spanPosition >= 0 {
			sv = result.Values[spanPosition]
		}
		if tracePosition >= 0 {
			tv = result.Values[tracePosition]
		}
		if spanIndex < 0 {
			sv = make([]parquet.Value, len(vv))
		}
		if traceIndex < 0 {
			tv = make([]parquet.Value, len(vv))
		}
		if len(sv) != len(vv) || len(tv) != len(vv) {
			return nil, fmt.Errorf("unaligned sample columns")
		}
		typ := result.Row.Labels.Get(model.LabelNameProfileType)
		for i, v := range vv {
			s := sv[i]
			t := tv[i]
			key := sampleKey{profileType: typ, hasSpan: !s.IsNull(), hasTrace: !t.IsNull()}
			if key.hasSpan {
				key.span = s.Uint64()
			}
			if key.hasTrace {
				copy(key.trace[:], t.ByteArray())
			}
			totals[key] += v.Int64()
		}
	}
	if err = it.Err(); err != nil {
		return nil, err
	}
	var merger model.SpansMerger
	for key, total := range totals {
		sid, trace := "", ""
		if key.hasSpan {
			var raw [8]byte
			binary.LittleEndian.PutUint64(raw[:], key.span)
			sid = hex.EncodeToString(raw[:])
		}
		if key.hasTrace {
			trace = hex.EncodeToString(key.trace[:])
		}
		merger.Merge([]*querierv1.ProfiledSpan{{SpanId: sid, TraceId: trace, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: key.profileType, Total: total}}}})
	}
	return &queryv1.Report{Spans: &queryv1.SpansReport{Query: r.CloneVT(), Spans: merger.Spans()}}, nil
}

type spansAggregator struct {
	once   sync.Once
	query  *queryv1.SpansQuery
	merger model.SpansMerger
}

func newSpansAggregator(*queryv1.InvokeRequest) aggregator { return new(spansAggregator) }
func (a *spansAggregator) aggregate(r *queryv1.Report) error {
	a.once.Do(func() { a.query = r.Spans.Query.CloneVT() })
	a.merger.Merge(r.Spans.Spans)
	return nil
}
func (a *spansAggregator) build() *queryv1.Report {
	return &queryv1.Report{Spans: &queryv1.SpansReport{Query: a.query, Spans: a.merger.Spans()}}
}
