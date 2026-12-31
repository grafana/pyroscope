package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/symdb"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

const (
	replayTestSpanA  = "0102030405060708"
	replayTestSpanB  = "1112131415161718"
	replayTestTrace1 = "0102030405060708090a0b0c0d0e0f10"
	replayTestTrace2 = "1112131415161718191a1b1c1d1e1f20"
)

type replayTestSample struct {
	stack []string
	value int64
	span  string
	trace string
}

// replayTestProfile labels samples with span_id and trace_id as clients do.
func replayTestProfile(samples []replayTestSample) *profilev1.Profile {
	p := &profilev1.Profile{
		StringTable: []string{"", "cpu", "nanoseconds", "main", "work", "span_id", "trace_id"},
		SampleType:  []*profilev1.ValueType{{Type: 1, Unit: 2}},
		PeriodType:  &profilev1.ValueType{Type: 1, Unit: 2},
		Mapping:     []*profilev1.Mapping{{Id: 1, HasFunctions: true}},
		Function:    []*profilev1.Function{{Id: 1, Name: 3}, {Id: 2, Name: 4}},
		Location: []*profilev1.Location{
			{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}},
			{Id: 2, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 2}}},
		},
		TimeNanos: 1,
	}
	locations := map[string]uint64{"main": 1, "work": 2}
	str := func(s string) int64 {
		p.StringTable = append(p.StringTable, s)
		return int64(len(p.StringTable) - 1)
	}
	for _, s := range samples {
		sample := &profilev1.Sample{Value: []int64{s.value}}
		for _, fn := range s.stack {
			sample.LocationId = append(sample.LocationId, locations[fn])
		}
		if s.span != "" {
			sample.Label = append(sample.Label, &profilev1.Label{Key: 5, Str: str(s.span)})
		}
		if s.trace != "" {
			sample.Label = append(sample.Label, &profilev1.Label{Key: 6, Str: str(s.trace)})
		}
		p.Sample = append(p.Sample, sample)
	}
	return p
}

// replayTestDump stores the profile as ingestion does and rebuilds it from the row.
func replayTestDump(t *testing.T, p *profilev1.Profile, anonymizer replayAnonymizer) *profilev1.Profile {
	t.Helper()
	db := symdb.NewSymDB(symdb.DefaultConfig().WithDirectory(t.TempDir()))
	profiles := db.WriteProfileSymbols(0, p)
	require.Len(t, profiles, 1)

	rows := make([]parquet.Row, 1)
	n, err := schemav1.NewInMemoryProfilesRowReader(profiles).ReadRows(rows)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	symbols := &replaySymbols{source: db, partitions: make(map[uint64]symdb.PartitionReader), anonymizer: anonymizer}
	defer symbols.Close()
	entry := block.ProfileEntry{
		Row:       schemav1.ProfileRow(rows[0]),
		Timestamp: p.TimeNanos,
		Labels: phlaremodel.Labels{
			{Name: phlaremodel.LabelNameProfileType, Value: "process_cpu:cpu:nanoseconds:cpu:nanoseconds"},
		},
	}
	var columns schemav1.SampleColumns
	require.NoError(t, columns.Resolve(schemav1.ProfilesSchema))
	data, err := buildPprofForRow(context.Background(), symbols, &columns, entry, anonymizer)
	require.NoError(t, err)
	out, err := pprof.RawFromBytes(data)
	require.NoError(t, err)
	return out.Profile
}

// replayTestSamples sums samples by stack and the ids ingestion parses.
func replayTestSamples(p *profilev1.Profile) map[string]int64 {
	spans := pprof.ProfileSpans(p)
	traces := pprof.ProfileTraceIDs(p)
	out := make(map[string]int64)
	for i, s := range p.Sample {
		var stack []string
		for _, id := range s.LocationId {
			for _, loc := range p.Location {
				if loc.Id == id {
					for _, fn := range p.Function {
						if fn.Id == loc.Line[0].FunctionId {
							stack = append(stack, p.StringTable[fn.Name])
						}
					}
				}
			}
		}
		var span uint64
		if spans != nil {
			span = spans[i]
		}
		var trace [16]byte
		if traces != nil {
			trace = traces[i]
		}
		out[fmt.Sprintf("%s span=%016x trace=%x", strings.Join(stack, ";"), span, trace)] += s.Value[0]
	}
	return out
}

