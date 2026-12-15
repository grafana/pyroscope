package queryfrontend

import (
	"context"
	"fmt"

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
func profileFromTree(report *queryv1.TreeReport) (*profilev1.Profile, error) {
	var p profilev1.Profile

	if report.Symbols == nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("symbols not present in tree response"))
	}
	if len(report.Symbols.Mappings) < 1 || len(report.Symbols.Locations) < 1 || len(report.Symbols.Functions) < 1 {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("incomplete symbols in tree response"))
	}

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

	t, err := phlaremodel.UnmarshalTree[phlaremodel.LocationRefName, phlaremodel.LocationRefNameI](report.Tree)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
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
