package querybackend

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/providers/memory"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/tsdb/index"
)

func TestSpanAndTracePredicates(t *testing.T) {
	spanPred := newSpanPredicate(model.SpanSelector{42: {}, 1 << 63: {}})
	require.False(t, spanPred.KeepValue(parquet.Value{}))
	require.True(t, spanPred.KeepValue(parquet.Int64Value(42)))
	require.False(t, spanPred.KeepValue(parquet.Int64Value(43)))
	// Unsigned span IDs must retain their full 64-bit representation.
	require.True(t, spanPred.KeepValue(parquet.Int64Value(-1<<63)))

	tid, err := model.DecodeTraceID("0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	other, err := model.DecodeTraceID("fedcba9876543210fedcba9876543210")
	require.NoError(t, err)

	tracePred := newTracePredicate(model.TraceSelector{tid: {}}, false)
	require.False(t, tracePred.KeepValue(parquet.Value{}))
	require.True(t, tracePred.KeepValue(parquet.FixedLenByteArrayValue(tid[:])))
	require.False(t, tracePred.KeepValue(parquet.FixedLenByteArrayValue(other[:])))

	traceOrEmptyPred := newTracePredicate(model.TraceSelector{tid: {}}, true)
	require.True(t, traceOrEmptyPred.KeepValue(parquet.Value{}))
	require.True(t, traceOrEmptyPred.KeepValue(parquet.FixedLenByteArrayValue(tid[:])))
	require.False(t, traceOrEmptyPred.KeepValue(parquet.FixedLenByteArrayValue(other[:])))
}

func TestQuerySpans_EmptyAndSpecificTraceIDs(t *testing.T) {
	const (
		cpuType   = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
		span1Hex  = "0100000000000000" // little-endian uint64 = 1
		span2Hex  = "0200000000000000" // little-endian uint64 = 2
		traceAHex = "0000000000000000000000000000000a"
		traceBHex = "0000000000000000000000000000000b"
	)
	traceA, err := model.DecodeTraceID(traceAHex)
	require.NoError(t, err)
	traceB, err := model.DecodeTraceID(traceBHex)
	require.NoError(t, err)

	// Build a TSDB index with one series containing 3 profile rows across 2 row groups:
	// - Row 0 (RG 0): all-null TraceIDs (SDK that omits trace IDs): span 1 (val 10), span 2 (val 20)
	// - Row 1 (RG 1): span 1 + trace A (val 30), span 1 + trace B (val 40), span 1 + empty trace (val 50)
	// - Row 2 (RG 1): span 2 + trace B (val 60)
	idxPath := filepath.Join(t.TempDir(), index.IndexFilename)
	iw, err := index.NewWriter(t.Context(), idxPath)
	require.NoError(t, err)
	require.NoError(t, iw.AddSymbol(model.LabelNameProfileType))
	require.NoError(t, iw.AddSymbol(cpuType))
	lbls := model.LabelsFromStrings(model.LabelNameProfileType, cpuType)
	require.NoError(t, iw.AddSeries(0, lbls, 1,
		index.ChunkMeta{SeriesIndex: 0, MinTime: 1000, MaxTime: 3000},
	))
	require.NoError(t, iw.Close())
	tsdbBytes, err := os.ReadFile(idxPath)
	require.NoError(t, err)

	var profBuf bytes.Buffer
	pw := parquet.NewGenericWriter[*schemav1.Profile](&profBuf, schemav1.ProfilesSchema)
	writeProfile := func(ts int64, values []uint64, spans []uint64, traces [][16]byte) {
		rr := schemav1.NewInMemoryProfilesRowReader([]schemav1.InMemoryProfile{{
			SeriesIndex: 0,
			TimeNanos:   ts * 1e6,
			Samples: schemav1.Samples{
				StacktraceIDs: make([]uint32, len(values)),
				Values:        values,
				Spans:         spans,
				TraceIDs:      traces,
			},
		}})
		var rows [1]parquet.Row
		n, err := rr.ReadRows(rows[:])
		require.NoError(t, err)
		require.Equal(t, 1, n)
		_, err = pw.WriteRows(rows[:])
		require.NoError(t, err)
	}
	// RG 0: trace-less SDK profile (TraceIDs nil -> all-null TraceID column chunk in RG 0).
	writeProfile(1000, []uint64{10, 20}, []uint64{1, 2}, nil)
	require.NoError(t, pw.Flush())
	// RG 1: mixed trace A, trace B, and empty trace ID.
	writeProfile(2000, []uint64{30, 40, 50}, []uint64{1, 1, 1}, [][16]byte{traceA, traceB, {}})
	writeProfile(3000, []uint64{60}, []uint64{2}, [][16]byte{traceB})
	require.NoError(t, pw.Close())
	profBytes := profBuf.Bytes()

	var objBuf bytes.Buffer
	_, err = objBuf.Write(profBytes)
	require.NoError(t, err)
	profEnd := uint64(objBuf.Len())
	_, err = objBuf.Write(tsdbBytes)
	require.NoError(t, err)
	totalSize := uint64(objBuf.Len())

	bucket := memory.NewInMemBucket()
	md := &metastorev1.BlockMeta{Id: "test-spans", Size: totalSize, StringTable: []string{""}}
	require.NoError(t, bucket.Upload(t.Context(), block.ObjectPath(md), bytes.NewReader(objBuf.Bytes())))

	runQuery := func(t *testing.T, spanSel, traceSel []string, includeMissingTrace bool) []*querierv1.ProfiledSpan {
		t.Helper()
		obj := block.NewObject(objstore.NewBucket(bucket), md, block.WithObjectMaxSizeLoadInMemory(0))
		ds := block.NewDataset(&metastorev1.Dataset{
			Size:            totalSize,
			TableOfContents: []uint64{0, profEnd, totalSize},
		}, obj)
		block.WithDatasetMaxSizeLoadInMemory(0)(ds)
		require.NoError(t, ds.Open(t.Context(), block.SectionTSDB, block.SectionProfiles))
		t.Cleanup(func() { require.NoError(t, ds.Close()) })

		q := &queryv1.Query{
			QueryType: queryv1.QueryType_QUERY_SPANS,
			Spans: &queryv1.SpansQuery{
				SpanSelector:          spanSel,
				TraceIdSelector:       traceSel,
				IncludeMissingTraceId: includeMissingTrace,
			},
		}
		qc := &queryContext{
			ctx: context.Background(),
			ds:  ds,
			blockContext: &blockContext{
				ctx: context.Background(),
				req: &request{
					src:       &queryv1.InvokeRequest{StartTime: 0, EndTime: 5000, Query: []*queryv1.Query{q}},
					startTime: 0,
					endTime:   5000 * 1e6,
				},
			},
		}
		report, err := querySpans(qc, q)
		require.NoError(t, err)
		return report.Spans.Spans
	}

	t.Run("trace only skips trace-less row group and matches only trace A", func(t *testing.T) {
		got := runQuery(t, nil, []string{traceAHex}, false)
		require.Equal(t, []*querierv1.ProfiledSpan{
			{TraceId: traceAHex, SpanId: span1Hex, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: cpuType, Total: 30}}},
		}, got)
	})

	t.Run("span plus specific trace excludes empty trace and other traces", func(t *testing.T) {
		got := runQuery(t, []string{span1Hex, span2Hex}, []string{traceAHex}, false)
		require.Equal(t, []*querierv1.ProfiledSpan{
			{TraceId: traceAHex, SpanId: span1Hex, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: cpuType, Total: 30}}},
		}, got)
	})

	t.Run("span plus specific trace and include missing trace matches both while excluding other traces", func(t *testing.T) {
		got := runQuery(t, []string{span1Hex, span2Hex}, []string{traceAHex}, true)
		require.Equal(t, []*querierv1.ProfiledSpan{
			// Span 1 with empty trace: 10 (RG 0) + 50 (RG 1) = 60.
			{TraceId: "", SpanId: span1Hex, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: cpuType, Total: 60}}},
			// Span 2 with empty trace: 20 (RG 0); span 2 + trace B (60) is excluded!
			{TraceId: "", SpanId: span2Hex, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: cpuType, Total: 20}}},
			// Span 1 with trace A: 30 (RG 1); span 1 + trace B (40) is excluded!
			{TraceId: traceAHex, SpanId: span1Hex, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: cpuType, Total: 30}}},
		}, got)
	})

	t.Run("span with include missing trace and no trace selector matches only samples without trace ID", func(t *testing.T) {
		got := runQuery(t, []string{span1Hex}, nil, true)
		require.Equal(t, []*querierv1.ProfiledSpan{
			{TraceId: "", SpanId: span1Hex, Totals: []*querierv1.SpanProfileTotal{{ProfileTypeID: cpuType, Total: 60}}},
		}, got)
	})
}
