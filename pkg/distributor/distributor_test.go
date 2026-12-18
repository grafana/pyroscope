package distributor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	pushv1 "github.com/grafana/pyroscope/api/gen/proto/go/push/v1"
	"github.com/grafana/pyroscope/api/gen/proto/go/push/v1/pushv1connect"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	connectapi "github.com/grafana/pyroscope/v2/pkg/api/connect"
	"github.com/grafana/pyroscope/v2/pkg/clientpool"
	"github.com/grafana/pyroscope/v2/pkg/distributor/annotation"
	"github.com/grafana/pyroscope/v2/pkg/distributor/ingestlimits"
	distributormodel "github.com/grafana/pyroscope/v2/pkg/distributor/model"
	"github.com/grafana/pyroscope/v2/pkg/distributor/sampling"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/model/profileid"
	pprof2 "github.com/grafana/pyroscope/v2/pkg/pprof"
	pproftesthelper "github.com/grafana/pyroscope/v2/pkg/pprof/testhelper"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/testhelper"
	"github.com/grafana/pyroscope/v2/pkg/util"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

var ringConfig = util.CommonRingConfig{
	KVStore:      kv.Config{Store: "inmemory"},
	InstanceID:   "foo",
	InstancePort: 8080,
	InstanceAddr: "127.0.0.1",
	ListenPort:   8080,
}

var (
	clientOptions  = append(connectapi.DefaultClientOptions(), connect.WithInterceptors(tenant.NewAuthInterceptor(true)))
	handlerOptions = append(connectapi.DefaultHandlerOptions(), connect.WithInterceptors(tenant.NewAuthInterceptor(true)))
)

type poolFactory struct {
	f func(addr string) (client.PoolClient, error)
}

func (pf *poolFactory) FromInstance(inst ring.InstanceDesc) (client.PoolClient, error) {
	return pf.f(inst.Addr)
}

func newTestDistributor(t testing.TB, logger log.Logger, overrides *validation.Overrides) (*Distributor, *fakeIngester, error) {
	ing := newFakeIngester(t, false)
	d, err := New(Config{
		DistributorRing: ringConfig,
	}, testhelper.NewMockRing([]ring.InstanceDesc{
		{Addr: "foo"},
	}, 3), &poolFactory{func(addr string) (client.PoolClient, error) {
		return ing, nil
	}}, overrides, nil, logger, nil, nil)
	return d, ing, err
}

func NewTestDistributor(t testing.TB, logger log.Logger, overrides *validation.Overrides) (*Distributor, error) {
	d, _, err := newTestDistributor(t, logger, overrides)
	return d, err
}

func Test_ConnectPush(t *testing.T) {
	mux := http.NewServeMux()
	d, ing, err := newTestDistributor(t,
		log.NewLogfmtLogger(os.Stdout),
		newOverrides(t),
	)

	require.NoError(t, err)
	mux.Handle(pushv1connect.NewPusherServiceHandler(d, handlerOptions...))
	s := httptest.NewServer(mux)
	defer s.Close()

	client := pushv1connect.NewPusherServiceClient(http.DefaultClient, s.URL, clientOptions...)
	resp, err := client.Push(tenant.InjectTenantID(context.Background(), "foo"), connect.NewRequest(&pushv1.PushRequest{
		Series: []*pushv1.RawProfileSeries{
			{
				Labels: []*typesv1.LabelPair{
					{Name: "cluster", Value: "us-central1"},
					{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
					{Name: "__name__", Value: "cpu"},
				},
				Samples: []*pushv1.RawSample{
					{
						RawProfile: collectTestProfileBytes(t),
					},
				},
			},
		},
	}))
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, 3, len(ing.requests[0].Series))
}

func Test_Replication(t *testing.T) {
	ingesters := map[string]*fakeIngester{
		"1": newFakeIngester(t, false),
		"2": newFakeIngester(t, false),
		"3": newFakeIngester(t, true),
	}
	ctx := tenant.InjectTenantID(context.Background(), "foo")
	req := connect.NewRequest(&pushv1.PushRequest{
		Series: []*pushv1.RawProfileSeries{
			{
				Labels: []*typesv1.LabelPair{
					{Name: "cluster", Value: "us-central1"},
					{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
					{Name: "__name__", Value: "cpu"},
				},
				Samples: []*pushv1.RawSample{
					{
						RawProfile: collectTestProfileBytes(t),
					},
				},
			},
		},
	})
	d, err := New(Config{DistributorRing: ringConfig}, testhelper.NewMockRing([]ring.InstanceDesc{
		{Addr: "1"},
		{Addr: "2"},
		{Addr: "3"},
	}, 3), &poolFactory{f: func(addr string) (client.PoolClient, error) {
		return ingesters[addr], nil
	}}, newOverrides(t), nil, log.NewLogfmtLogger(os.Stdout), nil, nil)
	require.NoError(t, err)
	// only 1 ingester failing should be fine.
	resp, err := d.Push(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	// 2 ingesters failing with a replication of 3 should return an error.
	ingesters["2"].fail = true
	resp, err = d.Push(ctx, req)
	require.Error(t, err)
	require.Nil(t, resp)
}

func TestPush_DeterministicProfileIDs(t *testing.T) {
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		defaults.ProfileIDDeterministic = true
	})
	d, ing, err := newTestDistributor(t, log.NewNopLogger(), overrides)
	require.NoError(t, err)

	profile := collectTestProfileBytes(t)
	parsed, err := pprof2.RawFromBytes(profile)
	require.NoError(t, err)
	labels := []*typesv1.LabelPair{
		{Name: "__name__", Value: "cpu"},
		{Name: phlaremodel.LabelNameServiceName, Value: "service"},
	}
	ctx := trace.ContextWithSpanContext(
		tenant.InjectTenantID(context.Background(), "tenant"),
		trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{15: 1},
			SpanID:  trace.SpanID{7: 1},
		}),
	)
	_, err = d.Push(ctx, connect.NewRequest(&pushv1.PushRequest{Series: []*pushv1.RawProfileSeries{{
		Labels:  labels,
		Samples: []*pushv1.RawSample{{RawProfile: profile}, {RawProfile: profile}},
	}}}))
	require.NoError(t, err)

	ids := make(map[string]struct{})
	for _, request := range ing.requests {
		for _, series := range request.Series {
			for _, sample := range series.Samples {
				ids[sample.ID] = struct{}{}
			}
		}
	}
	expectedID, source := profileid.Generate("tenant", "cpu", labels, parsed.TimeNanos, "00000000000000000000000000000001")
	require.Equal(t, profileid.SourceTimestamp, source)
	require.Equal(t, map[string]struct{}{expectedID.String(): {}}, ids)
}

func TestEnsureProfileIDs_Metrics(t *testing.T) {
	metrics := newMetrics(prometheus.NewRegistry())
	d := &Distributor{
		limits: validation.MockOverrides(func(defaults *validation.Limits, _ map[string]*validation.Limits) {
			defaults.ProfileIDDeterministic = true
		}),
		metrics: metrics,
	}
	labels := []*typesv1.LabelPair{{Name: ProfileName, Value: "cpu"}}
	withTimestamp := &distributormodel.ProfileSeries{Labels: labels, OriginalTimeNanos: 1000}
	withTraceID := &distributormodel.ProfileSeries{Labels: labels}
	withoutTimestampOrTraceID := &distributormodel.ProfileSeries{Labels: labels}
	userSupplied := &distributormodel.ProfileSeries{Labels: labels, ID: uuid.NewString()}

	d.ensureProfileIDs("tenant", "00000000000000000000000000000001", []*distributormodel.ProfileSeries{withTimestamp, withTraceID, userSupplied})
	d.ensureProfileIDs("tenant", "", []*distributormodel.ProfileSeries{withoutTimestampOrTraceID})

	assert.NotEmpty(t, withTimestamp.ID)
	assert.NotEmpty(t, withTraceID.ID)
	assert.NotEmpty(t, withoutTimestampOrTraceID.ID)
	assert.NotEmpty(t, userSupplied.ID)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.profileIDGeneration.WithLabelValues(string(profileid.SourceUserSupplied))))
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.profileIDGeneration.WithLabelValues(string(profileid.SourceTimestamp))))
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.profileIDGeneration.WithLabelValues(string(profileid.SourceTraceID))))
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.profileIDGeneration.WithLabelValues(string(profileid.SourceRandom))))
}

func TestPushBatch_NoUpstreamTraceUsesRandomID(t *testing.T) {
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		defaults.ProfileIDDeterministic = true
	})
	d, _, err := newTestDistributor(t, log.NewNopLogger(), overrides)
	require.NoError(t, err)

	series := &distributormodel.ProfileSeries{Labels: []*typesv1.LabelPair{{Name: ProfileName, Value: "cpu"}}}
	localTraceCtx := trace.ContextWithSpanContext(tenant.InjectTenantID(context.Background(), "tenant"), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{15: 1},
		SpanID:  trace.SpanID{7: 1},
	}))
	err = d.PushBatch(localTraceCtx, &distributormodel.PushRequest{Series: []*distributormodel.ProfileSeries{series}})
	require.Error(t, err) // The profile is intentionally incomplete.

	assert.NotEmpty(t, series.ID)
	assert.Equal(t, 1.0, testutil.ToFloat64(d.metrics.profileIDGeneration.WithLabelValues(string(profileid.SourceRandom))))
	assert.Zero(t, testutil.ToFloat64(d.metrics.profileIDGeneration.WithLabelValues(string(profileid.SourceTraceID))))
}

func TestPush_InvalidProfileIDIsNormalized(t *testing.T) {
	d, ing, err := newTestDistributor(t, log.NewNopLogger(), newOverrides(t))
	require.NoError(t, err)

	_, err = d.Push(tenant.InjectTenantID(context.Background(), "tenant"), connect.NewRequest(&pushv1.PushRequest{
		Series: []*pushv1.RawProfileSeries{{
			Labels:  []*typesv1.LabelPair{{Name: "__name__", Value: "cpu"}},
			Samples: []*pushv1.RawSample{{RawProfile: collectTestProfileBytes(t), ID: "not-a-uuid"}},
		}},
	}))
	require.NoError(t, err)
	require.Len(t, ing.requests, 1)
	_, err = uuid.Parse(ing.requests[0].Series[0].Samples[0].ID)
	assert.NoError(t, err)
}

