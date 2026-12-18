package queryfrontend

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"connectrpc.com/connect"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/tenant"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

func (q *QueryFrontend) SelectMergeProfile(
	ctx context.Context,
	c *connect.Request[querierv1.SelectMergeProfileRequest],
) (*connect.Response[profilev1.Profile], error) {
	p, err := q.selectMergeStacktracesPprof(ctx, &querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID:      c.Msg.ProfileTypeID,
		LabelSelector:      c.Msg.LabelSelector,
		Start:              c.Msg.Start,
		End:                c.Msg.End,
		MaxNodes:           c.Msg.MaxNodes,
		StackTraceSelector: c.Msg.StackTraceSelector,
		ProfileIdSelector:  c.Msg.ProfileIdSelector,
		TraceIdSelector:    c.Msg.TraceIdSelector,
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(p), nil
}

func (q *QueryFrontend) selectMergeStacktracesPprof(
	ctx context.Context,
	req *querierv1.SelectMergeStacktracesRequest,
) (*profilev1.Profile, error) {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	empty, err := validation.SanitizeTimeRange(q.limits, tenantIDs, &req.Start, &req.End)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if empty {
		return &profilev1.Profile{}, nil
	}

	profileType, err := phlaremodel.ParseProfileTypeSelector(req.ProfileTypeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// NOTE: Max nodes limit is off by default. SelectMergeProfile is primarily
	// used for pprof export where truncation would result in incomplete profiles.
	// This can be overridden per-tenant to enable enforcement if needed.
	maxNodesEnabled := false
	for _, tenantID := range tenantIDs {
		if q.limits.MaxFlameGraphNodesOnSelectMergeProfile(tenantID) {
			maxNodesEnabled = true
		}
	}

	maxNodes := req.GetMaxNodes()
	if maxNodesEnabled {
		maxNodes, err = validation.ValidateMaxNodes(q.limits, tenantIDs, req.GetMaxNodes())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	labelSelector, err := buildLabelSelectorWithProfileType(req.LabelSelector, req.ProfileTypeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// TODO: Remove this path and answer all queries using the tree
	// PGO queries always use the pprof path, as query tree doesn't support the truncation
	useQueryTree := false
	if req.StackTraceSelector.GetGoPgo() == nil {
		for _, tenantID := range tenantIDs {
			if q.limits.QueryTreeEnabled(tenantID) {
				useQueryTree = true
				break
			}
		}
	}

	if !useQueryTree {
		level.Info(q.logger).Log("msg", "use pprof query-backend based query")
		report, err := q.querySingle(ctx, &queryv1.QueryRequest{
			StartTime:     req.Start,
			EndTime:       req.End,
			LabelSelector: labelSelector,
			Query: []*queryv1.Query{{
				QueryType: queryv1.QueryType_QUERY_PPROF,
				Pprof: &queryv1.PprofQuery{
					MaxNodes:           maxNodes,
					StackTraceSelector: req.StackTraceSelector,
					ProfileIdSelector:  req.ProfileIdSelector,
					TraceIdSelector:    req.TraceIdSelector,
					SpanSelector:       req.SpanSelector,
				},
			}},
		})
		if err != nil {
			return nil, err
		}
		if report == nil {
			return &profilev1.Profile{}, nil
		}
		var p profilev1.Profile
		if err = pprof.Unmarshal(report.Pprof.Pprof, &p); err != nil {
			return nil, err
		}
		return &p, nil
	}

	// From now on answer using the more experimental tree based approach
	return q.selectMergeProfileTree(ctx, req, labelSelector, maxNodes, profileType)
}

func (q *QueryFrontend) selectMergeProfileTree(
	ctx context.Context,
	req *querierv1.SelectMergeStacktracesRequest,
	labelSelector string,
	maxNodes int64,
	profileType *typesv1.ProfileType,
) (*profilev1.Profile, error) {
	level.Info(q.logger).Log("msg", "use tree query-backend based query")
	report, err := q.querySingle(ctx, &queryv1.QueryRequest{
		StartTime:     req.Start,
		EndTime:       req.End,
		LabelSelector: labelSelector,
		Query: []*queryv1.Query{{
			QueryType: queryv1.QueryType_QUERY_TREE,
			Tree: &queryv1.TreeQuery{
				MaxNodes:           maxNodes,
				StackTraceSelector: req.StackTraceSelector,
				ProfileIdSelector:  req.ProfileIdSelector,
				TraceIdSelector:    req.TraceIdSelector,
				SpanSelector:       req.SpanSelector,
				FullSymbols:        true,
			},
		}},
	})
	if err != nil {
		return nil, err
	}
	if report == nil {
		return &profilev1.Profile{}, nil
	}

	p, err := profileFromTree(report.Tree)
	if err != nil {
		return nil, err
	}
	pprof.SetProfileMetadata(p, profileType, req.End*1e6, 0)
	return p, nil
}

// profileFromTree builds a pprof profile from a tree report with full symbols.
// It renumbers the symbols of the report in place.
func profileFromTree(report *queryv1.TreeReport) (*profilev1.Profile, error) {
	var p profilev1.Profile

	if report.Symbols == nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("symbols not present in tree response"))
	}
	if len(report.Symbols.Mappings) < 1 || len(report.Symbols.Locations) < 1 || len(report.Symbols.Functions) < 1 {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("incomplete symbols in tree response"))
	}

	t, err := phlaremodel.UnmarshalTree[phlaremodel.LocationRefName, phlaremodel.LocationRefNameI](report.Tree)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	sortSymbols(t, report.Symbols)

	p.StringTable = report.Symbols.Strings
	p.Mapping = report.Symbols.Mappings[1:]
	p.Location = report.Symbols.Locations[1:]
	p.Function = report.Symbols.Functions[1:]

	otherLocationID := uint64(0)
	otherLocation := func() uint64 {
		if otherLocationID != 0 {
			return otherLocationID
		}
		stringRef := int64(len(p.StringTable))
		p.StringTable = append(p.StringTable, "other")
		funcRef := uint64(len(p.Function) + 1)
		p.Function = append(p.Function, &profilev1.Function{
			Id:         funcRef,
			Name:       stringRef,
			SystemName: stringRef,
		})
		otherLocationID = uint64(len(p.Location) + 1)
		p.Location = append(p.Location, &profilev1.Location{
			Id: otherLocationID,
			Line: []*profilev1.Line{{
				FunctionId: funcRef,
			}},
		})
		return otherLocationID
	}

	// TODO(simonswine): Back this up with better data
	p.Sample = make([]*profilev1.Sample, 0, len(report.Tree)/16)

	t.IterateStacks(func(_ phlaremodel.LocationRefName, self int64, stack []phlaremodel.LocationRefName) {
		if self <= 0 {
			return
		}
		locationIDs := make([]uint64, 0, len(stack))
		for idx, locID := range stack {
			// when we hit an other, we need to reset the stack
			if locID == phlaremodel.OtherLocationRef {
				locationIDs = append(locationIDs, otherLocation())
				continue
			}
			// handle the sentinel location, when it is the root
			if locID == phlaremodel.LocationRefName(0) {
				if idx == len(stack)-1 {
					break
				}
				panic("unexpected sentinel location")
			}
			locationIDs = append(locationIDs, uint64(locID))
		}

		p.Sample = append(p.Sample, &profilev1.Sample{
			LocationId: locationIDs,
			Value:      []int64{self},
		})
	})

	return &p, nil
}

// sortSymbols renumbers the symbols of a tree, and renames the nodes of the
// tree to match. It does so for two reasons:
//
//   - Deterministic responses. Query backends number symbols in the order in
//     which read results arrive, so without it the same data is encoded
//     differently on every run.
//   - Memory. The stacks of the samples make up most of a profile, and small
//     IDs take fewer bytes. Giving the most used locations the smallest IDs
//     can almost halve a large profile, and with it the memory needed to
//     hold the response here and in everything downstream.
//
// Locations are ordered by the number of samples that use them. Functions,
// mappings and strings follow in the order of first use, except for the
// first mapping, which stays first. The hashes of the symbols are not
// reordered.
//
// Two things still depend on the order in which reports were merged: which
// mapping is first, if the reports do not agree on it, and the order of two
// locations that are used equally often and have the same hash.
func sortSymbols(t *phlaremodel.LocationRefNameTree, s *queryv1.TreeSymbols) {
	uses := make([]int, len(s.Locations))
	t.IterateStacks(func(_ phlaremodel.LocationRefName, _ int64, stack []phlaremodel.LocationRefName) {
		for _, ref := range stack {
			if ref > 0 && int(ref) < len(uses) {
				uses[ref]++
			}
		}
	})
	hash := func(ref int) uint64 {
		if ref < len(s.LocationHashes) {
			return s.LocationHashes[ref]
		}
		return 0
	}
	order := make([]int, len(s.Locations))
	for ref := range order {
		order[ref] = ref
	}
	// The first location is a placeholder for "no location" and stays first.
	slices.SortFunc(order[1:], func(a, b int) int {
		return cmp.Or(
			cmp.Compare(uses[b], uses[a]),
			cmp.Compare(hash(a), hash(b)),
			cmp.Compare(a, b),
		)
	})

	renamed := make([]phlaremodel.LocationRefName, len(order))
	locations := make([]*profilev1.Location, len(order))
	for id, ref := range order {
		renamed[ref] = phlaremodel.LocationRefName(id)
		locations[id] = s.Locations[ref]
		locations[id].Id = uint64(id)
	}
	s.Locations = locations
	t.FormatNodeNames(func(ref phlaremodel.LocationRefName) phlaremodel.LocationRefName {
		if ref > 0 && int(ref) < len(renamed) {
			return renamed[ref]
		}
		return ref
	})

	mappingIDs := newFirstUseIDs(len(s.Mappings))
	// By convention the first mapping of a profile is the main binary.
	mappingIDs.id(1)
	functionIDs := newFirstUseIDs(len(s.Functions))
	for _, l := range s.Locations {
		l.MappingId = mappingIDs.id(l.MappingId)
		for _, line := range l.Line {
			line.FunctionId = functionIDs.id(line.FunctionId)
		}
	}
	s.Mappings = inOrder(s.Mappings, mappingIDs.order())
	s.Functions = inOrder(s.Functions, functionIDs.order())

	stringIDs := newFirstUseIDs(len(s.Strings))
	for id, m := range s.Mappings {
		m.Id = uint64(id)
		m.Filename = int64(stringIDs.id(uint64(m.Filename)))
		m.BuildId = int64(stringIDs.id(uint64(m.BuildId)))
	}
	for id, f := range s.Functions {
		f.Id = uint64(id)
		f.Name = int64(stringIDs.id(uint64(f.Name)))
		f.SystemName = int64(stringIDs.id(uint64(f.SystemName)))
		f.Filename = int64(stringIDs.id(uint64(f.Filename)))
	}
	s.Strings = inOrder(s.Strings, stringIDs.order())
}

// firstUseIDs gives out new IDs in the order in which the old IDs are first
// used. ID 0 means "not set" and stays 0.
type firstUseIDs struct {
	ids []uint64 // New ID by old ID; 0 until the old ID is used.
	old []uint64 // Old ID by new ID.
}

func newFirstUseIDs(n int) *firstUseIDs {
	return &firstUseIDs{ids: make([]uint64, n), old: make([]uint64, 1, max(n, 1))}
}

func (f *firstUseIDs) id(old uint64) uint64 {
	if old == 0 || old >= uint64(len(f.ids)) {
		return old
	}
	if f.ids[old] == 0 {
		f.ids[old] = uint64(len(f.old))
		f.old = append(f.old, old)
	}
	return f.ids[old]
}

// order returns the old IDs in the order of their new IDs. IDs that were
// never used come last, in their original order.
func (f *firstUseIDs) order() []uint64 {
	for old := range f.ids {
		f.id(uint64(old))
	}
	return f.old
}

func inOrder[T any](xs []T, order []uint64) []T {
	if len(xs) == 0 {
		return xs
	}
	sorted := make([]T, len(order))
	for i, old := range order {
		sorted[i] = xs[old]
	}
	return sorted
}
