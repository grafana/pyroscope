package distributor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/ring/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	pushv1 "github.com/grafana/pyroscope/api/gen/proto/go/push/v1"
	segmentwriterv1 "github.com/grafana/pyroscope/api/gen/proto/go/segmentwriter/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/distributor/inflight"
	distributormodel "github.com/grafana/pyroscope/v2/pkg/distributor/model"
	"github.com/grafana/pyroscope/v2/pkg/distributor/writepath"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	pprof2 "github.com/grafana/pyroscope/v2/pkg/pprof"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/testhelper"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

// blockingSegmentWriter holds every Push until release is closed.
type blockingSegmentWriter struct {
	release chan struct{}
	started chan struct{}
}

func newBlockingSegmentWriter(pushes int) *blockingSegmentWriter {
	return &blockingSegmentWriter{
		release: make(chan struct{}),
		started: make(chan struct{}, pushes),
	}
}

func (s *blockingSegmentWriter) CheckReady(context.Context) error { return nil }

func (s *blockingSegmentWriter) Push(context.Context, *segmentwriterv1.PushRequest) (*segmentwriterv1.PushResponse, error) {
	s.started <- struct{}{}
	<-s.release
	return &segmentwriterv1.PushResponse{}, nil
}

func newInflightDistributor(t *testing.T, reg prometheus.Registerer, maxInflightBytes int64, async bool, sw SegmentWriterClient) *Distributor {
	t.Helper()
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		l := validation.MockDefaultLimits()
		l.WritePathOverrides.WritePath = writepath.SegmentWriterPath
		l.WritePathOverrides.AsyncIngest = async
		tenantLimits["user-1"] = l
	})
	d, err := New(
		Config{DistributorRing: ringConfig, MaxInflightBytes: maxInflightBytes},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
		&poolFactory{f: func(addr string) (client.PoolClient, error) { return newFakeIngester(t, false), nil }},
		overrides, reg, log.NewNopLogger(), sw,
	)
	require.NoError(t, err)
	return d
}

func newInflightRequest(series int) *distributormodel.PushRequest {
	return &distributormodel.PushRequest{
		RawProfileType: distributormodel.RawProfileTypePPROF,
		Series:         probeProfileSeries(series),
	}
}

func TestPushBatch_MaxInflightBytes(t *testing.T) {
	const series = 4
	size, profiles := inflightBytes(newInflightRequest(series))
	require.Positive(t, size)
	require.Equal(t, int64(series), profiles)

	t.Run("request that fits is accepted", func(t *testing.T) {
		d := newInflightDistributor(t, nil, size, false, &probeSegmentWriter{})
		ctx := tenant.InjectTenantID(context.Background(), "user-1")
		require.NoError(t, d.PushBatch(ctx, newInflightRequest(series)))
		assert.Equal(t, int64(0), d.inflight.Bytes())
	})

	t.Run("request that exceeds the limit is rejected with 503", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		d := newInflightDistributor(t, reg, size-1, false, &probeSegmentWriter{})
		ctx := tenant.InjectTenantID(context.Background(), "user-1")

		// The discard metrics are process-wide, so compare deltas.
		discardedBytes := validation.DiscardedBytes.WithLabelValues(reasonMaxInflightBytes, "user-1")
		discardedProfiles := validation.DiscardedProfiles.WithLabelValues(reasonMaxInflightBytes, "user-1")
		bytesBefore := testutil.ToFloat64(discardedBytes)
		profilesBefore := testutil.ToFloat64(discardedProfiles)

		err := d.PushBatch(ctx, newInflightRequest(series))
		require.Error(t, err)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		assert.Equal(t, int64(0), d.inflight.Bytes(), "the rejected reservation is released")

		assert.Equal(t, float64(1), testutil.ToFloat64(
			d.metrics.rejectedRequests.WithLabelValues(reasonMaxInflightBytes)))
		assert.Equal(t, float64(size-1), testutil.ToFloat64(d.metrics.inflightBytesLimit))

		// The rejected data is attributed to the tenant that was turned away.
		assert.Equal(t, float64(size), testutil.ToFloat64(discardedBytes)-bytesBefore)
		assert.Equal(t, float64(profiles), testutil.ToFloat64(discardedProfiles)-profilesBefore)
	})

	t.Run("the rejection series exists before the first rejection", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		newInflightDistributor(t, reg, size, false, &probeSegmentWriter{})
		assert.Equal(t, 1, testutil.CollectAndCount(reg, "pyroscope_distributor_rejected_requests_total"))
	})

	t.Run("the high watermark records the peak of a rejected request", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		d := newInflightDistributor(t, reg, size-1, false, &probeSegmentWriter{})
		ctx := tenant.InjectTenantID(context.Background(), "user-1")
		require.Error(t, d.PushBatch(ctx, newInflightRequest(series)))

		bs, err := testutil.CollectAndFormat(reg, expfmt.TypeTextPlain,
			"pyroscope_distributor_inflight_bytes_high_watermark")
		require.NoError(t, err)
		assert.Contains(t, string(bs),
			fmt.Sprintf(`pyroscope_distributor_inflight_bytes_high_watermark{quantile="1"} %d`, size))
	})

	t.Run("the limit is disabled by default", func(t *testing.T) {
		d := newInflightDistributor(t, nil, 0, false, &probeSegmentWriter{})
		ctx := tenant.InjectTenantID(context.Background(), "user-1")
		require.NoError(t, d.PushBatch(ctx, newInflightRequest(series)))
	})
}