func TestAggregate_IdentifiedProfileIsNotAggregated(t *testing.T) {
	d, _, err := newTestDistributor(t, log.NewNopLogger(), newOverrides(t))
	require.NoError(t, err)

	aggregated, err := d.aggregate(context.Background(), &distributormodel.ProfileSeries{ID: uuid.NewString()})
	require.NoError(t, err)
	assert.False(t, aggregated)
}

func Test_Subservices(t *testing.T) {
	ing := newFakeIngester(t, false)
	d, err := New(Config{
		PoolConfig:      clientpool.PoolConfig{ClientCleanupPeriod: 1 * time.Second},
		DistributorRing: ringConfig,
	}, testhelper.NewMockRing([]ring.InstanceDesc{
		{Addr: "foo"},
	}, 1), &poolFactory{f: func(addr string) (client.PoolClient, error) {
		return ing, nil
	}}, newOverrides(t), nil, log.NewLogfmtLogger(os.Stdout), nil, nil)

	require.NoError(t, err)
	require.NoError(t, d.StartAsync(context.Background()))
	require.Eventually(t, func() bool {
		fmt.Println(d.State())
		return d.State() == services.Running && d.pool.State() == services.Running
	}, 5*time.Second, 100*time.Millisecond)
	d.StopAsync()
	require.Eventually(t, func() bool {
		fmt.Println(d.State())
		return d.State() == services.Terminated && d.pool.State() == services.Terminated
	}, 5*time.Second, 100*time.Millisecond)
}

func collectTestProfileBytes(t *testing.T) []byte {
	t.Helper()

	buf := bytes.NewBuffer(nil)
	require.NoError(t, pprof.WriteHeapProfile(buf))
	return buf.Bytes()
}

func hugeProfileBytes(t *testing.T) []byte {
	t.Helper()
	b := pproftesthelper.NewProfileBuilderWithLabels(time.Now().UnixNano(), nil)
	p := b.CPUProfile()
	for i := 0; i < 10_000; i++ {
		p.ForStacktraceString(fmt.Sprintf("my_%d", i), "other").AddSamples(1)
	}
	bs, err := p.MarshalVT()
	require.NoError(t, err)
	return bs
}

type fakeIngester struct {
	t        testing.TB
	requests []*pushv1.PushRequest
	fail     bool
	testhelper.FakePoolClient

	mtx sync.Mutex
}

func (i *fakeIngester) List(ctx context.Context, in *grpc_health_v1.HealthListRequest, opts ...grpc.CallOption) (*grpc_health_v1.HealthListResponse, error) {
	return nil, errors.New("not implemented")
}

func (i *fakeIngester) Push(_ context.Context, req *connect.Request[pushv1.PushRequest]) (*connect.Response[pushv1.PushResponse], error) {
	i.mtx.Lock()
	defer i.mtx.Unlock()
	i.requests = append(i.requests, req.Msg)
	if i.fail {
		return nil, errors.New("foo")
	}
	res := connect.NewResponse(&pushv1.PushResponse{})
	return res, nil
}

func newFakeIngester(t testing.TB, fail bool) *fakeIngester {
	return &fakeIngester{t: t, fail: fail}
}

func Test_Limits(t *testing.T) {
	type testCase struct {
		description              string
		warmupReq                *pushv1.PushRequest
		warmupError              string
		pushReq                  *pushv1.PushRequest
		overrides                *validation.Overrides
		expectedCode             connect.Code
		expectedValidationReason validation.Reason
	}

	newPush := func(profile []byte, extraLabels ...*typesv1.LabelPair) *pushv1.PushRequest {
		return &pushv1.PushRequest{Series: []*pushv1.RawProfileSeries{{
			Labels: append([]*typesv1.LabelPair{
				{Name: "__name__", Value: "cpu"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
			}, extraLabels...),
			Samples: []*pushv1.RawSample{{RawProfile: profile}},
		}}}
	}
	smallProfile := collectTestProfileBytes(t)
	smallPush := func() *pushv1.PushRequest {
		return newPush(smallProfile, &typesv1.LabelPair{Name: "cluster", Value: "us-central1"})
	}
	smallProfileUncompressed := float64(uncompressedProfileSize(t, smallPush()))
	hugeProfile := hugeProfileBytes(t)
	hugeProfileUncompressed := float64(uncompressedProfileSize(t, newPush(hugeProfile)))

	testCases := []testCase{
		{
			description: "rate_limit",
			warmupReq:   smallPush(),
			pushReq:     smallPush(),
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionRateMB = 0.0001
				// Allow 1 profile in the burst bucket, but < 2 profiles so the second immediate push is rate-limited.
				l.IngestionBurstSizeMB = (smallProfileUncompressed * 1.5) / (1024 * 1024)
				tenantLimits["user-1"] = l
			}),
			expectedCode:             connect.CodeResourceExhausted,
			expectedValidationReason: validation.RateLimited,
		},
		{
			description: "burst_size_limit",
			pushReq:     smallPush(),
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionRateMB = 0.0150
				l.IngestionBurstSizeMB = 0.0015
				tenantLimits["user-1"] = l
			}),
			expectedCode:             connect.CodeInvalidArgument,
			expectedValidationReason: validation.RateLimited,
		},
		{
			description: "rate_limit_invalid_profile",
			warmupReq:   newPush(hugeProfile),
			warmupError: "exceeds the samples count limit",
			pushReq:     newPush(hugeProfile),
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionRateMB = 0.0001
				l.IngestionBurstSizeMB = (hugeProfileUncompressed * 1.5) / (1024 * 1024)
				l.MaxProfileStacktraceSamples = 100
				tenantLimits["user-1"] = l
			}),
			expectedCode:             connect.CodeResourceExhausted,
			expectedValidationReason: validation.RateLimited,
		},
		{
			description: "burst_size_limit_invalid_profile",
			pushReq:     newPush(hugeProfile),
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionBurstSizeMB = 0.0015
				l.MaxProfileStacktraceSamples = 100
				tenantLimits["user-1"] = l
			}),
			expectedCode:             connect.CodeInvalidArgument,
			expectedValidationReason: validation.RateLimited,
		},
		{
			description: "labels_limit",
			pushReq:     newPush(smallProfile, &typesv1.LabelPair{Name: "clusterdddwqdqdqdqdqdqw", Value: "us-central1"}),
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.MaxLabelNameLength = 12
				tenantLimits["user-1"] = l
			}),
			expectedCode:             connect.CodeInvalidArgument,
			expectedValidationReason: validation.LabelNameTooLong,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.description, func(t *testing.T) {
			mux := http.NewServeMux()
			ing := newFakeIngester(t, false)
			d, err := New(Config{
				DistributorRing: ringConfig,
			}, testhelper.NewMockRing([]ring.InstanceDesc{
				{Addr: "foo"},
			}, 3), &poolFactory{f: func(addr string) (client.PoolClient, error) {
				return ing, nil
			}}, tc.overrides, nil, log.NewLogfmtLogger(os.Stdout), nil, nil)

			require.NoError(t, err)

			mux.Handle(pushv1connect.NewPusherServiceHandler(d, handlerOptions...))
			s := httptest.NewServer(mux)
			defer s.Close()

			client := pushv1connect.NewPusherServiceClient(http.DefaultClient, s.URL, clientOptions...)
			if tc.warmupReq != nil {
				_, err := client.Push(tenant.InjectTenantID(context.Background(), "user-1"), connect.NewRequest(tc.warmupReq))
				if tc.warmupError == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.warmupError)
					require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
				}
			}

			expectedMetricDelta := map[prometheus.Collector]float64{
				validation.DiscardedBytes.WithLabelValues(string(tc.expectedValidationReason), "user-1"): float64(uncompressedProfileSize(t, tc.pushReq)),
				// todo make sure pyroscope_distributor_received_decompressed_bytes_sum is not incremented
			}
			m1 := metricsDump(expectedMetricDelta)

			resp, err := client.Push(tenant.InjectTenantID(context.Background(), "user-1"), connect.NewRequest(tc.pushReq))
			require.Error(t, err)
			require.Equal(t, tc.expectedCode, connect.CodeOf(err))
			require.Nil(t, resp)
			expectMetricsChange(t, m1, metricsDump(expectedMetricDelta), expectedMetricDelta)
		})
	}
}

