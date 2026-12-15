package queryfrontend

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/stretchr/testify/require"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/symdb"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

func Test_profileFromTree_keepsStacks(t *testing.T) {
	src := openTestProfile(t, "../../../pprof/testdata/heap")
	p, err := profileFromTree(mergeTreeReports(t, treeReportParts(t, src, 8)...))
	require.NoError(t, err)
	require.Equal(t, stackValues(src), stackValues(p))
}

func BenchmarkProfileFromTree(b *testing.B) {
	src := openTestProfile(b, "../../../phlaredb/symdb/testdata/big-profile.pb.gz")
	report := mergeTreeReports(b, treeReportParts(b, src, 8)...)
	var size int
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		r := report.CloneVT()
		b.StartTimer()
		p, err := profileFromTree(r)
		if err != nil {
			b.Fatal(err)
		}
		size = p.SizeVT()
	}
	b.ReportMetric(float64(size), "pprof-bytes")
}

func openTestProfile(tb testing.TB, path string) *profilev1.Profile {
	tb.Helper()
	p, err := pprof.OpenFile(path)
	require.NoError(tb, err)
	return p.Profile
}

// treeReportParts splits the first sample value of a profile into n tree
// reports with full symbols, as if its samples came from n blocks. Each
// report has only the symbols it uses, in its own order.
func treeReportParts(tb testing.TB, p *profilev1.Profile, n int) []*queryv1.TreeReport {
	tb.Helper()
	hashOf := func(parts ...uint64) uint64 {
		h := xxhash.New()
		var buf [8]byte
		for _, v := range parts {
			binary.LittleEndian.PutUint64(buf[:], v)
			_, _ = h.Write(buf[:])
		}
		return h.Sum64()
	}
	zero := xxhash.Sum64(nil)

	stringHashes := make([]uint64, len(p.StringTable))
	for i, s := range p.StringTable {
		stringHashes[i] = xxhash.Sum64String(s)
	}

	functions := []*profilev1.Function{{}}
	functionHashes := []uint64{zero}
	functionRef := make(map[uint64]uint64, len(p.Function))
	for _, f := range p.Function {
		functionRef[f.Id] = uint64(len(functions))
		functions = append(functions, &profilev1.Function{
			Id:         uint64(len(functions)),
			Name:       f.Name,
			SystemName: f.SystemName,
			Filename:   f.Filename,
			StartLine:  f.StartLine,
		})
		functionHashes = append(functionHashes, hashOf(
			stringHashes[f.Name], stringHashes[f.SystemName], stringHashes[f.Filename], uint64(f.StartLine)))
	}

	mappings := []*profilev1.Mapping{{}}
	mappingHashes := []uint64{zero}
	mappingRef := make(map[uint64]uint64, len(p.Mapping))
	for _, m := range p.Mapping {
		mappingRef[m.Id] = uint64(len(mappings))
		mappings = append(mappings, &profilev1.Mapping{
			Id:          uint64(len(mappings)),
			MemoryStart: m.MemoryStart,
			MemoryLimit: m.MemoryLimit,
			FileOffset:  m.FileOffset,
			Filename:    m.Filename,
			BuildId:     m.BuildId,
		})
		mappingHashes = append(mappingHashes, hashOf(
			m.MemoryStart, m.MemoryLimit, m.FileOffset, stringHashes[m.Filename], stringHashes[m.BuildId]))
	}

	locations := []*profilev1.Location{{}}
	locationHashes := []uint64{zero}
	locationRef := make(map[uint64]phlaremodel.LocationRefName, len(p.Location))
	for _, l := range p.Location {
		locationRef[l.Id] = phlaremodel.LocationRefName(len(locations))
		loc := &profilev1.Location{
			Id:        uint64(len(locations)),
			Address:   l.Address,
			MappingId: mappingRef[l.MappingId],
		}
		hashed := []uint64{l.Address, mappingHashes[loc.MappingId]}
		for _, line := range l.Line {
			loc.Line = append(loc.Line, &profilev1.Line{FunctionId: functionRef[line.FunctionId], Line: line.Line})
			hashed = append(hashed, functionHashes[functionRef[line.FunctionId]], uint64(line.Line))
		}
		locations = append(locations, loc)
		locationHashes = append(locationHashes, hashOf(hashed...))
	}

	trees := make([]*phlaremodel.LocationRefNameTree, n)
	for i := range trees {
		trees[i] = new(phlaremodel.LocationRefNameTree)
	}
	var stack []phlaremodel.LocationRefName
	for i, s := range p.Sample {
		stack = stack[:0]
		for _, id := range slices.Backward(s.LocationId) {
			stack = append(stack, locationRef[id])
		}
		trees[i%n].InsertStack(s.Value[0], stack...)
	}

	reports := make([]*queryv1.TreeReport, n)
	for i, tree := range trees {
		reports[i] = mergeTreeReports(tb, &queryv1.TreeReport{
			Tree: tree.Bytes(0, func(ref phlaremodel.LocationRefName) phlaremodel.LocationRefName { return ref }),
			Symbols: &queryv1.TreeSymbols{
				Strings:        p.StringTable,
				StringHashes:   stringHashes,
				Functions:      functions,
				FunctionHashes: functionHashes,
				Mappings:       mappings,
				MappingHashes:  mappingHashes,
				Locations:      locations,
				LocationHashes: locationHashes,
			},
		})
	}
	return reports
}

// mergeTreeReports merges reports in the given order, the way a query backend
// aggregates the reports of its children.
func mergeTreeReports(tb testing.TB, reports ...*queryv1.TreeReport) *queryv1.TreeReport {
	tb.Helper()
	symbols := symdb.NewSymbolMerger()
	tree := phlaremodel.NewTreeMerger[phlaremodel.LocationRefName, phlaremodel.LocationRefNameI]()
	for _, r := range reports {
		remap, err := symbols.Add(r.Symbols)
		require.NoError(tb, err)
		require.NoError(tb, tree.MergeTreeBytes(r.Tree, phlaremodel.WithTreeMergeFormatNodeNames(remap)))
	}
	builder := symbols.ResultBuilder()
	merged := &queryv1.TreeReport{
		Tree:    tree.Tree().Bytes(0, builder.KeepSymbol),
		Symbols: new(queryv1.TreeSymbols),
	}
	builder.Build(merged.Symbols)
	return merged
}

// stackValues returns the total of the first sample value per resolved stack.
func stackValues(p *profilev1.Profile) map[string]int64 {
	functions := make(map[uint64]*profilev1.Function, len(p.Function))
	for _, f := range p.Function {
		functions[f.Id] = f
	}
	locations := make(map[uint64]string, len(p.Location))
	for _, l := range p.Location {
		var sb strings.Builder
		fmt.Fprintf(&sb, "%x", l.Address)
		for _, line := range l.Line {
			f := functions[line.FunctionId]
			fmt.Fprintf(&sb, " %s %s:%d", p.StringTable[f.Name], p.StringTable[f.Filename], line.Line)
		}
		locations[l.Id] = sb.String()
	}
	values := make(map[string]int64)
	var sb strings.Builder
	for _, s := range p.Sample {
		if s.Value[0] <= 0 {
			continue
		}
		sb.Reset()
		for _, id := range s.LocationId {
			sb.WriteString(locations[id])
			sb.WriteByte(';')
		}
		values[sb.String()] += s.Value[0]
	}
	return values
}
