package symdb

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/model"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

// Reconstruct the wire-format tree just as the frontend does, including symbol pruning.
func pgoTreeProfile(t testing.TB, r *Resolver) *googlev1.Profile {
	t.Helper()
	tree, builder, err := r.LocationRefNameTree()
	require.NoError(t, err)
	data := tree.Bytes(0, builder.KeepSymbol)
	var symbols queryv1.TreeSymbols
	builder.Build(&symbols)
	symbolBytes, err := symbols.MarshalVT()
	require.NoError(t, err)
	symbols = queryv1.TreeSymbols{}
	require.NoError(t, symbols.UnmarshalVT(symbolBytes))
	tree, err = model.UnmarshalTree[model.LocationRefName, model.LocationRefNameI](data)
	require.NoError(t, err)
	p := &googlev1.Profile{StringTable: symbols.Strings, Mapping: symbols.Mappings[1:], Location: symbols.Locations[1:], Function: symbols.Functions[1:]}
	tree.IterateStacks(func(_ model.LocationRefName, self int64, stack []model.LocationRefName) {
		if self <= 0 {
			return
		}
		sample := &googlev1.Sample{Value: []int64{self}}
		for _, id := range stack {
			if id != 0 {
				sample.LocationId = append(sample.LocationId, uint64(id))
			}
		}
		p.Sample = append(p.Sample, sample)
	})
	return p
}

// Compare complete stacks independently of symbol IDs and output order.
func normalizedPGOStacks(p *googlev1.Profile) map[string]int64 {
	locations := make(map[uint64]*googlev1.Location)
	functions := make(map[uint64]*googlev1.Function)
	mappings := make(map[uint64]*googlev1.Mapping)
	for _, x := range p.Location {
		locations[x.Id] = x
	}
	for _, x := range p.Function {
		functions[x.Id] = x
	}
	for _, x := range p.Mapping {
		mappings[x.Id] = x
	}
	result := make(map[string]int64)
	for _, sample := range p.Sample {
		var stack []any
		for _, id := range sample.LocationId {
			loc := locations[id]
			var lines []any
			for _, line := range loc.Line {
				f := functions[line.FunctionId]
				lines = append(lines, []any{p.StringTable[f.Name], p.StringTable[f.SystemName], p.StringTable[f.Filename], f.StartLine, line.Line})
			}
			var mapping any
			if m := mappings[loc.MappingId]; m != nil {
				mapping = []any{m.MemoryStart, m.MemoryLimit, m.FileOffset, p.StringTable[m.Filename], p.StringTable[m.BuildId]}
			}
			stack = append(stack, []any{loc.Address, loc.IsFolded, mapping, lines})
		}
		key, _ := json.Marshal(stack)
		result[string(key)] += sample.Value[0]
	}
	return result
}

func pgoParityProfile() *googlev1.Profile {
	return &googlev1.Profile{
		StringTable: []string{"", "callee", "caller", "inline", "binary", "build", "source.go"},
		SampleType:  []*googlev1.ValueType{{}},
		Mapping:     []*googlev1.Mapping{{Id: 1, Filename: 4, BuildId: 5}},
		Function:    []*googlev1.Function{{Id: 1, Name: 1, Filename: 6}, {Id: 2, Name: 2}, {Id: 3, Name: 3}},
		Location: []*googlev1.Location{
			{Id: 1, MappingId: 1, Address: 10, Line: []*googlev1.Line{{FunctionId: 1, Line: 10}, {FunctionId: 3, Line: 30}}},
			{Id: 2, MappingId: 1, Address: 10, Line: []*googlev1.Line{{FunctionId: 1, Line: 20}, {FunctionId: 3, Line: 30}}},
			{Id: 3, MappingId: 1, Address: 20, Line: []*googlev1.Line{{FunctionId: 2, Line: 40}}},
			{Id: 4, MappingId: 1, Address: 30},
		},
		Sample: []*googlev1.Sample{
			{LocationId: []uint64{1, 3}, Value: []int64{1}},
			{LocationId: []uint64{2, 3}, Value: []int64{2}},
			{LocationId: []uint64{3, 1, 3}, Value: []int64{4}},
			{LocationId: []uint64{3, 2, 3}, Value: []int64{8}},
			{LocationId: []uint64{4, 3}, Value: []int64{16}},
			{LocationId: []uint64{1}, Value: []int64{32}},
			{LocationId: []uint64{}, Value: []int64{64}},
		},
	}
}