func TestPushBatch_MaxInflightBytes_AsyncWritePath(t *testing.T) {
	sw := newBlockingSegmentWriter(1)
	d := newInflightDistributor(t, nil, 0, true, sw)
	ctx := tenant.InjectTenantID(context.Background(), "user-1")

	// The client is served as soon as the request is handed over to the
	// segment writer, but the profile is still held in memory.
	require.NoError(t, d.PushBatch(ctx, newInflightRequest(1)))
	select {
	case <-sw.started:
	case <-time.After(10 * time.Second):
		t.Fatal("segment writer was not called")
	}
	assert.Positive(t, d.inflight.Bytes(), "bytes stay reserved while the async write is in flight")

	close(sw.release)
	assert.Eventually(t, func() bool { return d.inflight.Bytes() == 0 },
		10*time.Second, 10*time.Millisecond, "bytes are released once the async write completes")
}

func TestInflightBytes(t *testing.T) {
	t.Parallel()

	t.Run("nil profiles are skipped", func(t *testing.T) {
		req := &distributormodel.PushRequest{Series: []*distributormodel.ProfileSeries{{}}}
		size, profiles := inflightBytes(req)
		assert.Equal(t, int64(0), size)
		assert.Equal(t, int64(0), profiles)
	})

	t.Run("profiles decoded from bytes report their raw size", func(t *testing.T) {
		profile := collectTestProfileBytes(t)
		decoded, err := pprof2.RawFromBytes(profile)
		require.NoError(t, err)
		req := &distributormodel.PushRequest{
			Series: []*distributormodel.ProfileSeries{{Profile: decoded}},
		}
		size, profiles := inflightBytes(req)
		assert.Equal(t, int64(decoded.RawSize()), size)
		assert.Equal(t, int64(1), profiles)
		assert.Zero(t, req.Series[0].EncodedSize, "the raw size needs no encoding")
	})

	t.Run("profiles built in-process fall back to the encoded size", func(t *testing.T) {
		p := newProbeProfile()
		require.Zero(t, p.RawSize())
		req := &distributormodel.PushRequest{
			Series: []*distributormodel.ProfileSeries{{Profile: p}, {Profile: p}},
		}
		size, profiles := inflightBytes(req)
		assert.Equal(t, int64(2*p.SizeVT()), size)
		assert.Equal(t, int64(2), profiles)
	})

	t.Run("the encoded size is measured once", func(t *testing.T) {
		p := newProbeProfile()
		received := p.SizeVT()
		req := &distributormodel.PushRequest{
			Series: []*distributormodel.ProfileSeries{{Profile: p}},
		}
		size, _ := inflightBytes(req)
		require.Equal(t, int64(received), size)
		require.Equal(t, received, req.Series[0].EncodedSize)

		// Later processing modifies the profile; the size as received holds.
		p.Sample = append(p.Sample, &profilev1.Sample{LocationId: []uint64{1}, Value: []int64{1}})
		require.NotEqual(t, received, p.SizeVT())
		size, _ = inflightBytes(req)
		assert.Equal(t, int64(received), size)
	})
}

// The size the inflight accounting measured is the size pushSeries would
// otherwise measure again, as the profile has not been modified in between.
func TestPushSeries_ReusesEncodedSize(t *testing.T) {
	d := newInflightDistributor(t, nil, 0, false, &probeSegmentWriter{})
	ctx := tenant.InjectTenantID(context.Background(), "user-1")
	req := newInflightRequest(1)
	req.RawProfileType = distributormodel.RawProfileTypeOTEL
	series := req.Series[0]

	// Tamper with the measured size, so that its reuse can be told apart from
	// a fresh measurement.
	inflightBytes(req)
	const offset = 1000
	series.EncodedSize += offset
	measured := series.Profile.SizeVT()

	require.NoError(t, d.pushSeries(ctx, series, req.RawProfileType, "user-1", 0))
	assert.Equal(t, labelsSize(series.Labels)+int64(measured+offset), series.TotalBytesUncompressed)
}