func TestBuildPprofForRow_SampleIDs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		samples []replayTestSample
	}{
		{
			name: "same stack with different ids",
			samples: []replayTestSample{
				{stack: []string{"work", "main"}, value: 10, span: replayTestSpanA, trace: replayTestTrace1},
				{stack: []string{"work", "main"}, value: 20, span: replayTestSpanB, trace: replayTestTrace2},
				{stack: []string{"work", "main"}, value: 30, span: replayTestSpanA, trace: replayTestTrace2},
			},
		},
		{
			name: "mixed samples with and without ids",
			samples: []replayTestSample{
				{stack: []string{"work", "main"}, value: 10, span: replayTestSpanA, trace: replayTestTrace1},
				{stack: []string{"work", "main"}, value: 5},
				{stack: []string{"main"}, value: 7, span: replayTestSpanB},
				{stack: []string{"main"}, value: 3, trace: replayTestTrace2},
				{stack: []string{"main"}, value: 2},
			},
		},
		{
			name: "span ids only",
			samples: []replayTestSample{
				{stack: []string{"work", "main"}, value: 10, span: replayTestSpanA},
				{stack: []string{"work", "main"}, value: 20, span: replayTestSpanB},
			},
		},
		{
			name: "no ids",
			samples: []replayTestSample{
				{stack: []string{"work", "main"}, value: 10},
				{stack: []string{"main"}, value: 20},
				{stack: []string{"work", "main"}, value: 5},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := replayTestProfile(tc.samples)
			want := replayTestSamples(replayTestProfile(tc.samples))
			got := replayTestDump(t, source, "")
			require.NoError(t, replayTestCheckLabels(got))
			require.Equal(t, want, replayTestSamples(got))
		})
	}
}

func TestBuildPprofForRow_AnonymizedSampleIDs(t *testing.T) {
	samples := []replayTestSample{
		{stack: []string{"work", "main"}, value: 10, span: replayTestSpanA, trace: replayTestTrace1},
		{stack: []string{"work", "main"}, value: 20, span: replayTestSpanB, trace: replayTestTrace1},
		{stack: []string{"main"}, value: 30, span: replayTestSpanA},
		{stack: []string{"main"}, value: 40},
	}
	a := replayAnonymizer("salt")
	got := replayTestDump(t, replayTestProfile(samples), a)
	require.NoError(t, replayTestCheckLabels(got))

	spans := pprof.ProfileSpans(got)
	traces := pprof.ProfileTraceIDs(got)
	require.Len(t, spans, len(got.Sample))
	require.Len(t, traces, len(got.Sample))
	byValue := make(map[int64]int)
	for i, s := range got.Sample {
		byValue[s.Value[0]] = i
	}
	spanA, spanB := spans[byValue[10]], spans[byValue[20]]
	require.NotZero(t, spanA)
	require.NotZero(t, spanB)
	require.NotEqual(t, spanA, spanB)
	require.Equal(t, spanA, spans[byValue[30]], "the same span must map to the same id")
	require.Zero(t, spans[byValue[40]], "ids must not be fabricated")
	require.Equal(t, traces[byValue[10]], traces[byValue[20]])
	require.NotEqual(t, [16]byte{}, traces[byValue[10]])
	require.Equal(t, [16]byte{}, traces[byValue[30]])
	for _, s := range got.Sample {
		for _, l := range s.Label {
			switch got.StringTable[l.Key] {
			case pprof.SpanIDLabelName:
				require.Regexp(t, `^[0-9a-f]{16}$`, got.StringTable[l.Str])
			case pprof.TraceIDLabelName:
				require.Regexp(t, `^[0-9a-f]{32}$`, got.StringTable[l.Str])
			}
		}
	}
	for _, s := range got.StringTable {
		for _, id := range []string{replayTestSpanA, replayTestSpanB, replayTestTrace1} {
			require.NotEqual(t, id, s, "source ids must not leak")
		}
	}
}

func replayTestCheckLabels(p *profilev1.Profile) error {
	for _, s := range p.Sample {
		for _, l := range s.Label {
			if l.Key <= 0 || int(l.Key) >= len(p.StringTable) || int(l.Str) >= len(p.StringTable) {
				return fmt.Errorf("invalid label %v", l)
			}
		}
	}
	return nil
}
