package readpath

import (
	"context"
	"io"
	"math"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockquerierv1connect"
)

type routerTestSuite struct {
	suite.Suite

	router   *Router
	logger   log.Logger
	registry *prometheus.Registry

	overrides   *mockOverrides
	resolver    *mockSplitTimeResolver
	oldFrontend *mockquerierv1connect.MockQuerierServiceClient
	newFrontend *mockquerierv1connect.MockQuerierServiceClient

	ctx context.Context
}

type mockOverrides struct{ mock.Mock }

func (m *mockOverrides) ReadPathOverrides(tenantID string) Config {
	args := m.Called(tenantID)
	return args.Get(0).(Config)
}

type mockSplitTimeResolver struct{ mock.Mock }

func (m *mockSplitTimeResolver) OldestProfileTime(ctx context.Context, tenantID string) (time.Time, error) {
	args := m.Called(ctx, tenantID)
	return args.Get(0).(time.Time), args.Error(1)
}

func (s *routerTestSuite) SetupTest() {
	s.logger = log.NewLogfmtLogger(io.Discard)
	s.registry = prometheus.NewRegistry()
	s.overrides = new(mockOverrides)
	s.resolver = new(mockSplitTimeResolver)
	s.oldFrontend = new(mockquerierv1connect.MockQuerierServiceClient)
	s.newFrontend = new(mockquerierv1connect.MockQuerierServiceClient)
	s.router = NewRouter(
		s.logger,
		s.overrides,
		s.resolver,
		s.oldFrontend,
		s.newFrontend,
	)
	s.ctx = tenant.InjectTenantID(context.Background(), "tenant-a")
}

func (s *routerTestSuite) BeforeTest(_, _ string) {}

func (s *routerTestSuite) AfterTest(_, _ string) {
	s.overrides.AssertExpectations(s.T())
	s.resolver.AssertExpectations(s.T())
	s.oldFrontend.AssertExpectations(s.T())
	s.newFrontend.AssertExpectations(s.T())
}

func TestRouterSuite(t *testing.T) { suite.Run(t, new(routerTestSuite)) }

func (s *routerTestSuite) Test_FrontendOnly() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{EnableQueryBackend: false})

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	s.oldFrontend.On("LabelNames", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{}))
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_NewFrontendOnly() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{EnableQueryBackend: true})

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	s.newFrontend.On("LabelNames", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{}))
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_Combined_RecoversPanic() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(20, 0)},
	})
	s.oldFrontend.On("LabelNames", mock.Anything, mock.Anything).Panic("boom").Once()
	s.newFrontend.On("LabelNames", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&typesv1.LabelNamesResponse{}), nil).Once()

	_, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{Start: 10, End: 40000}))
	s.Require().ErrorContains(err, "boom")
}