// blockingIngester holds every Push until release is closed.
type blockingIngester struct {
	testhelper.FakePoolClient
	started chan struct{}
	release chan struct{}
}

func (i *blockingIngester) List(context.Context, *grpc_health_v1.HealthListRequest, ...grpc.CallOption) (*grpc_health_v1.HealthListResponse, error) {
	return nil, errors.New("not implemented")
}

func (i *blockingIngester) Push(context.Context, *connect.Request[pushv1.PushRequest]) (*connect.Response[pushv1.PushResponse], error) {
	i.started <- struct{}{}
	<-i.release
	return connect.NewResponse(&pushv1.PushResponse{}), nil
}

func TestPushBatch_MaxInflightBytes_IngesterQuorum(t *testing.T) {
	slow := &blockingIngester{started: make(chan struct{}, 1), release: make(chan struct{})}
	fast := newFakeIngester(t, false)
	ingesters := map[string]client.PoolClient{"1": fast, "2": fast, "3": slow}

	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		tenantLimits["user-1"] = validation.MockDefaultLimits()
	})
	d, err := New(
		Config{DistributorRing: ringConfig, PushTimeout: time.Minute},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "1"}, {Addr: "2"}, {Addr: "3"}}, 3),
		&poolFactory{f: func(addr string) (client.PoolClient, error) { return ingesters[addr], nil }},
		overrides, nil, log.NewNopLogger(), nil,
	)
	require.NoError(t, err)

	ctx := tenant.InjectTenantID(context.Background(), "user-1")
	// Quorum is 2 of 3, so the push returns while the third replica is still
	// holding the profile.
	require.NoError(t, d.PushBatch(ctx, newInflightRequest(1)))
	select {
	case <-slow.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the blocked replica was never called")
	}
	assert.Positive(t, d.inflight.Bytes(), "bytes stay reserved while a replica is still writing")

	close(slow.release)
	assert.Eventually(t, func() bool { return d.inflight.Bytes() == 0 },
		10*time.Second, 10*time.Millisecond, "bytes are released once every replica is done")
}

// inflightRecordingSegmentWriter captures, for every push, whether the request carried
// an inflight reservation and how many bytes the limiter held at that moment.
type inflightRecordingSegmentWriter struct {
	// +checklocksignore: Thread-safe object
	limiter *inflight.Limiter

	mu sync.Mutex
	// +checklocks:mu
	reserved []bool
	// +checklocks:mu
	bytes []int64
}

func (s *inflightRecordingSegmentWriter) CheckReady(context.Context) error { return nil }

func (s *inflightRecordingSegmentWriter) Push(ctx context.Context, _ *segmentwriterv1.PushRequest) (*segmentwriterv1.PushResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved = append(s.reserved, inflight.FromContext(ctx) != nil)
	s.bytes = append(s.bytes, s.limiter.Bytes())
	return &segmentwriterv1.PushResponse{}, nil
}

func (s *inflightRecordingSegmentWriter) snapshot() ([]bool, []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.reserved...), append([]int64(nil), s.bytes...)
}

func TestPushBatch_MaxInflightBytes_Aggregation(t *testing.T) {
	sw := new(inflightRecordingSegmentWriter)
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		l := validation.MockDefaultLimits()
		l.WritePathOverrides.WritePath = writepath.SegmentWriterPath
		l.DistributorAggregationPeriod = model.Duration(time.Second)
		l.DistributorAggregationWindow = model.Duration(time.Second)
		tenantLimits["user-1"] = l
	})
	d, err := New(
		Config{DistributorRing: ringConfig, PushTimeout: time.Minute},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
		&poolFactory{f: func(addr string) (client.PoolClient, error) { return newFakeIngester(t, false), nil }},
		overrides, nil, log.NewNopLogger(), sw,
	)
	require.NoError(t, err)
	sw.limiter = d.inflight

	ctx := tenant.InjectTenantID(context.Background(), "user-1")
	const (
		clients  = 10
		requests = 10
	)
	var wg sync.WaitGroup
	wg.Add(clients)
	for i := 0; i < clients; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < requests; j++ {
				assert.NoError(t, d.PushBatch(ctx, newInflightRequest(1)))
			}
		}()
	}
	wg.Wait()
	d.asyncRequests.Wait()

	reserved, bytes := sw.snapshot()
	require.NotEmpty(t, reserved)
	require.Less(t, len(reserved), clients*requests, "aggregation should have collapsed some requests")
	// Aggregated profiles are a fresh allocation sent after the originating
	// request has returned, so they need a reservation of their own.
	assert.NotContains(t, reserved, false, "every write to the segment writer carries a reservation")
	assert.NotContains(t, bytes, int64(0), "the reservation is held for the duration of the write")

	assert.Equal(t, int64(0), d.inflight.Bytes())
}