func Test_Sessions_Limit(t *testing.T) {
	type testCase struct {
		description    string
		seriesLabels   phlaremodel.Labels
		expectedLabels phlaremodel.Labels
		maxSessions    int
	}

	testCases := []testCase{
		{
			description: "session_disabled",
			seriesLabels: []*typesv1.LabelPair{
				{Name: "cluster", Value: "us-central1"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
				{Name: phlaremodel.LabelNameSessionID, Value: phlaremodel.SessionID(1).String()},
				{Name: "__name__", Value: "cpu"},
			},
			expectedLabels: []*typesv1.LabelPair{
				{Name: "cluster", Value: "us-central1"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
				{Name: "__name__", Value: "cpu"},
			},
			maxSessions: 0,
		},
		{
			description: "session_limited",
			seriesLabels: []*typesv1.LabelPair{
				{Name: "cluster", Value: "us-central1"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
				{Name: phlaremodel.LabelNameSessionID, Value: phlaremodel.SessionID(4).String()},
				{Name: "__name__", Value: "cpu"},
			},
			expectedLabels: []*typesv1.LabelPair{
				{Name: "cluster", Value: "us-central1"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
				{Name: phlaremodel.LabelNameSessionID, Value: phlaremodel.SessionID(1).String()},
				{Name: "__name__", Value: "cpu"},
			},
			maxSessions: 3,
		},
		{
			description: "session_not_specified",
			seriesLabels: []*typesv1.LabelPair{
				{Name: "cluster", Value: "us-central1"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
				{Name: "__name__", Value: "cpu"},
			},
			expectedLabels: []*typesv1.LabelPair{
				{Name: "cluster", Value: "us-central1"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
				{Name: "__name__", Value: "cpu"},
			},
			maxSessions: 3,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.description, func(t *testing.T) {
			ing := newFakeIngester(t, false)
			d, err := New(
				Config{DistributorRing: ringConfig},
				testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
				&poolFactory{f: func(addr string) (client.PoolClient, error) { return ing, nil }},
				validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
					l := validation.MockDefaultLimits()
					l.MaxSessionsPerSeries = tc.maxSessions
					tenantLimits["user-1"] = l
				}), nil, log.NewLogfmtLogger(os.Stdout), nil, nil)

			require.NoError(t, err)
			limit := d.limits.MaxSessionsPerSeries("user-1")
			assert.Equal(t, tc.expectedLabels, d.limitMaxSessionsPerSeries(limit, tc.seriesLabels))
		})
	}
}

func Test_IngestLimits(t *testing.T) {
	type testCase struct {
		description        string
		pushReq            *distributormodel.PushRequest
		overrides          *validation.Overrides
		verifyExpectations func(t *testing.T, err error, req *distributormodel.PushRequest)
	}

	testCases := []testCase{
		{
			description: "ingest_limit_reached_no_series",
			pushReq:     &distributormodel.PushRequest{},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   true,
					Sampling: ingestlimits.SamplingConfig{
						NumRequests: 0,
						Period:      time.Minute,
					},
				}
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.Error(t, err)
				require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			},
		},
		{
			description: "ingest_limit_reached_no_profile",
			pushReq:     &distributormodel.PushRequest{Series: []*distributormodel.ProfileSeries{{}}},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   true,
					Sampling: ingestlimits.SamplingConfig{
						NumRequests: 0,
						Period:      time.Minute,
					},
				}
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.Error(t, err)
				require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			},
		},
		{
			description: "ingest_limit_reached",
			pushReq: &distributormodel.PushRequest{Series: []*distributormodel.ProfileSeries{{
				Profile: pprof2.RawFromProto(testProfile(1)),
			}}},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   true,
					Sampling: ingestlimits.SamplingConfig{
						NumRequests: 0,
						Period:      time.Minute,
					},
				}
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.Error(t, err)
				require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
			},
		},
		{
			description: "ingest_limit_reached_sampling",
			pushReq: &distributormodel.PushRequest{
				Series: []*distributormodel.ProfileSeries{
					{
						Labels: []*typesv1.LabelPair{
							{Name: "__name__", Value: "cpu"},
							{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
						},
						Profile: pprof2.RawFromProto(testProfile(1)),
					},
				},
			},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   true,
					Sampling: ingestlimits.SamplingConfig{
						NumRequests: 1,
						Period:      time.Minute,
					},
				}
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.NoError(t, err)
				require.Equal(t, 1, len(req.Series[0].Annotations))
				// annotations are json encoded and contain some of the limit config fields
				require.True(t, strings.Contains(req.Series[0].Annotations[0].Value, "\"periodLimitMb\":128"))
			},
		},
		{
			description: "ingest_limit_reached_with_sampling_error",
			pushReq: &distributormodel.PushRequest{
				Series: []*distributormodel.ProfileSeries{
					{
						Labels: []*typesv1.LabelPair{
							{Name: "__name__", Value: "cpu"},
							{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
						},
						Profile: pprof2.RawFromProto(testProfile(1)),
					},
				},
			},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   true,
					Sampling: ingestlimits.SamplingConfig{
						NumRequests: 0,
						Period:      time.Minute,
					},
				}
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.Error(t, err)
				require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
				require.Empty(t, req.Series[0].Annotations)
			},
		},
		{
			description: "ingest_limit_reached_with_multiple_usage_groups",
			pushReq: &distributormodel.PushRequest{
				Series: []*distributormodel.ProfileSeries{
					{
						Labels: []*typesv1.LabelPair{
							{Name: "__name__", Value: "cpu"},
							{Name: phlaremodel.LabelNameServiceName, Value: "svc1"},
						},
						RawProfile: collectTestProfileBytes(t),
						Profile: pprof2.RawFromProto(&profilev1.Profile{
							Sample: []*profilev1.Sample{{
								Value: []int64{1},
							}},
							StringTable: []string{""},
						}),
					},
					{
						Labels: []*typesv1.LabelPair{
							{Name: "__name__", Value: "cpu"},
							{Name: phlaremodel.LabelNameServiceName, Value: "svc2"},
						},
						Profile: pprof2.RawFromProto(testProfile(1)),
					},
				},
			},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   false,
					UsageGroups: map[string]ingestlimits.UsageGroup{
						"group-1": {
							PeriodLimitMb: 64,
							LimitReached:  true,
						},
						"group-2": {
							PeriodLimitMb: 32,
							LimitReached:  true,
						},
					},
				}
				usageGroupCfg, err := validation.NewUsageGroupConfig(map[string]string{
					"group-1": "{service_name=\"svc1\"}",
					"group-2": "{service_name=\"svc2\"}",
				})
				require.NoError(t, err)
				l.DistributorUsageGroups = usageGroupCfg
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.Error(t, err)
				require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
				require.Empty(t, req.Series[0].Annotations)
				require.Empty(t, req.Series[1].Annotations)
			},
		},
		{
			description: "ingest_limit_reached_with_sampling_and_usage_groups",
			pushReq: &distributormodel.PushRequest{
				Series: []*distributormodel.ProfileSeries{
					{
						Labels: []*typesv1.LabelPair{
							{Name: "__name__", Value: "cpu"},
							{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
						},
						Profile: pprof2.RawFromProto(testProfile(1)),
					},
				},
			},
			overrides: validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionLimit = &ingestlimits.Config{
					PeriodType:     "hour",
					PeriodLimitMb:  128,
					LimitResetTime: 1737721086,
					LimitReached:   true,
					Sampling: ingestlimits.SamplingConfig{
						NumRequests: 100,
						Period:      time.Minute,
					},
					UsageGroups: map[string]ingestlimits.UsageGroup{
						"group-1": {
							PeriodLimitMb: 64,
							LimitReached:  true,
						},
					},
				}
				usageGroupCfg, err := validation.NewUsageGroupConfig(map[string]string{
					"group-1": "{service_name=\"svc\"}",
				})
				require.NoError(t, err)
				l.DistributorUsageGroups = usageGroupCfg
				tenantLimits["user-1"] = l
			}),
			verifyExpectations: func(t *testing.T, err error, req *distributormodel.PushRequest) {
				require.NoError(t, err)
				require.Len(t, req.Series[0].Annotations, 2)
				assert.Contains(t, req.Series[0].Annotations[0].Value, "\"periodLimitMb\":128")
				assert.Contains(t, req.Series[0].Annotations[1].Value, "\"usageGroup\":\"group-1\"")
				assert.Contains(t, req.Series[0].Annotations[1].Value, "\"periodLimitMb\":64")
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ing := newFakeIngester(t, false)
			d, err := New(Config{
				DistributorRing: ringConfig,
			}, testhelper.NewMockRing([]ring.InstanceDesc{
				{Addr: "foo"},
			}, 3), &poolFactory{f: func(addr string) (client.PoolClient, error) {
				return ing, nil
			}}, tc.overrides, nil, log.NewLogfmtLogger(os.Stdout), nil, nil)
			require.NoError(t, err)

			err = d.PushBatch(tenant.InjectTenantID(context.Background(), "user-1"), tc.pushReq)
			tc.verifyExpectations(t, err, tc.pushReq)
		})
	}
}