func (s *routerTestSuite) Test_Combined() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(20, 0)},
	})

	req1 := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 10, End: 19999})
	resp1 := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	s.oldFrontend.On("LabelNames", mock.Anything, req1).Return(resp1, nil).Once()

	req2 := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 20000, End: math.MaxInt64})
	resp2 := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"baz", "foo", "qux"}})
	s.newFrontend.On("LabelNames", mock.Anything, req2).Return(resp2, nil).Once()

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"bar", "baz", "foo", "qux"}})
	resp, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{
		Start: 10,
		End:   math.MaxInt64,
	}))

	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_Combined_BeforeSplit() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(20, 0)},
	})

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	req := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 10, End: 10000})
	s.oldFrontend.On("LabelNames", mock.Anything, req).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_Combined_AfterSplit() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(20, 0)},
	})

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	req := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 30000, End: 40000})
	s.newFrontend.On("LabelNames", mock.Anything, req).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_LabelNames() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	req := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 10, End: 10000})
	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"bar", "foo"}})
	s.oldFrontend.On("LabelNames", mock.Anything, mock.Anything).Return(expected, nil).Once()
	s.newFrontend.On("LabelNames", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_LabelValues() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	req := connect.NewRequest(&typesv1.LabelValuesRequest{Start: 10, End: 10000})
	expected := connect.NewResponse(&typesv1.LabelValuesResponse{Names: []string{"bar", "foo"}})
	s.oldFrontend.On("LabelValues", mock.Anything, mock.Anything).Return(expected, nil).Once()
	s.newFrontend.On("LabelValues", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.LabelValues(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_Series() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	req := connect.NewRequest(&querierv1.SeriesRequest{Start: 10, End: 10000})
	expected := connect.NewResponse(&querierv1.SeriesResponse{
		LabelsSet: []*typesv1.Labels{
			{Labels: []*typesv1.LabelPair{{Name: "foo", Value: "bar"}}},
		},
	})

	s.oldFrontend.On("Series", mock.Anything, mock.Anything).Return(expected, nil).Once()
	s.newFrontend.On("Series", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.Series(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_SelectMergeStacktraces_Pprof() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	profileType, err := model.ParseProfileTypeSelector("process_cpu:cpu:nanoseconds:cpu:nanoseconds")
	s.Require().NoError(err)
	makeProfile := func(value int64) *querierv1.SelectMergeStacktracesResponse {
		tree := new(model.FunctionNameTree)
		tree.InsertStack(value, "foo")
		return &querierv1.SelectMergeStacktracesResponse{
			Pprof: &querierv1.PprofProfile{Profile: pprof.FromTree(tree, profileType, 0)},
		}
	}

	spanSelector := []string{"0000000000000001"}
	matchRequest := mock.MatchedBy(func(req *connect.Request[querierv1.SelectMergeStacktracesRequest]) bool {
		return req.Msg.Format == querierv1.ProfileFormat_PROFILE_FORMAT_PPROF &&
			slices.Equal(req.Msg.SpanSelector, spanSelector)
	})
	s.oldFrontend.On("SelectMergeStacktraces", mock.Anything, matchRequest).
		Return(connect.NewResponse(makeProfile(1)), nil).Once()
	s.newFrontend.On("SelectMergeStacktraces", mock.Anything, matchRequest).
		Return(connect.NewResponse(makeProfile(2)), nil).Once()

	resp, err := s.router.SelectMergeStacktraces(s.ctx, connect.NewRequest(&querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
		Start:         10,
		End:           10000,
		Format:        querierv1.ProfileFormat_PROFILE_FORMAT_PPROF,
		SpanSelector:  spanSelector,
	}))

	s.Require().NoError(err)
	s.Require().NotNil(resp.Msg.GetPprof().GetProfile())
	s.Require().Len(resp.Msg.Pprof.Profile.Sample, 1)
	s.Equal([]int64{3}, resp.Msg.Pprof.Profile.Sample[0].Value)
}

func (s *routerTestSuite) Test_SelectMergeStacktraces_PprofRejectsMissingPayload() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	s.oldFrontend.On("SelectMergeStacktraces", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&querierv1.SelectMergeStacktracesResponse{
			Flamegraph: &querierv1.FlameGraph{},
		}), nil).Once()
	s.newFrontend.On("SelectMergeStacktraces", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&querierv1.SelectMergeStacktracesResponse{
			Pprof: &querierv1.PprofProfile{},
		}), nil).Once()

	_, err := s.router.SelectMergeStacktraces(s.ctx, connect.NewRequest(&querierv1.SelectMergeStacktracesRequest{
		Start:  10,
		End:    10000,
		Format: querierv1.ProfileFormat_PROFILE_FORMAT_PPROF,
	}))

	s.Require().ErrorContains(err, "old read path returned no pprof profile")
}

func (s *routerTestSuite) Test_TimeSeries_Limit() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	one := int64(1)
	req := connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 10, End: 10000, Limit: &one})
	expected := connect.NewResponse(&querierv1.SelectSeriesResponse{
		Series: []*typesv1.Series{
			{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 3}}},
		},
	})

	s.oldFrontend.On("SelectSeries",
		mock.Anything, connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 10, End: 4999})).
		Return(connect.NewResponse(&querierv1.SelectSeriesResponse{
			Series: []*typesv1.Series{
				{Labels: model.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
				{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 2}}},
			}}), nil).Once()

	s.newFrontend.On("SelectSeries",
		mock.Anything, connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 5000, End: 10000})).
		Return(connect.NewResponse(&querierv1.SelectSeriesResponse{
			Series: []*typesv1.Series{
				{Labels: model.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
				{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
			}}), nil).Once()

	resp, err := s.router.SelectSeries(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_TimeSeries_Limit_NewFrontendOnly() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend: true,
	})

	one := int64(1)
	req := connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 10, End: 10000, Limit: &one})
	expected := connect.NewResponse(&querierv1.SelectSeriesResponse{
		Series: []*typesv1.Series{
			{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 3}}},
		},
	})

	s.newFrontend.On("SelectSeries", mock.Anything, req).Return(expected, nil).Once()
	resp, err := s.router.SelectSeries(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_TimeSeries_Limit_OldFrontendOnly() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{})

	one := int64(1)
	req := connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 10, End: 10000, Limit: &one})
	expected := connect.NewResponse(&querierv1.SelectSeriesResponse{
		Series: []*typesv1.Series{
			{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 3}}},
		},
	})

	s.oldFrontend.On("SelectSeries", mock.Anything, req).Return(expected, nil).Once()
	resp, err := s.router.SelectSeries(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_TimeSeries_NoLimit() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(5, 0)},
	})

	req := connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 10, End: 10000})
	expected := connect.NewResponse(&querierv1.SelectSeriesResponse{
		Series: []*typesv1.Series{
			{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 3}}},
			{Labels: model.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 2}}},
		},
	})

	s.oldFrontend.On("SelectSeries",
		mock.Anything, connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 10, End: 4999})).
		Return(connect.NewResponse(&querierv1.SelectSeriesResponse{
			Series: []*typesv1.Series{
				{Labels: model.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
				{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 2}}},
			}}), nil).Once()

	s.newFrontend.On("SelectSeries",
		mock.Anything, connect.NewRequest(&querierv1.SelectSeriesRequest{Start: 5000, End: 10000})).
		Return(connect.NewResponse(&querierv1.SelectSeriesResponse{
			Series: []*typesv1.Series{
				{Labels: model.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
				{Labels: model.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
			}}), nil).Once()

	resp, err := s.router.SelectSeries(s.ctx, req)
	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) TestTimeSeriesAnomalies_V2Only() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{EnableQueryBackend: true})
	req := connect.NewRequest(&querierv1.QueryAnomaliesRequest{
		Start: 10000, End: 20000,
		AnomalyTypes: []querierv1.AnomalyType{querierv1.AnomalyType_ANOMALY_TYPE_TIME_SERIES},
		TimeSeries:   &querierv1.AnomalyTimeSeriesRequest{Step: 1},
	})
	expected := connect.NewResponse(&querierv1.QueryAnomaliesResponse{})
	s.newFrontend.On("QueryAnomalies", mock.Anything, req).Return(expected, nil).Once()

	resp, err := s.router.QueryAnomalies(s.ctx, req)
	s.Require().NoError(err)
	s.Equal(expected, resp)
}