func TestPushBatch_MaxInflightBytes_PendingAggregates(t *testing.T) {
	sw := new(inflightRecordingSegmentWriter)
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		l := validation.MockDefaultLimits()
		l.WritePathOverrides.WritePath = writepath.SegmentWriterPath
		l.DistributorAggregationPeriod = model.Duration(time.Second)
		l.DistributorAggregationWindow = model.Duration(time.Second)
		tenantLimits["user-1"] = l
	})
	d, err := New(
		Config{DistributorRing: ringConfig, PushTimeout: time.Minute},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
		&poolFactory{f: func(addr string) (client.PoolClient, error) { return newFakeIngester(t, false), nil }},
		overrides, nil, log.NewNopLogger(), sw,
	)
	require.NoError(t, err)
	sw.limiter = d.inflight

	ctx := tenant.InjectTenantID(context.Background(), "user-1")
	// Two pushes of the same series: the second is aggregated, which leaves a
	// merge accumulator buffered until the window closes.
	for i := 0; i < 2; i++ {
		require.NoError(t, d.PushBatch(ctx, newInflightRequest(1)))
	}
	require.Positive(t, d.inflight.Bytes(),
		"the buffered aggregate stays reserved after its contributors are answered")

	d.asyncRequests.Wait()
	assert.Equal(t, int64(0), d.inflight.Bytes(), "released once the aggregate is written")
}

// distinctStackRequest builds a request for one fixed series whose profile
// carries a stack unique to n, so each contribution grows the aggregate the
// merge accumulates rather than folding into what is already there.
func distinctStackRequest(n int) *distributormodel.PushRequest {
	fn := fmt.Sprintf("fn_%d", n)
	return &distributormodel.PushRequest{
		RawProfileType: distributormodel.RawProfileTypePPROF,
		Series: []*distributormodel.ProfileSeries{{
			Labels: []*typesv1.LabelPair{
				{Name: ProfileName, Value: "process_cpu"},
				{Name: phlaremodel.LabelNameServiceName, Value: "svc"},
			},
			Profile: pprof2.RawFromProto(&profilev1.Profile{
				SampleType:  []*profilev1.ValueType{{Type: 1, Unit: 2}},
				Sample:      []*profilev1.Sample{{LocationId: []uint64{1}, Value: []int64{1}}},
				Mapping:     []*profilev1.Mapping{{Id: 1, HasFunctions: true}},
				Location:    []*profilev1.Location{{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}}},
				Function:    []*profilev1.Function{{Id: 1, Name: 3, SystemName: 3, Filename: 4}},
				StringTable: []string{"", "cpu", "nanoseconds", fn, fn + ".go"},
			}),
		}},
	}
}

func TestPushBatch_MaxInflightBytes_AggregateGrowth(t *testing.T) {
	sw := new(inflightRecordingSegmentWriter)
	overrides := validation.MockOverrides(func(defaults *validation.Limits, tenantLimits map[string]*validation.Limits) {
		l := validation.MockDefaultLimits()
		l.WritePathOverrides.WritePath = writepath.SegmentWriterPath
		l.DistributorAggregationPeriod = model.Duration(time.Second)
		l.DistributorAggregationWindow = model.Duration(time.Second)
		tenantLimits["user-1"] = l
	})
	d, err := New(
		Config{DistributorRing: ringConfig, PushTimeout: time.Minute},
		testhelper.NewMockRing([]ring.InstanceDesc{{Addr: "foo"}}, 3),
		&poolFactory{f: func(addr string) (client.PoolClient, error) { return newFakeIngester(t, false), nil }},
		overrides, nil, log.NewNopLogger(), sw,
	)
	require.NoError(t, err)
	sw.limiter = d.inflight

	ctx := tenant.InjectTenantID(context.Background(), "user-1")
	const contributions = 200
	for i := 0; i < contributions; i++ {
		require.NoError(t, d.PushBatch(ctx, distinctStackRequest(i)))
	}

	// Every contribution is charged to the aggregate, so the reservation tracks
	// the accumulator as it grows instead of staying at the first profile.
	// Profiles are normalized before they are merged, so the charged size is
	// close to but not exactly the size measured here: bracket it rather than
	// pin it.
	one, _ := inflightBytes(distinctStackRequest(0))
	require.Positive(t, one)
	reserved := d.inflight.Bytes()
	assert.Greater(t, reserved, contributions/2*one,
		"the reservation grows with every contribution, not just the first")
	assert.LessOrEqual(t, reserved, 2*contributions*one,
		"and stays within the sum of the contributions")

	d.asyncRequests.Wait()
	assert.Equal(t, int64(0), d.inflight.Bytes())
}