func Test_SampleLabels_Ingester(t *testing.T) {
	o := validation.MockDefaultOverrides()
	defaultRelabelConfigs := o.IngestionRelabelingRules("")

	type testCase struct {
		description           string
		pushReq               *distributormodel.ProfileSeries
		expectedSeries        []*distributormodel.ProfileSeries
		relabelRules          []*relabel.Config
		expectBytesDropped    float64
		expectProfilesDropped float64
		expectError           error
	}
	const dummyTenantID = "tenant1"

	testCases := []testCase{
		{
			description: "no series labels, no sample labels",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Profile: pprof2.RawFromProto(&profilev1.Profile{
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
					}},
				}),
			},
			expectError: connect.NewError(connect.CodeInvalidArgument, validation.NewErrorf(validation.MissingLabels, validation.MissingLabelsErrorMsg)),
		},
		{
			description: "validation error propagation and accounting",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "foo", Value: "bar"},
				},
				Profile: pprof2.RawFromProto(&profilev1.Profile{
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
					}},
				}),
			},
			expectError: connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(`invalid labels '{foo="bar"}' with error: invalid metric name`)),
		},
		{
			description: "has series labels, no sample labels",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "foo", Value: "bar"},
				},
				Profile: pprof2.RawFromProto(&profilev1.Profile{
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},
					Profile: pprof2.RawFromProto(&profilev1.Profile{
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
						}},
					}),
				},
			},
		},
		{
			description: "all samples have identical label set",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
				},
				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar"},
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
						Label: []*profilev1.Label{
							{Key: 1, Str: 2},
						},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},
					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar"},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description: "has series labels, all samples have identical label set",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "baz", Value: "qux"},
				},
				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar"},
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
						Label: []*profilev1.Label{
							{Key: 1, Str: 2},
						},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},
					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar"},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description: "has series labels, and the only sample label name overlaps with series label, creating overlapping groups",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "foo", Value: "bar"},
					{Name: "baz", Value: "qux"},
				},
				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{1},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{2},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar"},
						Sample: []*profilev1.Sample{
							{
								Value: []int64{3},
								Label: nil,
							},
						},
					}),
				},
			},
		},
		{
			description: "has series labels, samples have distinct label sets",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "baz", Value: "qux"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar", "waldo", "fred"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{1},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 3, Str: 4},
							},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					TenantID: dummyTenantID,
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
							Label: []*profilev1.Label{},
						}},
					}),
				},
				{
					TenantID: dummyTenantID,
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "service_name", Value: "service"},
						{Name: "waldo", Value: "fred"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{2},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description:  "has series labels that should be renamed to no longer include godeltaprof",
			relabelRules: defaultRelabelConfigs,
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "godeltaprof_memory"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{""},
					Sample: []*profilev1.Sample{{
						Value: []int64{2},
						Label: []*profilev1.Label{},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__delta__", Value: "false"},
						{Name: "__name__", Value: "memory"},
						{Name: "__name_replaced__", Value: "godeltaprof_memory"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{2},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description: "has series labels and sample label, which relabel rules drop",
			relabelRules: []*relabel.Config{
				{Action: relabel.Drop, SourceLabels: []model.LabelName{"__name__", "span_name"}, Separator: "/", Regex: relabel.MustNewRegexp("unwanted/randomness")},
			},
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "unwanted"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "span_name", "randomness"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{1},
						},
					},
				}),
			},
			expectProfilesDropped: 0,
			expectBytesDropped:    3,
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					TenantID: dummyTenantID,
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "unwanted"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
						}},
					}),
				},
			},
		},
		{
			description: "has series/sample labels, drops everything",
			relabelRules: []*relabel.Config{
				{Action: relabel.Drop, Regex: relabel.MustNewRegexp(".*")},
			},
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "unwanted"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "span_name", "randomness"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{1},
						},
					},
				}),
			},
			expectProfilesDropped: 1,
			expectBytesDropped:    6,
		},
		{
			description: "has series labels / sample rules, drops samples label",
			relabelRules: []*relabel.Config{
				{Action: relabel.Replace, Regex: relabel.MustNewRegexp(".*"), Replacement: "", TargetLabel: "span_name"},
			},
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "unwanted"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "span_name", "randomness"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{1},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "unwanted"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{3},
						}},
					}),
				},
			},
		},
		{
			description: "ensure only samples of same stacktraces get grouped",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "profile"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar", "binary", "span_id", "aaaabbbbccccdddd", "__name__"},
					Location: []*profilev1.Location{
						{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}},
						{Id: 2, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 2}}},
					},
					Mapping: []*profilev1.Mapping{{}, {Id: 1, Filename: 3}},
					Function: []*profilev1.Function{
						{Id: 1, Name: 1},
						{Id: 2, Name: 2},
					},
					Sample: []*profilev1.Sample{
						{
							LocationId: []uint64{1, 2},
							Value:      []int64{2},
							Label: []*profilev1.Label{
								{Key: 6, Str: 1}, // This __name__ label is expected to be removed as it overlaps with the series label name

							},
						},
						{
							LocationId: []uint64{1, 2},
							Value:      []int64{1},
						},
						{
							LocationId: []uint64{1, 2},
							Value:      []int64{4},
							Label: []*profilev1.Label{
								{Key: 4, Str: 5},
							},
						},
						{
							Value: []int64{8},
						},
						{
							Value: []int64{16},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "profile"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{
							{
								LocationId: []uint64{1, 2},
								Value:      []int64{3},
							},
							{
								LocationId: []uint64{1, 2},
								Value:      []int64{4},
								Label: []*profilev1.Label{
									{Key: 1, Str: 2},
								},
							},
							{
								Value: []int64{8},
							},
						},
					}),
				},
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "profile"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{16},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
	}

	for _, tc := range testCases {
		tc := tc

		// These are both required to be set to fulfill the usage group
		// reporting. Neither are validated by the tests, nor do they influence
		// test behavior in any way.
		ug := &validation.UsageGroupConfig{}

		t.Run(tc.description, func(t *testing.T) {
			overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionRelabelingRules = tc.relabelRules
				l.DistributorUsageGroups = ug
				tenantLimits[dummyTenantID] = l
			})
			d, err := New(Config{
				DistributorRing: ringConfig,
			}, testhelper.NewMockRing([]ring.InstanceDesc{
				{Addr: "foo"},
			}, 3), &poolFactory{func(addr string) (client.PoolClient, error) {
				return newFakeIngester(t, false), nil
			}}, overrides, nil, log.NewLogfmtLogger(os.Stdout), nil, nil)
			require.NoError(t, err)
			var series []*distributormodel.ProfileSeries
			series, err = d.visitSampleSeries(tc.pushReq, visitSampleSeriesForIngester)
			assert.Equal(t, tc.expectBytesDropped, float64(tc.pushReq.DiscardedBytesRelabeling))
			assert.Equal(t, tc.expectProfilesDropped, float64(tc.pushReq.DiscardedProfilesRelabeling))

			if tc.expectError != nil {
				assert.Error(t, err)
				assert.Equal(t, tc.expectError.Error(), err.Error())
				return
			} else {
				assert.NoError(t, err)
			}

			require.Len(t, series, len(tc.expectedSeries))
			for i, actualSeries := range series {
				expectedSeries := tc.expectedSeries[i]
				assert.Equal(t, expectedSeries.Labels, actualSeries.Labels)
				expectedProfile := expectedSeries.Profile
				assert.Equal(t, expectedProfile.Sample, actualSeries.Profile.Sample)
			}
		})
	}
}

func Test_SampleLabels_SegmentWriter(t *testing.T) {
	o := validation.MockDefaultOverrides()
	defaultRelabelConfigs := o.IngestionRelabelingRules("")

	type testCase struct {
		description           string
		pushReq               *distributormodel.ProfileSeries
		expectedSeries        []*distributormodel.ProfileSeries
		relabelRules          []*relabel.Config
		expectBytesDropped    float64
		expectProfilesDropped float64
		expectError           error
	}
	const dummyTenantID = "tenant1"

	testCases := []testCase{
		{
			description: "no series labels, no sample labels",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
					}},
				}),
			},
			expectError: connect.NewError(connect.CodeInvalidArgument, validation.NewErrorf(validation.MissingLabels, validation.MissingLabelsErrorMsg)),
		},
		{
			description: "validation error propagation",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "foo", Value: "bar"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
					}},
				}),
			},
			expectError: connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(`invalid labels '{foo="bar"}' with error: invalid metric name`)),
		},
		{
			description: "has series labels, no sample labels",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "foo", Value: "bar"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					TenantID: dummyTenantID,
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
						}},
					}),
				},
			},
		},
		{
			description: "all samples have identical label set",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar"},
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
						Label: []*profilev1.Label{
							{Key: 1, Str: 2},
						},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar"},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description: "has series labels, all samples have identical label set",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "baz", Value: "qux"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar"},
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
						Label: []*profilev1.Label{
							{Key: 1, Str: 2},
						},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar"},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description: "has series labels, and the only sample label name overlaps with series label, creating overlapping groups",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "foo", Value: "bar"},
					{Name: "baz", Value: "qux"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{1},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{2},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "foo", Value: "bar"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar"},
						Sample: []*profilev1.Sample{
							{
								Value: []int64{3},
								Label: nil,
							},
						},
					}),
				},
			},
		},
		{
			description: "has series labels, samples have distinct label sets",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "service_name", Value: "service"},
					{Name: "__name__", Value: "cpu"},
					{Name: "baz", Value: "qux"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar", "waldo", "fred"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{1},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 3, Str: 4},
							},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					TenantID: dummyTenantID,
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "cpu"},
						{Name: "baz", Value: "qux"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "foo", "bar", "waldo", "fred"},
						Sample: []*profilev1.Sample{
							{
								Value: []int64{1},
								Label: []*profilev1.Label{
									{Key: 1, Str: 2},
								},
							},
							{
								Value: []int64{2},
								Label: []*profilev1.Label{
									{Key: 3, Str: 4},
								},
							},
						},
					}),
				},
			},
		},
		{
			description:  "has series labels that should be renamed to no longer include godeltaprof",
			relabelRules: defaultRelabelConfigs,
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "godeltaprof_memory"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{""},
					Sample: []*profilev1.Sample{{
						Value: []int64{2},
						Label: []*profilev1.Label{},
					}},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__delta__", Value: "false"},
						{Name: "__name__", Value: "memory"},
						{Name: "__name_replaced__", Value: "godeltaprof_memory"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{2},
							Label: []*profilev1.Label{},
						}},
					}),
				},
			},
		},
		{
			description: "has series labels and sample label, which relabel rules drop",
			relabelRules: []*relabel.Config{
				{Action: relabel.Drop, SourceLabels: []model.LabelName{"__name__", "span_name"}, Separator: "/", Regex: relabel.MustNewRegexp("unwanted/randomness")},
			},
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "unwanted"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "span_name", "randomness"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{1},
						},
					},
				}),
			},
			expectProfilesDropped: 0,
			expectBytesDropped:    3,
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "unwanted"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{1},
						}},
					}),
				},
			},
		},
		{
			description: "has series/sample labels, drops everything",
			relabelRules: []*relabel.Config{
				{Action: relabel.Drop, Regex: relabel.MustNewRegexp(".*")},
			},
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "unwanted"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "span_name", "randomness"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{1},
						},
					},
				}),
			},
			expectProfilesDropped: 1,
			expectBytesDropped:    6,
		},
		{
			description: "has series labels / sample rules, drops samples label",
			relabelRules: []*relabel.Config{
				{Action: relabel.Replace, Regex: relabel.MustNewRegexp(".*"), Replacement: "", TargetLabel: "span_name"},
			},
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "unwanted"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "span_name", "randomness"},
					Sample: []*profilev1.Sample{
						{
							Value: []int64{2},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
						{
							Value: []int64{1},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "unwanted"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{""},
						Sample: []*profilev1.Sample{{
							Value: []int64{3},
						}},
					}),
				},
			},
		},
		{
			description: "ensure only samples of same stacktraces get grouped",
			pushReq: &distributormodel.ProfileSeries{
				TenantID: dummyTenantID,
				Labels: []*typesv1.LabelPair{
					{Name: "__name__", Value: "profile"},
					{Name: "service_name", Value: "service"},
				},

				Profile: pprof2.RawFromProto(&profilev1.Profile{
					StringTable: []string{"", "foo", "bar", "binary", "span_id", "aaaabbbbccccdddd", "__name__"},
					Location: []*profilev1.Location{
						{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}},
						{Id: 2, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 2}}},
					},
					Mapping: []*profilev1.Mapping{{}, {Id: 1, Filename: 3}},
					Function: []*profilev1.Function{
						{Id: 1, Name: 1},
						{Id: 2, Name: 2},
					},
					Sample: []*profilev1.Sample{
						{
							LocationId: []uint64{1, 2},
							Value:      []int64{2},
							Label: []*profilev1.Label{
								{Key: 6, Str: 1},
							},
						},
						{
							LocationId: []uint64{1, 2},
							Value:      []int64{1},
						},
						{
							LocationId: []uint64{1, 2},
							Value:      []int64{4},
							Label: []*profilev1.Label{
								{Key: 4, Str: 5},
							},
						},
						{
							Value: []int64{8},
						},
						{
							Value: []int64{16},
							Label: []*profilev1.Label{
								{Key: 1, Str: 2},
							},
						},
					},
				}),
			},
			expectedSeries: []*distributormodel.ProfileSeries{
				{
					Labels: []*typesv1.LabelPair{
						{Name: "__name__", Value: "profile"},
						{Name: "service_name", Value: "service"},
					},

					Profile: pprof2.RawFromProto(&profilev1.Profile{
						StringTable: []string{"", "span_id", "aaaabbbbccccdddd", "foo", "bar", "binary"},
						Location: []*profilev1.Location{
							{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}},
							{Id: 2, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 2}}},
						},
						Mapping: []*profilev1.Mapping{{Id: 1, Filename: 5}},
						Function: []*profilev1.Function{
							{Id: 1, Name: 1},
							{Id: 2, Name: 2},
						},
						Sample: []*profilev1.Sample{
							{
								LocationId: []uint64{1, 2},
								Value:      []int64{3},
							},
							{
								LocationId: []uint64{1, 2},
								Value:      []int64{4},
								Label: []*profilev1.Label{
									{Key: 1, Str: 2},
								},
							},
							{
								Value: []int64{8},
							},
							{
								Value: []int64{16},
								Label: []*profilev1.Label{
									{Key: 3, Str: 4},
								},
							},
						},
					}),
				},
			},
		},
	}

	for _, tc := range testCases {
		tc := tc

		// These are both required to be set to fulfill the usage group
		// reporting. Neither are validated by the tests, nor do they influence
		// test behavior in any way.
		ug := &validation.UsageGroupConfig{}

		t.Run(tc.description, func(t *testing.T) {
			overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.IngestionRelabelingRules = tc.relabelRules
				l.DistributorUsageGroups = ug
				tenantLimits[dummyTenantID] = l
			})
			d, err := New(Config{
				DistributorRing: ringConfig,
			}, testhelper.NewMockRing([]ring.InstanceDesc{
				{Addr: "foo"},
			}, 3), &poolFactory{func(addr string) (client.PoolClient, error) {
				return newFakeIngester(t, false), nil
			}}, overrides, nil, log.NewLogfmtLogger(os.Stdout), nil, nil)

			require.NoError(t, err)
			var series []*distributormodel.ProfileSeries
			series, err = d.visitSampleSeries(tc.pushReq, visitSampleSeriesForSegmentWriter)
			assert.Equal(t, tc.expectBytesDropped, float64(tc.pushReq.DiscardedBytesRelabeling))
			assert.Equal(t, tc.expectProfilesDropped, float64(tc.pushReq.DiscardedProfilesRelabeling))

			if tc.expectError != nil {
				assert.Error(t, err)
				assert.Equal(t, tc.expectError.Error(), err.Error())
				return
			} else {
				assert.NoError(t, err)
			}

			require.Len(t, series, len(tc.expectedSeries))
			for i, actualSeries := range series {
				expectedSeries := tc.expectedSeries[i]
				assert.Equal(t, expectedSeries.Labels, actualSeries.Labels)
				expectedProfile := expectedSeries.Profile
				assert.Equal(t, expectedProfile.Sample, actualSeries.Profile.Sample)
			}
		})
	}
}

