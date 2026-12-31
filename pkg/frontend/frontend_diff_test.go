package frontend

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/require"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockfrontend"
	"github.com/grafana/pyroscope/v2/pkg/util/connectgrpc"
	"github.com/grafana/pyroscope/v2/pkg/util/httpgrpc"
)

type mockRoundTripper struct {
	callback func(ctx context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error)
}

func (m *mockRoundTripper) RoundTripGRPC(ctx context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error) {
	if m.callback != nil {
		return m.callback(ctx, req)
	}
	return &httpgrpc.HTTPResponse{}, errors.New("not implemented")
}

func Test_Frontend_Diff(t *testing.T) {
	limits := mockfrontend.NewMockLimits(t)
	limits.On("MaxFlameGraphNodesDefault", "test").Return(10_000).Maybe()
	limits.On("MaxFlameGraphNodesMax", "test").Return(100_000).Maybe()
	limits.On("MaxQueryLookback", "test").Return(time.Hour * 24).Maybe()
	limits.On("MaxQueryLength", "test").Return(time.Hour).Maybe()
	limits.On("MaxQueryParallelism", "test").Return(100).Maybe()
	limits.On("QuerySplitDuration", "test").Return(time.Hour).Maybe()

	frontend := Frontend{
		limits: limits,
	}

	ctx := user.InjectOrgID(context.Background(), "test")
	now := time.Now().UnixMilli()

	profileType := "memory:inuse_space:bytes:space:byte"

	t.Run("Diff outside of the query window", func(t *testing.T) {
		resp, err := frontend.Diff(
			ctx,
			connect.NewRequest(&querierv1.DiffRequest{
				Left: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         1,
					End:           1000,
				},
				Right: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         2000,
					End:           3000,
				},
			}),
		)
		require.NoError(t, err)
		require.NotNil(t, resp)
	})

	t.Run("Failing left hand side", func(t *testing.T) {
		frontend.GRPCRoundTripper = &mockRoundTripper{callback: func(ctx context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error) {
			return connectgrpc.HandleUnary[querierv1.SelectMergeStacktracesRequest, querierv1.SelectMergeStacktracesResponse](ctx, req, func(ctx context.Context, req *connect.Request[querierv1.SelectMergeStacktracesRequest]) (*connect.Response[querierv1.SelectMergeStacktracesResponse], error) {
				if req.Msg.Start == now {
					return nil, errors.New("left fails")
				}

				return connect.NewResponse(&querierv1.SelectMergeStacktracesResponse{
					Flamegraph: &querierv1.FlameGraph{},
				}), nil
			})
		}}

		_, err := frontend.Diff(
			ctx,
			connect.NewRequest(&querierv1.DiffRequest{
				Left: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         now + 0000,
					End:           now + 1000,
				},
				Right: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         now + 2000,
					End:           now + 3000,
				},
			}),
		)
		require.ErrorContains(t, err, "left fails")
	})

	t.Run("Panicking left hand side", func(t *testing.T) {
		frontend.GRPCRoundTripper = &mockRoundTripper{callback: func(ctx context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error) {
			return connectgrpc.HandleUnary[querierv1.SelectMergeStacktracesRequest, querierv1.SelectMergeStacktracesResponse](ctx, req, func(ctx context.Context, req *connect.Request[querierv1.SelectMergeStacktracesRequest]) (*connect.Response[querierv1.SelectMergeStacktracesResponse], error) {
				if req.Msg.Start == now {
					panic("left panics")
				}
				return connect.NewResponse(&querierv1.SelectMergeStacktracesResponse{
					Flamegraph: &querierv1.FlameGraph{},
				}), nil
			})
		}}

		_, err := frontend.Diff(
			ctx,
			connect.NewRequest(&querierv1.DiffRequest{
				Left: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         now + 0000,
					End:           now + 1000,
				},
				Right: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         now + 2000,
					End:           now + 3000,
				},
			}),
		)
		require.ErrorContains(t, err, "left panics")
	})

	t.Run("simple diff", func(t *testing.T) {
		frontend.GRPCRoundTripper = &mockRoundTripper{callback: func(ctx context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error) {
			return connectgrpc.HandleUnary[querierv1.SelectMergeStacktracesRequest, querierv1.SelectMergeStacktracesResponse](ctx, req, func(ctx context.Context, req *connect.Request[querierv1.SelectMergeStacktracesRequest]) (*connect.Response[querierv1.SelectMergeStacktracesResponse], error) {

				s := new(model.FunctionNameTree)
				s.InsertStack(1, "foo", "bar")

				if req.Msg.Start == now {
					//left
					s.InsertStack(1, "foo", "bar", "baz")
				} else {
					//right
					s.InsertStack(2, "foo", "bar", "buz")
				}

				return connect.NewResponse(&querierv1.SelectMergeStacktracesResponse{
					Flamegraph: model.NewFlameGraph(s, -1),
				}), nil
			})
		}}

		resp, err := frontend.Diff(
			ctx,
			connect.NewRequest(&querierv1.DiffRequest{
				Left: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         now + 0000,
					End:           now + 1000,
				},
				Right: &querierv1.SelectMergeStacktracesRequest{
					ProfileTypeID: profileType,
					LabelSelector: "{}",
					Start:         now + 2000,
					End:           now + 3000,
				},
			}),
		)
		require.NoError(t, err)
		require.Equal(
			t,
			&querierv1.FlameGraphDiff{
				Names: []string{"total", "foo", "bar", "buz", "baz"},
				Total: 5,
				Levels: []*querierv1.Level{
					{Values: []int64{0, 2, 0, 0, 3, 0, 0}},
					{Values: []int64{0, 2, 0, 0, 3, 0, 1}},
					{Values: []int64{0, 2, 1, 0, 3, 1, 2}},
					{Values: []int64{1, 1, 1, 1, 0, 0, 4, 0, 0, 0, 0, 2, 2, 3}},
				},
				LeftTicks:  2,
				RightTicks: 3,
				MaxSelf:    2,
			},
			resp.Msg.Flamegraph,
		)
	})

	t.Run("span-filtered diff", func(t *testing.T) {
		leftSpan := []string{"0000000000000001"}
		rightSpan := []string{"0000000000000002"}
		frontend.GRPCRoundTripper = &mockRoundTripper{callback: func(ctx context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error) {
			return connectgrpc.HandleUnary[querierv1.SelectMergeSpanProfileRequest, querierv1.SelectMergeSpanProfileResponse](ctx, req, func(_ context.Context, req *connect.Request[querierv1.SelectMergeSpanProfileRequest]) (*connect.Response[querierv1.SelectMergeSpanProfileResponse], error) {
				want := rightSpan
				if req.Msg.Start == now {
					want = leftSpan
				}
				if !slices.Equal(req.Msg.SpanSelector, want) {
					return nil, errors.New("unexpected span selector")
				}
				tree := new(model.FunctionNameTree)
				tree.InsertStack(1, "foo")
				return connect.NewResponse(&querierv1.SelectMergeSpanProfileResponse{Tree: tree.Bytes(-1, nil)}), nil
			})
		}}

		resp, err := frontend.Diff(ctx, connect.NewRequest(&querierv1.DiffRequest{
			Left: &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: "{}",
				Start:         now,
				End:           now + 1000,
				Format:        querierv1.ProfileFormat_PROFILE_FORMAT_PPROF,
				SpanSelector:  leftSpan,
			},
			Right: &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: "{}",
				Start:         now + 2000,
				End:           now + 3000,
				Format:        querierv1.ProfileFormat_PROFILE_FORMAT_DOT,
				SpanSelector:  rightSpan,
			},
		}))

		require.NoError(t, err)
		require.NotNil(t, resp.Msg.Flamegraph)
	})
}
