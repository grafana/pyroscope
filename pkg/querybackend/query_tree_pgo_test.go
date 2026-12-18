package querybackend

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

func pgoStackValues(p *googlev1.Profile) map[string]int64 {
	locs := make(map[uint64]*googlev1.Location)
	funcs := make(map[uint64]*googlev1.Function)
	for _, loc := range p.Location {
		locs[loc.Id] = loc
	}
	for _, f := range p.Function {
		funcs[f.Id] = f
	}
	result := make(map[string]int64)
	for _, sample := range p.Sample {
		var key strings.Builder
		for _, id := range sample.LocationId {
			loc := locs[id]
			fmt.Fprintf(&key, "[%d/%v", loc.Address, loc.IsFolded)
			for _, line := range loc.Line {
				f := funcs[line.FunctionId]
				fmt.Fprintf(&key, "/%q/%q/%q/%d/%d", p.StringTable[f.Name], p.StringTable[f.SystemName], p.StringTable[f.Filename], f.StartLine, line.Line)
			}
			key.WriteString("]")
		}
		result[key.String()] += sample.Value[0]
	}
	return result
}

func treePGOProfile(t *testing.T, report *queryv1.TreeReport) *googlev1.Profile {
	t.Helper()
	sym := report.Symbols
	p := &googlev1.Profile{StringTable: sym.Strings, Mapping: sym.Mappings[1:], Location: sym.Locations[1:], Function: sym.Functions[1:]}
	tree, err := model.UnmarshalTree[model.LocationRefName, model.LocationRefNameI](report.Tree)
	require.NoError(t, err)
	tree.IterateStacks(func(_ model.LocationRefName, self int64, stack []model.LocationRefName) {
		if self <= 0 {
			return
		}
		sample := &googlev1.Sample{Value: []int64{self}}
		for _, loc := range stack {
			require.NotEqual(t, model.OtherLocationRef, loc, "PGO must never be node-truncated")
			if loc != 0 {
				sample.LocationId = append(sample.LocationId, uint64(loc))
			}
		}
		p.Sample = append(p.Sample, sample)
	})
	return p
}

// Exercise real block resolution, serialization and aggregation on the multi-block fixture.
func (s *testSuite) Test_QueryTree_PGOParity() {
	s.Require().Greater(len(s.meta), 1)
	for _, aggregate := range []bool{false, true} {
		for _, keep := range []uint32{0, 1, 5} {
			s.Run(fmt.Sprintf("keep=%d/aggregate=%v", keep, aggregate), func() {
				selector := &typesv1.StackTraceSelector{GoPgo: &typesv1.GoPGO{KeepLocations: keep, AggregateCallees: aggregate}, CallSite: []*typesv1.Location{{Name: "missing"}}}
				invoke := func(q *queryv1.Query) *queryv1.Report {
					resp, err := s.reader.Invoke(s.ctx, &queryv1.InvokeRequest{Options: &queryv1.InvokeOptions{}, EndTime: time.Now().UnixMilli(), LabelSelector: "{}", QueryPlan: s.plan, Tenant: s.tenant, Query: []*queryv1.Query{q}})
					s.Require().NoError(err)
					s.Require().Len(resp.Reports, 1)
					return resp.Reports[0]
				}
				reference := invoke(&queryv1.Query{QueryType: queryv1.QueryType_QUERY_PPROF, Pprof: &queryv1.PprofQuery{MaxNodes: 1, StackTraceSelector: selector}})
				var expected googlev1.Profile
				s.Require().NoError(pprof.Unmarshal(reference.Pprof.Pprof, &expected))
				s.Require().NotEmpty(expected.Sample)
				var baseline map[string]int64
				for _, limit := range []int64{0, 1, 10} {
					report := invoke(&queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{FullSymbols: true, MaxNodes: limit, StackTraceSelector: selector}})
					actual := pgoStackValues(treePGOProfile(s.T(), report.Tree))
					s.Require().Equal(pgoStackValues(&expected), actual)
					if baseline == nil {
						baseline = actual
					} else {
						s.Require().Equal(baseline, actual)
					}
					// Simulate another distributed aggregation level with two backend reports.
					a := newTreeAggregator(nil)
					s.Require().NoError(a.aggregate(report))
					s.Require().NoError(a.aggregate(report))
					doubled := pgoStackValues(treePGOProfile(s.T(), a.build().Tree))
					expectedDoubled := make(map[string]int64, len(actual))
					for key, value := range actual {
						expectedDoubled[key] = value * 2
					}
					s.Require().Equal(expectedDoubled, doubled)
				}
			})
		}
	}
}