func TestBadPushRequest(t *testing.T) {
	mux := http.NewServeMux()
	ing := newFakeIngester(t, false)
	d, err := New(Config{
		DistributorRing: ringConfig,
	}, testhelper.NewMockRing([]ring.InstanceDesc{
		{Addr: "foo"},
	}, 3), &poolFactory{f: func(addr string) (client.PoolClient, error) {
		return ing, nil
	}}, newOverrides(t), nil, log.NewLogfmtLogger(os.Stdout), nil, nil)

	require.NoError(t, err)
	mux.Handle(pushv1connect.NewPusherServiceHandler(d, handlerOptions...))
	s := httptest.NewServer(mux)
	defer s.Close()

	client := pushv1connect.NewPusherServiceClient(http.DefaultClient, s.URL, clientOptions...)

	_, err = client.Push(tenant.InjectTenantID(context.Background(), "foo"), connect.NewRequest(&pushv1.PushRequest{
		Series: []*pushv1.RawProfileSeries{
			{
				Labels: []*typesv1.LabelPair{
					{Name: "cluster", Value: "us-central1"},
					{Name: "__name__", Value: "cpu"},
				},
			},
		},
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func newOverrides(t *testing.T) *validation.Overrides {
	t.Helper()
	return validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		l := validation.MockDefaultLimits()
		l.IngestionRateMB = 0.0150
		l.IngestionBurstSizeMB = 0.0015
		l.MaxLabelNameLength = 12
		tenantLimits["user-1"] = l
	})
}

func TestPush_ShuffleSharding(t *testing.T) {
	// initialize 10 fake ingesters
	var (
		ingesters = map[string]*fakeIngester{}
		ringDesc  = make([]ring.InstanceDesc, 10)
	)
	for pos := range ringDesc {
		ingesters[strconv.Itoa(pos)] = newFakeIngester(t, false)
		ringDesc[pos] = ring.InstanceDesc{
			Addr: strconv.Itoa(pos),
		}
	}

	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		// 3 shards by default
		defaults.IngestionTenantShardSize = 3

		// user with sharding disabled
		user6 := validation.MockDefaultLimits()
		user6.IngestionTenantShardSize = 0
		tenantLimits["user-6"] = user6

		// user with only 1 shard (less than replication factor)
		user7 := validation.MockDefaultLimits()
		user7.IngestionTenantShardSize = 1
		tenantLimits["user-7"] = user7

		// user with 9 shards
		user8 := validation.MockDefaultLimits()
		user8.IngestionTenantShardSize = 9
		tenantLimits["user-8"] = user8

		// user with 27 shards (more shards than ingesters)
		user9 := validation.MockDefaultLimits()
		user9.IngestionTenantShardSize = 27
		tenantLimits["user-9"] = user9
	})

	// get distributor ready
	d, err := New(Config{DistributorRing: ringConfig}, testhelper.NewMockRing(ringDesc, 3),
		&poolFactory{func(addr string) (client.PoolClient, error) {
			return ingesters[addr], nil
		}},
		overrides,
		nil,
		log.NewLogfmtLogger(os.Stdout),
		nil,
		nil,
	)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.Handle(pushv1connect.NewPusherServiceHandler(d, handlerOptions...))
	s := httptest.NewServer(mux)
	defer s.Close()

	client := pushv1connect.NewPusherServiceClient(http.DefaultClient, s.URL, clientOptions...)

	// Empty profiles are discarded before sending to ingesters.
	var buf bytes.Buffer
	_, err = pprof2.RawFromProto(&profilev1.Profile{
		SampleType: []*profilev1.ValueType{{}},
		Sample: []*profilev1.Sample{{
			LocationId: []uint64{1},
			Value:      []int64{1},
		}},
		StringTable: []string{""},
	}).WriteTo(&buf)
	require.NoError(t, err)
	profileBytes := buf.Bytes()

	for i := 0; i < 10; i++ {
		tenantID := fmt.Sprintf("user-%d", i)

		// push 50 series each
		for j := 0; j < 50; j++ {
			_, err = client.Push(tenant.InjectTenantID(context.Background(), tenantID), connect.NewRequest(&pushv1.PushRequest{
				Series: []*pushv1.RawProfileSeries{
					{
						Labels: []*typesv1.LabelPair{
							{Name: "pod", Value: fmt.Sprintf("my-stateful-stuff-%d", j)},
							{Name: "cluster", Value: "us-central1"},
							{Name: "tenant", Value: tenantID},
							{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
							{Name: "__name__", Value: "cpu"},
						},
						Samples: []*pushv1.RawSample{
							{ID: "0000000-0000-0000-0000-000000000001", RawProfile: profileBytes},
						},
					},
				},
			}))
			require.NoError(t, err)
		}
	}

	ingestersByTenantID := make(map[string]map[string]int)

	// now let's check tenants per ingester
	for ingID, ing := range ingesters {
		ing.mtx.Lock()
		for _, req := range ing.requests {
			for _, s := range req.Series {
				for _, l := range s.Labels {
					if l.Name == "tenant" {
						m := ingestersByTenantID[l.Value]
						if m == nil {
							m = make(map[string]int)
							ingestersByTenantID[l.Value] = m
						}
						m[ingID]++
					}
				}
			}
		}
		ing.mtx.Unlock()
	}

	for tenantID, ingesters := range ingestersByTenantID {
		switch tenantID {
		case "user-6", "user-9": // users with disabled sharding and higher than ingester count should have all ingesters
			require.Equal(t, 10, len(ingesters))
		case "user-8": // user 8 has 9 configured
			require.Equal(t, 9, len(ingesters))
		default: // everyone else should fall back to 3, which is the replication factor
			require.Equal(t, 3, len(ingesters))

			var series int
			for _, count := range ingesters {
				series += count
			}
			require.Equal(t, 150, series)
		}
	}
}

func TestPush_Aggregation(t *testing.T) {
	const maxSessions = 8
	ingesterClient := newFakeIngester(t, false)
	d, err := New(
		Config{DistributorRing: ringConfig, PushTimeout: time.Second * 10},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
		&poolFactory{f: func(addr string) (client.PoolClient, error) { return ingesterClient, nil }},
		validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
			l := validation.MockDefaultLimits()
			l.DistributorAggregationPeriod = model.Duration(time.Second)
			l.DistributorAggregationWindow = model.Duration(time.Second)
			l.MaxSessionsPerSeries = maxSessions
			l.IngestionLimit = &ingestlimits.Config{
				PeriodType:     "hour",
				PeriodLimitMb:  128,
				LimitResetTime: time.Now().Unix(),
				LimitReached:   true,
				Sampling: ingestlimits.SamplingConfig{
					NumRequests: 100,
					Period:      time.Minute,
				},
			}
			tenantLimits["user-1"] = l
		}),
		nil, log.NewLogfmtLogger(os.Stdout), nil, nil,
	)
	require.NoError(t, err)
	ctx := tenant.InjectTenantID(context.Background(), "user-1")

	const (
		clients  = 10
		requests = 10
	)

	var wg sync.WaitGroup
	wg.Add(clients)
	for i := 0; i < clients; i++ {
		i := i
		go func() {
			defer wg.Done()
			for j := 0; j < requests; j++ {
				err := d.PushBatch(ctx, &distributormodel.PushRequest{
					Series: []*distributormodel.ProfileSeries{
						{
							Labels: []*typesv1.LabelPair{
								{Name: "cluster", Value: "us-central1"},
								{Name: "client", Value: strconv.Itoa(i)},
								{Name: "__name__", Value: "cpu"},
								{
									Name:  phlaremodel.LabelNameSessionID,
									Value: phlaremodel.SessionID(i*j + i).String(),
								},
							},

							Profile: &pprof2.Profile{
								Profile: testProfile(0),
							},
						},
					},
				})
				require.NoError(t, err)
			}
		}()
	}

	wg.Wait()
	d.asyncRequests.Wait()

	var sum int64
	sessions := make(map[string]struct{})
	assert.GreaterOrEqual(t, len(ingesterClient.requests), 20)
	assert.Less(t, len(ingesterClient.requests), 100)

	// Verify that throttled requests have annotations
	for i, req := range ingesterClient.requests {
		for _, series := range req.Series {
			require.Lenf(t, series.Annotations, 1, "failed request %d", i)
			assert.Equal(t, annotation.ProfileAnnotationKeyThrottled, series.Annotations[0].Key)
			assert.Contains(t, series.Annotations[0].Value, "\"periodLimitMb\":128")
		}
	}

	for _, r := range ingesterClient.requests {
		for _, s := range r.Series {
			sessionID := phlaremodel.Labels(s.Labels).Get(phlaremodel.LabelNameSessionID)
			sessions[sessionID] = struct{}{}
			p, err := pprof2.RawFromBytes(s.Samples[0].RawProfile)
			require.NoError(t, err)
			for _, x := range p.Sample {
				sum += x.Value[0]
			}
		}
	}

	// RF * samples_per_profile * clients * requests
	assert.Equal(t, int64(3*2*clients*requests), sum)
	assert.Equal(t, len(sessions), maxSessions)
}