func (s *routerTestSuite) TestTimeSeriesAnomalies_RejectsV1AndHybridRanges() {
	for _, tc := range []struct {
		name   string
		config Config
	}{
		{name: "v1"},
		{name: "hybrid", config: Config{EnableQueryBackend: true, EnableQueryBackendFrom: QueryBackendFrom{Time: time.Unix(15, 0)}}},
	} {
		s.Run(tc.name, func() {
			s.overrides.On("ReadPathOverrides", "tenant-a").Return(tc.config)
			_, err := s.router.QueryAnomalies(s.ctx, connect.NewRequest(&querierv1.QueryAnomaliesRequest{
				Start: 10000, End: 20000,
				AnomalyTypes: []querierv1.AnomalyType{querierv1.AnomalyType_ANOMALY_TYPE_TIME_SERIES},
				TimeSeries:   &querierv1.AnomalyTimeSeriesRequest{Step: 1},
			}))
			s.Require().Error(err)
			s.Equal(connect.CodeUnimplemented, connect.CodeOf(err))
		})
	}
}

func (s *routerTestSuite) Test_Auto_ResolvesFromMetastore() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Auto: true},
	})
	s.resolver.On("OldestProfileTime", mock.Anything, "tenant-a").Return(time.Unix(20, 0), nil)

	req1 := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 10, End: 19999})
	resp1 := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	s.oldFrontend.On("LabelNames", mock.Anything, req1).Return(resp1, nil).Once()

	req2 := connect.NewRequest(&typesv1.LabelNamesRequest{Start: 20000, End: math.MaxInt64})
	resp2 := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"baz", "foo", "qux"}})
	s.newFrontend.On("LabelNames", mock.Anything, req2).Return(resp2, nil).Once()

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"bar", "baz", "foo", "qux"}})
	resp, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{
		Start: 10,
		End:   math.MaxInt64,
	}))

	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_Auto_FallbackOnError() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Auto: true},
	})
	s.resolver.On("OldestProfileTime", mock.Anything, "tenant-a").
		Return(time.Time{}, context.DeadlineExceeded)

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	s.oldFrontend.On("LabelNames", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{
		Start: 10,
		End:   math.MaxInt64,
	}))

	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}

func (s *routerTestSuite) Test_Auto_NoV2Data_FallsBackToOldFrontend() {
	s.overrides.On("ReadPathOverrides", "tenant-a").Return(Config{
		EnableQueryBackend:     true,
		EnableQueryBackendFrom: QueryBackendFrom{Auto: true},
	})
	s.resolver.On("OldestProfileTime", mock.Anything, "tenant-a").
		Return(time.Time{}, ErrNoV2Data)

	expected := connect.NewResponse(&typesv1.LabelNamesResponse{Names: []string{"foo", "bar"}})
	s.oldFrontend.On("LabelNames", mock.Anything, mock.Anything).Return(expected, nil).Once()

	resp, err := s.router.LabelNames(s.ctx, connect.NewRequest(&typesv1.LabelNamesRequest{
		Start: 10,
		End:   math.MaxInt64,
	}))

	s.Require().NoError(err)
	s.Assert().Equal(expected, resp)
}