func TestPGOStackAccumulatorOwnsAndCombinesStacks(t *testing.T) {
	var stacks pgoStackAccumulator
	stacks.init(schemav1.Samples{Values: []uint64{3, 5, 7, 11}}, &typesv1.GoPGO{KeepLocations: 2})
	buffer := []int32{1, 2, 3}
	stacks.InsertStacktrace(0, buffer)
	buffer[2] = 99 // The discarded caller must not affect identity.
	stacks.InsertStacktrace(1, buffer)
	stacks.InsertStacktrace(2, nil) // Still advances the sample cursor.
	buffer[0] = 4
	stacks.InsertStacktrace(3, buffer)
	buffer[0], buffer[1] = 100, 200 // The resolver owns and reuses its buffer.
	require.Len(t, stacks.stacks, 2)
	first := stacks.stacks[int32sliceString([]int32{1, 2})]
	require.NotNil(t, first)
	require.Equal(t, []int32{1, 2}, first.locations)
	require.Equal(t, int64(8), first.value)
	second := stacks.stacks[int32sliceString([]int32{4, 2})]
	require.NotNil(t, second)
	require.Equal(t, int64(11), second.value)
}

func TestPGOTreeParity(t *testing.T) {
	db := NewSymDB(DefaultConfig().WithDirectory(t.TempDir()))
	samples := make(map[uint64]schemav1.Samples)
	for _, partition := range []uint64{0, 1} {
		samples[partition] = db.WriteProfileSymbols(partition, pgoParityProfile())[0].Samples
	}
	for _, keep := range []uint32{0, 1, 2, 3, 10} {
		for _, aggregate := range []bool{false, true} {
			for _, maxNodes := range []int64{0, 1, 10} {
				t.Run(fmt.Sprintf("keep=%d/aggregate=%v/max=%d", keep, aggregate, maxNodes), func(t *testing.T) {
					r := NewResolver(context.Background(), db, WithResolverMaxNodes(maxNodes), WithResolverStackTraceSelector(&typesv1.StackTraceSelector{
						GoPgo: &typesv1.GoPGO{KeepLocations: keep, AggregateCallees: aggregate},
						// Must be ignored, including when it cannot match any stack.
						CallSite: []*typesv1.Location{{Name: "does.not.exist"}},
					}))
					defer r.Release()
					for partition, s := range samples {
						r.AddSamples(partition, s)
					}
					expected, err := r.Pprof()
					require.NoError(t, err)
					actual := pgoTreeProfile(t, r)
					require.Equal(t, normalizedPGOStacks(expected), normalizedPGOStacks(actual))
					// A second read must not observe remapped/mutated source symbols.
					again, err := r.Pprof()
					require.NoError(t, err)
					require.Equal(t, normalizedPGOStacks(expected), normalizedPGOStacks(again))
				})
			}
		}
	}
}

// Measures resolution plus wire serialization/deserialization and reconstruction.
// It excludes parquet I/O, RPC transport and distributed report aggregation.
func BenchmarkResolverPGO(b *testing.B) {
	for _, fixture := range []string{"profile.pb.gz", "big-profile.pb.gz"} {
		b.Run(fixture, func(b *testing.B) {
			s := newMemSuite(b, [][]string{{"testdata/" + fixture}})
			for _, aggregate := range []bool{false, true} {
				for _, tree := range []bool{false, true} {
					b.Run(fmt.Sprintf("aggregate=%v/tree=%v", aggregate, tree), func(b *testing.B) {
						b.ReportAllocs()
						for i := 0; i < b.N; i++ {
							r := NewResolver(context.Background(), s.db, WithResolverStackTraceSelector(&typesv1.StackTraceSelector{GoPgo: &typesv1.GoPGO{KeepLocations: 5, AggregateCallees: aggregate}}))
							r.AddSamples(0, s.indexed[0][0].Samples)
							if tree {
								pgoTreeProfile(b, r)
							} else {
								p, err := r.Pprof()
								require.NoError(b, err)
								data := pprof.MustMarshal(p, true)
								var decoded googlev1.Profile
								require.NoError(b, pprof.Unmarshal(data, &decoded))
							}
							r.Release()
						}
					})
				}
			}
		})
	}
}