func TestPushBatch_SeriesHistogram(t *testing.T) {
	reg := prometheus.NewRegistry()
	ing := newFakeIngester(t, false)
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		tenantLimits["user-1"] = validation.MockDefaultLimits()
	})
	d, err := New(
		Config{DistributorRing: ringConfig},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
		&poolFactory{func(addr string) (client.PoolClient, error) { return ing, nil }},
		overrides,
		reg,
		log.NewLogfmtLogger(os.Stdout),
		nil,
		nil,
	)
	require.NoError(t, err)

	ctx := tenant.InjectTenantID(context.Background(), "user-1")

	// makeRequest builds a push request carrying the given number of series.
	makeRequest := func(series int) *distributormodel.PushRequest {
		req := &distributormodel.PushRequest{RawProfileType: distributormodel.RawProfileTypePPROF}
		for i := 0; i < series; i++ {
			req.Series = append(req.Series, &distributormodel.ProfileSeries{
				Labels: []*typesv1.LabelPair{
					{Name: "cluster", Value: "us-central1"},
					{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
					{Name: "__name__", Value: "cpu"},
					{Name: "series", Value: strconv.Itoa(i)},
				},
				Profile: &pprof2.Profile{Profile: testProfile(0)},
			})
		}
		return req
	}

	// Two non-empty calls: the histogram observes N per call, so sum = 3 + 1
	// and count = 2 (one observation per PushBatch call).
	require.NoError(t, d.PushBatch(ctx, makeRequest(3)))
	require.NoError(t, d.PushBatch(ctx, makeRequest(1)))

	// An empty request returns before the observation, so it is not counted.
	require.Error(t, d.PushBatch(ctx, makeRequest(0)))

	bs, err := testutil.CollectAndFormat(reg, expfmt.TypeTextPlain, "pyroscope_distributor_push_batch_series")
	require.NoError(t, err)

	got := regexp.MustCompile(`pyroscope_distributor_push_batch_series_(sum|count).*`).
		FindAllString(string(bs), -1)
	assert.Equal(t, []string{
		`pyroscope_distributor_push_batch_series_sum{tenant="user-1"} 4`,
		`pyroscope_distributor_push_batch_series_count{tenant="user-1"} 2`,
	}, got)
}

func testProfile(t int64) *profilev1.Profile {
	return &profilev1.Profile{
		SampleType: []*profilev1.ValueType{
			{
				Type: 1,
				Unit: 2,
			},
			{
				Type: 3,
				Unit: 4,
			},
		},
		Sample: []*profilev1.Sample{
			{
				LocationId: []uint64{1, 2},
				Value:      []int64{1, 10000000},
				Label: []*profilev1.Label{
					{Key: 5, Str: 6},
				},
			},
			{
				LocationId: []uint64{1, 2, 3},
				Value:      []int64{1, 10000000},
				Label: []*profilev1.Label{
					{Key: 5, Str: 6},
					{Key: 7, Str: 8},
				},
			},
		},
		Mapping: []*profilev1.Mapping{
			{
				Id:           1,
				HasFunctions: true,
			},
		},
		Location: []*profilev1.Location{
			{
				Id:        1,
				MappingId: 1,
				Line:      []*profilev1.Line{{FunctionId: 1}},
			},
			{
				Id:        2,
				MappingId: 1,
				Line:      []*profilev1.Line{{FunctionId: 2}},
			},
			{
				Id:        3,
				MappingId: 1,
				Line:      []*profilev1.Line{{FunctionId: 3}},
			},
		},
		Function: []*profilev1.Function{
			{
				Id:         1,
				Name:       9,
				SystemName: 9,
				Filename:   10,
			},
			{
				Id:         2,
				Name:       11,
				SystemName: 11,
				Filename:   12,
			},
			{
				Id:         3,
				Name:       13,
				SystemName: 13,
				Filename:   14,
			},
		},
		StringTable: []string{
			"",
			"samples",
			"count",
			"cpu",
			"nanoseconds",
			// Labels
			"foo",
			"bar",
			"function",
			"slow",
			// Functions
			"func-foo",
			"func-foo-path",
			"func-bar",
			"func-bar-path",
			"func-baz",
			"func-baz-path",
		},
		TimeNanos:     t,
		DurationNanos: 10000000000,
		PeriodType: &profilev1.ValueType{
			Type: 3,
			Unit: 4,
		},
		Period: 10000000,
	}
}

func TestInjectMappingVersions(t *testing.T) {
	alreadyVersionned := testProfile(3)
	alreadyVersionned.StringTable = append(alreadyVersionned.StringTable, `foo`)
	alreadyVersionned.Mapping[0].BuildId = int64(len(alreadyVersionned.StringTable) - 1)
	in := []*distributormodel.ProfileSeries{
		{
			Labels: []*typesv1.LabelPair{},

			Profile: &pprof2.Profile{
				Profile: testProfile(1),
			},
		},
		{
			Labels: []*typesv1.LabelPair{
				{Name: phlaremodel.LabelNameServiceRepository, Value: "grafana/pyroscope"},
			},

			Profile: &pprof2.Profile{
				Profile: testProfile(2),
			},
		},
		{
			Labels: []*typesv1.LabelPair{
				{Name: phlaremodel.LabelNameServiceRepository, Value: "grafana/pyroscope"},
				{Name: phlaremodel.LabelNameServiceGitRef, Value: "foobar"},
				{Name: phlaremodel.LabelNameServiceRootPath, Value: "some-path"},
			},

			Profile: &pprof2.Profile{
				Profile: testProfile(2),
			},
		},
		{
			Labels: []*typesv1.LabelPair{
				{Name: phlaremodel.LabelNameServiceRepository, Value: "grafana/pyroscope"},
				{Name: phlaremodel.LabelNameServiceGitRef, Value: "foobar"},
				{Name: phlaremodel.LabelNameServiceRootPath, Value: "some-path"},
			},

			Profile: &pprof2.Profile{
				Profile: alreadyVersionned,
			},
		},
	}
	for _, s := range in {
		err := injectMappingVersions(s)
		require.NoError(t, err)
	}

	require.Equal(t, "", in[0].Profile.StringTable[in[0].Profile.Mapping[0].BuildId])
	require.Equal(t, `{"repository":"grafana/pyroscope"}`, in[1].Profile.StringTable[in[1].Profile.Mapping[0].BuildId])
	require.Equal(t, `{"repository":"grafana/pyroscope","git_ref":"foobar","root_path":"some-path"}`, in[2].Profile.StringTable[in[2].Profile.Mapping[0].BuildId])
	require.Equal(t, `{"repository":"grafana/pyroscope","git_ref":"foobar","build_id":"foo","root_path":"some-path"}`, in[3].Profile.StringTable[in[3].Profile.Mapping[0].BuildId])
}

func uncompressedProfileSize(t *testing.T, req *pushv1.PushRequest) int {
	var size int
	for _, s := range req.Series {
		for _, label := range s.Labels {
			size += len(label.Name) + len(label.Value)
		}
		for _, sample := range s.Samples {
			p, err := pprof2.RawFromBytes(sample.RawProfile)
			require.NoError(t, err)
			size += p.SizeVT()
		}
	}
	return size
}

func metricsDump(metrics map[prometheus.Collector]float64) map[prometheus.Collector]float64 {
	res := make(map[prometheus.Collector]float64)
	for m := range metrics {
		res[m] = testutil.ToFloat64(m)
	}
	return res
}

func expectMetricsChange(t *testing.T, m1, m2, expectedChange map[prometheus.Collector]float64) {
	for counter, expectedDelta := range expectedChange {
		delta := m2[counter] - m1[counter]
		assert.Equal(t, expectedDelta, delta, "metric %s", counter)
	}
}

func TestPush_LabelRewrites(t *testing.T) {
	ing := newFakeIngester(t, false)
	d, err := New(Config{
		DistributorRing: ringConfig,
	}, testhelper.NewMockRing([]ring.InstanceDesc{
		{Addr: "mock"},
		{Addr: "mock"},
		{Addr: "mock"},
	}, 3), &poolFactory{f: func(addr string) (client.PoolClient, error) {
		return ing, nil
	}}, newOverrides(t), nil, log.NewLogfmtLogger(os.Stdout), nil, nil)
	require.NoError(t, err)

	ctx := tenant.InjectTenantID(context.Background(), "user-1")

	for idx, tc := range []struct {
		name           string
		series         []*typesv1.LabelPair
		expectedSeries string
	}{
		{
			name:           "empty series",
			series:         []*typesv1.LabelPair{},
			expectedSeries: `{__name__="process_cpu", service_name="unknown_service"}`,
		},
		{
			name: "series with service_name labels",
			series: []*typesv1.LabelPair{
				{Name: "service_name", Value: "my-service"},
				{Name: "cloud_region", Value: "my-region"},
			},
			expectedSeries: `{__name__="process_cpu", cloud_region="my-region", service_name="my-service"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ing.mtx.Lock()
			ing.requests = ing.requests[:0]
			ing.mtx.Unlock()

			p := pproftesthelper.NewProfileBuilderWithLabels(1000*int64(idx), tc.series).CPUProfile()
			p.ForStacktraceString("world", "hello").AddSamples(1)

			data, err := p.MarshalVT()
			require.NoError(t, err)

			_, err = d.Push(ctx, connect.NewRequest(&pushv1.PushRequest{
				Series: []*pushv1.RawProfileSeries{
					{
						Labels: p.Labels,
						Samples: []*pushv1.RawSample{
							{RawProfile: data},
						},
					},
				},
			}))
			require.NoError(t, err)

			ing.mtx.Lock()
			require.Len(t, ing.requests, 1)
			require.Greater(t, len(ing.requests[0].Series), 1)
			actualSeries := phlaremodel.LabelPairsString(ing.requests[0].Series[0].Labels)
			assert.Equal(t, tc.expectedSeries, actualSeries)
			ing.mtx.Unlock()
		})
	}
}

func TestDistributor_shouldSample(t *testing.T) {
	tests := []struct {
		name           string
		groups         []validation.UsageGroupMatchName
		samplingConfig *sampling.Config
		expected       bool
		expectedMatch  *sampling.Source
	}{
		{
			name:     "no sampling config - should accept",
			groups:   []validation.UsageGroupMatchName{},
			expected: true,
		},
		{
			name:   "no matching groups - should accept",
			groups: []validation.UsageGroupMatchName{{ConfiguredName: "group1", ResolvedName: "group1"}},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"group2": {Probability: 0.5},
				},
			},
			expected: true,
		},
		{
			name:   "matching group with 1.0 probability - should accept",
			groups: []validation.UsageGroupMatchName{{ConfiguredName: "group1", ResolvedName: "group1"}},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"group1": {Probability: 1.0},
				},
			},
			expected: true,
			expectedMatch: &sampling.Source{
				UsageGroup:  "group1",
				Probability: 1.0,
			},
		},
		{
			name:   "matching group with dynamic name - should accept",
			groups: []validation.UsageGroupMatchName{{ConfiguredName: "configured-name", ResolvedName: "resolved-name"}},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"configured-name": {Probability: 1.0},
				},
			},
			expected: true,
			expectedMatch: &sampling.Source{
				UsageGroup:  "resolved-name",
				Probability: 1.0,
			},
		},
		{
			name:   "matching group with 0.0 probability - should reject",
			groups: []validation.UsageGroupMatchName{{ConfiguredName: "group1", ResolvedName: "group1"}},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"group1": {Probability: 0.0},
				},
			},
			expected: false,
			expectedMatch: &sampling.Source{
				UsageGroup:  "group1",
				Probability: 0.0,
			},
		},
		{
			name: "multiple matching groups - should use minimum probability",
			groups: []validation.UsageGroupMatchName{
				{ConfiguredName: "group1", ResolvedName: "group1"},
				{ConfiguredName: "group2", ResolvedName: "group2"},
			},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"group1": {Probability: 1.0},
					"group2": {Probability: 0.0},
				},
			},
			expected: false,
			expectedMatch: &sampling.Source{
				UsageGroup:  "group2",
				Probability: 0.0,
			},
		},
		{
			name: "multiple matching groups - should prioritize specific group",
			groups: []validation.UsageGroupMatchName{
				{ConfiguredName: "${labels.service_name}", ResolvedName: "test_service"},
				{ConfiguredName: "test_service", ResolvedName: "test_service"},
			},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"${labels.service_name}": {Probability: 1.0},
					"test_service":           {Probability: 0.0},
				},
			},
			expected: false,
			expectedMatch: &sampling.Source{
				UsageGroup:  "test_service",
				Probability: 0.0,
			},
		},
		{
			name: "multiple matching groups - should prioritize specific group (reversed order)",
			groups: []validation.UsageGroupMatchName{
				{ConfiguredName: "test_service", ResolvedName: "test_service"},
				{ConfiguredName: "${labels.service_name}", ResolvedName: "test_service"},
			},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"${labels.service_name}": {Probability: 1.0},
					"test_service":           {Probability: 0.0},
				},
			},
			expected: false,
			expectedMatch: &sampling.Source{
				UsageGroup:  "test_service",
				Probability: 0.0,
			},
		},
		{
			name: "single usage group, multiple sampling rules - should prioritize specific rule",
			groups: []validation.UsageGroupMatchName{
				{ConfiguredName: "${labels.service_name}", ResolvedName: "test_service"},
			},
			samplingConfig: &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"${labels.service_name}": {Probability: 1.0},
					"test_service":           {Probability: 0.0},
				},
			},
			expected: false,
			expectedMatch: &sampling.Source{
				UsageGroup:  "test_service",
				Probability: 0.0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.DistributorSampling = tt.samplingConfig
				tenantLimits["test-tenant"] = l
			})
			d := &Distributor{
				limits: overrides,
			}

			sample, match := d.shouldSample("test-tenant", tt.groups)
			assert.Equal(t, tt.expected, sample)
			assert.Equal(t, tt.expectedMatch, match)
		})
	}
}

func TestDistributor_shouldSample_Probability(t *testing.T) {
	tests := []struct {
		name        string
		probability float64
		usageGroups []validation.UsageGroupMatchName
	}{
		{
			name:        "30% sampling rate",
			probability: 0.3,
			usageGroups: []validation.UsageGroupMatchName{{ConfiguredName: "${labels.service_name}", ResolvedName: "test-service-1"}},
		},
		{
			name:        "70% sampling rate",
			probability: 0.7,
			usageGroups: []validation.UsageGroupMatchName{{ConfiguredName: "${labels.service_name}", ResolvedName: "test-service-1"}},
		},
		{
			name:        "10% sampling rate",
			probability: 0.1,
			usageGroups: []validation.UsageGroupMatchName{{ConfiguredName: "${labels.service_name}", ResolvedName: "test-service-1"}},
		},
		{
			name:        "0% sampling rate for the baseline group",
			probability: 0.0,
			usageGroups: []validation.UsageGroupMatchName{{ConfiguredName: "${labels.service_name}", ResolvedName: "test-service-2"}},
		},
	}

	const iterations = 10000
	tenantID := "test-tenant"

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			samplingConfig := &sampling.Config{
				UsageGroups: map[string]sampling.UsageGroupSampling{
					"${labels.service_name}": {Probability: 0.0}, // we drop all profiles by default
					"test-service-1":         {Probability: tt.probability},
				},
			}

			overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
				l := validation.MockDefaultLimits()
				l.DistributorSampling = samplingConfig
				tenantLimits[tenantID] = l
			})
			d := &Distributor{
				limits: overrides,
			}

			accepted := 0
			for i := 0; i < iterations; i++ {
				if s, _ := d.shouldSample(tenantID, tt.usageGroups); s {
					accepted++
				}
			}

			actualRate := float64(accepted) / float64(iterations)
			expectedRate := tt.probability
			deviation := math.Abs(actualRate - expectedRate)

			tolerance := 0.05
			assert.True(t, deviation <= tolerance,
				"Sampling rate %.3f is outside tolerance %.3f of expected rate %.3f (deviation: %.3f)",
				actualRate, tolerance, expectedRate, deviation)

			t.Logf("Expected: %.3f, Actual: %.3f, Deviation: %.3f", expectedRate, actualRate, deviation)
		})
	}
}

// stripTestProfile returns a deterministic profile without sample labels,
// so it maps to a single series. The "app.py" filename makes language
// detection resolve to "python" while the symbols are present.
func stripTestProfile() *profilev1.Profile {
	return &profilev1.Profile{
		SampleType: []*profilev1.ValueType{
			{Type: 1, Unit: 2},
			{Type: 3, Unit: 4},
		},
		Sample: []*profilev1.Sample{
			{LocationId: []uint64{1, 2}, Value: []int64{10, 1000}},
			{LocationId: []uint64{2}, Value: []int64{5, 500}},
			// Dropped by Normalize (negative value): must not count towards totals.
			{LocationId: []uint64{1}, Value: []int64{-1, 100}},
			// Dropped by sanitization (value length mismatch): must not count either.
			{LocationId: []uint64{1}, Value: []int64{7}},
		},
		Mapping: []*profilev1.Mapping{{Id: 1, HasFunctions: true}},
		Location: []*profilev1.Location{
			{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}},
			{Id: 2, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 2}}},
		},
		Function: []*profilev1.Function{
			{Id: 1, Name: 5, SystemName: 5, Filename: 6},
			{Id: 2, Name: 7, SystemName: 7, Filename: 8},
		},
		StringTable: []string{
			"",
			"samples",
			"count",
			"cpu",
			"nanoseconds",
			"func-a",
			"app.py",
			"func-b",
			"path-b",
		},
		TimeNanos:     1000000000,
		DurationNanos: 10000000000,
		PeriodType:    &profilev1.ValueType{Type: 3, Unit: 4},
		Period:        10000000,
	}
}

// strippedTestProfile is what stripTestProfile must be reduced to when it
// is sampled out: a single sample with the totals and a string table that
// holds only the sample type units.
func strippedTestProfile() *profilev1.Profile {
	return &profilev1.Profile{
		SampleType: []*profilev1.ValueType{
			{Type: 1, Unit: 2},
			{Type: 3, Unit: 4},
		},
		Sample:        []*profilev1.Sample{{Value: []int64{15, 1500}}},
		StringTable:   []string{"", "samples", "count", "cpu", "nanoseconds"},
		TimeNanos:     1000000000,
		DurationNanos: 10000000000,
		PeriodType:    &profilev1.ValueType{Type: 3, Unit: 4},
		Period:        10000000,
	}
}

func newStripTestDistributor(t *testing.T, keepStrippedProfiles bool) (*Distributor, *fakeIngester) {
	t.Helper()
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		l := validation.MockDefaultLimits()
		usageGroups, err := validation.NewUsageGroupConfig(map[string]string{
			"svc": `{service_name="svc"}`,
		})
		require.NoError(t, err)
		l.DistributorUsageGroups = usageGroups
		l.DistributorSampling = &sampling.Config{
			UsageGroups: map[string]sampling.UsageGroupSampling{
				"svc": {Probability: 0},
			},
		}
		l.KeepStrippedProfiles = keepStrippedProfiles
		tenantLimits["user-1"] = l
	})
	ing := newFakeIngester(t, false)
	d, err := New(Config{
		DistributorRing: ringConfig,
	}, testhelper.NewMockRing([]ring.InstanceDesc{
		{Addr: "foo"},
	}, 3), &poolFactory{f: func(addr string) (client.PoolClient, error) {
		return ing, nil
	}}, overrides, nil, log.NewLogfmtLogger(os.Stdout), nil, nil)
	require.NoError(t, err)
	return d, ing
}

func TestPushSeries_KeepStrippedProfiles(t *testing.T) {
	d, ing := newStripTestDistributor(t, true)

	prof := stripTestProfile()
	originalSize := prof.SizeVT()
	keptSize := strippedTestProfile().SizeVT()

	req := &distributormodel.ProfileSeries{
		Labels: []*typesv1.LabelPair{
			{Name: "__name__", Value: "cpu"},
			{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
		},
		Profile: pprof2.RawFromProto(prof),
	}

	expectedMetricDelta := map[prometheus.Collector]float64{
		validation.DiscardedBytes.WithLabelValues(string(validation.SkippedBySamplingRules), "user-1"):    float64(originalSize - keptSize),
		validation.DiscardedProfiles.WithLabelValues(string(validation.SkippedBySamplingRules), "user-1"): 1,
	}
	before := metricsDump(expectedMetricDelta)

	err := d.pushSeries(context.Background(), req, distributormodel.RawProfileTypePPROF, "user-1", 0)
	require.NoError(t, err)

	// The stripped part is discarded, the kept part continues as a regular profile.
	expectMetricsChange(t, before, metricsDump(expectedMetricDelta), expectedMetricDelta)

	// Language detection ran before the symbols were stripped.
	assert.Equal(t, "python", req.Language)

	ing.mtx.Lock()
	defer ing.mtx.Unlock()
	require.Len(t, ing.requests, 1)
	require.NotEmpty(t, ing.requests[0].Series)
	series := ing.requests[0].Series[0]
	assert.Equal(t, "true", phlaremodel.Labels(series.Labels).Get(phlaremodel.LabelNameSampled))

	received, err := pprof2.RawFromBytes(series.Samples[0].RawProfile)
	require.NoError(t, err)
	want := strippedTestProfile()
	require.Len(t, received.Sample, 1)
	assert.Equal(t, want.Sample[0].Value, received.Sample[0].Value)
	assert.Empty(t, received.Sample[0].LocationId)
	assert.Empty(t, received.Location)
	assert.Empty(t, received.Function)
	assert.Empty(t, received.Mapping)
	assert.Equal(t, want.StringTable, received.StringTable)
	assert.Equal(t, keptSize, received.SizeVT())
}

type fakeRuler struct {
	rules []*phlaremodel.RecordingRule
}

func (r fakeRuler) RecordingRules(string) ([]*phlaremodel.RecordingRule, error) {
	return r.rules, nil
}

type failingRuler struct{}

func (failingRuler) RecordingRules(string) ([]*phlaremodel.RecordingRule, error) {
	return nil, errors.New("rules unavailable")
}

func TestPushSeries_KeepStrippedProfiles_RulesUnavailable(t *testing.T) {
	d, _ := newStripTestDistributor(t, true)
	d.stripper = sampling.NewProfileStripper(failingRuler{})

	counter := d.metrics.strippedWithoutRules.WithLabelValues("user-1")
	before := testutil.ToFloat64(counter)

	req := &distributormodel.ProfileSeries{
		Labels: []*typesv1.LabelPair{
			{Name: "__name__", Value: "cpu"},
			{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
		},
		Profile:       pprof2.RawFromProto(stripTestProfile()),
		TotalProfiles: 1,
	}
	require.NoError(t, d.pushSeries(context.Background(), req, distributormodel.RawProfileTypePPROF, "user-1", 0))

	assert.Equal(t, before+1, testutil.ToFloat64(counter))
}

// A total rule that groups by a sample label makes the stripped totals carry
// that label, which the pprof split then promotes to series labels. This drives
// a labeled totals sample through the full push -> split path: the label slices
// must not alias source samples (which keep dropped labels past len()), or the
// split panics indexing the rebuilt string table.
func TestPushSeries_KeepStrippedProfiles_SampleSeries(t *testing.T) {
	d, ing := newStripTestDistributor(t, true)
	d.stripper = sampling.NewProfileStripper(fakeRuler{rules: []*phlaremodel.RecordingRule{
		{GroupBy: []string{"user_id"}}, // total rule (no FunctionName)
	}})

	prof := stripTestProfile()
	// user_id=9, u1=10, u2=11, bytes=12. bytes is unreferenced by the rule and
	// gets dropped, leaving it past len() in the sample's label backing array.
	prof.StringTable = append(prof.StringTable, "user_id", "u1", "u2", "bytes")
	prof.Sample = []*profilev1.Sample{
		{LocationId: []uint64{1}, Value: []int64{10, 1000}, Label: []*profilev1.Label{
			{Key: 9, Str: 10},
			{Key: 12, Num: 42},
		}},
		{LocationId: []uint64{2}, Value: []int64{5, 500}, Label: []*profilev1.Label{
			{Key: 9, Str: 11},
		}},
	}

	req := &distributormodel.ProfileSeries{
		Labels: []*typesv1.LabelPair{
			{Name: "__name__", Value: "cpu"},
			{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
		},
		Profile: pprof2.RawFromProto(prof),
	}

	err := d.pushSeries(context.Background(), req, distributormodel.RawProfileTypePPROF, "user-1", 0)
	require.NoError(t, err)

	ing.mtx.Lock()
	defer ing.mtx.Unlock()
	byUser := make(map[string]*pushv1.RawProfileSeries)
	for _, r := range ing.requests {
		for _, s := range r.Series {
			byUser[phlaremodel.Labels(s.Labels).Get("user_id")] = s
		}
	}
	require.Len(t, byUser, 2)

	for user, want := range map[string][]int64{"u1": {10, 1000}, "u2": {5, 500}} {
		series := byUser[user]
		require.NotNil(t, series, "missing series for user_id=%s", user)
		assert.Equal(t, "true", phlaremodel.Labels(series.Labels).Get(phlaremodel.LabelNameSampled))

		received, err := pprof2.RawFromBytes(series.Samples[0].RawProfile)
		require.NoError(t, err)
		require.Len(t, received.Sample, 1)
		assert.Equal(t, want, received.Sample[0].Value)
		assert.Empty(t, received.Sample[0].LocationId)
		assert.Empty(t, received.Sample[0].Label)
		assert.NotContains(t, received.StringTable, "bytes")
	}
}

func TestPushSeries_DropSampledOutProfiles(t *testing.T) {
	d, ing := newStripTestDistributor(t, false)

	prof := stripTestProfile()
	labels := []*typesv1.LabelPair{
		{Name: "__name__", Value: "cpu"},
		{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
	}
	req := &distributormodel.ProfileSeries{
		Labels:  labels,
		Profile: pprof2.RawFromProto(prof),
	}

	expectedMetricDelta := map[prometheus.Collector]float64{
		validation.DiscardedBytes.WithLabelValues(string(validation.SkippedBySamplingRules), "user-1"):    float64(labelsSize(labels) + int64(prof.SizeVT())),
		validation.DiscardedProfiles.WithLabelValues(string(validation.SkippedBySamplingRules), "user-1"): 1,
	}
	before := metricsDump(expectedMetricDelta)

	err := d.pushSeries(context.Background(), req, distributormodel.RawProfileTypePPROF, "user-1", 0)
	require.NoError(t, err)

	expectMetricsChange(t, before, metricsDump(expectedMetricDelta), expectedMetricDelta)

	ing.mtx.Lock()
	defer ing.mtx.Unlock()
	assert.Empty(t, ing.requests)
}
