package adaptiveplacement

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/grafana/pyroscope/v2/pkg/iter"
	"github.com/grafana/pyroscope/v2/pkg/segmentwriter/client/distributor/placement/adaptiveplacement/adaptive_placementpb"
)

type mockLimits struct{ mock.Mock }

func (m *mockLimits) PlacementLimits(tenant string) PlacementLimits {
	return m.Called(tenant).Get(0).(PlacementLimits)
}

func Test_Ruler(t *testing.T) {
	const unitSize = 512 << 10
	defaults := PlacementLimits{
		TenantShards:         10,
		DefaultDatasetShards: 2,
		MinDatasetShards:     1,
		MaxDatasetShards:     10,
		UnitSizeBytes:        unitSize,
		BurstWindow:          17 * time.Minute,
		DecayWindow:          19 * time.Minute,
		LoadBalancing:        DynamicLoadBalancing,
	}

	withDefaults := func(fn func(*PlacementLimits)) PlacementLimits {
		limits := defaults
		fn(&limits)
		return limits
	}

	defaultLimits := withDefaults(func(l *PlacementLimits) {})

	m := new(mockLimits)
	m.On("PlacementLimits", "tenant-a").
		Return(withDefaults(func(l *PlacementLimits) {
			l.TenantShards = 20
			l.DefaultDatasetShards = 3
		}))

	m.On("PlacementLimits", "tenant-b").Return(withDefaults(func(l *PlacementLimits) {
		l.LoadBalancing = FingerprintLoadBalancing
	}))

	m.On("PlacementLimits", "tenant-c").Return(defaultLimits)

	m.On("PlacementLimits", "tenant-d").Return(withDefaults(func(l *PlacementLimits) {
		l.MinDatasetShards = 5
		l.LoadBalancing = RoundRobinLoadBalancing
	}))

	oldRules := &adaptive_placementpb.PlacementRules{
		Tenants: []*adaptive_placementpb.TenantPlacement{
			{TenantId: "tenant-a"},
			{TenantId: "tenant-b"},
			{TenantId: "tenant-c"},
		},
		Datasets: []*adaptive_placementpb.DatasetPlacement{
			{
				Tenant:            0,
				Name:              "dataset-a",
				TenantShardLimit:  2,
				DatasetShardLimit: 5,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_ROUND_ROBIN,
			},
			{
				Tenant:            1,
				Name:              "dataset-b",
				TenantShardLimit:  2,
				DatasetShardLimit: 3,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_ROUND_ROBIN,
			},
			{
				Tenant:            2,
				Name:              "dataset-c",
				TenantShardLimit:  2,
				DatasetShardLimit: 3,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_FINGERPRINT,
			},
		},
	}

	stats := &adaptive_placementpb.DistributionStats{
		Tenants: []*adaptive_placementpb.TenantStats{
			{TenantId: "tenant-a"},
			{TenantId: "tenant-b"},
			{TenantId: "tenant-c"},
			{TenantId: "tenant-d"},
		},
		Datasets: []*adaptive_placementpb.DatasetStats{
			{
				Tenant: 0,
				Name:   "dataset-a",
				Shards: []uint32{0, 1, 2, 3, 4},
				Usage:  []uint64{unitSize, unitSize, unitSize, unitSize, unitSize / 2},
			},
			{
				Tenant: 1,
				Name:   "dataset-b",
				Shards: []uint32{0, 1, 2},
				Usage:  []uint64{unitSize, unitSize, unitSize},
			},
			{
				Tenant: 2,
				Name:   "dataset-c",
				Shards: []uint32{0, 1, 2},
				Usage:  []uint64{unitSize, unitSize, unitSize / 2},
			},
			{
				Tenant: 3,
				Name:   "dataset-d",
				Shards: []uint32{0},
				Usage:  []uint64{unitSize},
			},
		},
		Shards: []*adaptive_placementpb.ShardStats{
			{Id: 1, Owner: "node-a"},
			{Id: 2, Owner: "node-b"},
			{Id: 3, Owner: "node-c"},
			{Id: 4, Owner: "node-a"},
			{Id: 5, Owner: "node-c"},
		},
		CreatedAt: 1,
	}

	expected := &adaptive_placementpb.PlacementRules{
		CreatedAt: 1,
		Tenants: []*adaptive_placementpb.TenantPlacement{
			{TenantId: "tenant-a"},
			{TenantId: "tenant-b"},
			{TenantId: "tenant-c"},
			{TenantId: "tenant-d"},
		},
		Datasets: []*adaptive_placementpb.DatasetPlacement{
			{
				Tenant:            0,
				Name:              "dataset-a",
				TenantShardLimit:  20,
				DatasetShardLimit: 5,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_ROUND_ROBIN,
			},
			{
				Tenant:            1,
				Name:              "dataset-b",
				TenantShardLimit:  10,
				DatasetShardLimit: 4,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_FINGERPRINT,
			},
			{
				Tenant:            2,
				Name:              "dataset-c",
				TenantShardLimit:  10,
				DatasetShardLimit: 3,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_FINGERPRINT,
			},
			{
				Tenant:            3,
				Name:              "dataset-d",
				TenantShardLimit:  10,
				DatasetShardLimit: 5,
				LoadBalancing:     adaptive_placementpb.LoadBalancing_LOAD_BALANCING_ROUND_ROBIN,
			},
		},
	}

	ruler := NewRuler(m)
	ruler.Load(oldRules)
	assert.Equal(t, expected.String(), ruler.BuildRules(stats).String())

	// Next update only includes tenant-a dataset-a.
	// We expect that dataset-b and dataset-c will still be present.
	update := &adaptive_placementpb.DistributionStats{
		Tenants: []*adaptive_placementpb.TenantStats{
			{TenantId: "tenant-a"},
		},
		Datasets: []*adaptive_placementpb.DatasetStats{
			{
				Tenant: 0,
				Name:   "dataset-a",
				Shards: []uint32{0, 1, 2, 3, 4},
				Usage:  []uint64{unitSize, unitSize, unitSize, unitSize, unitSize / 2},
			},
		},
		Shards: []*adaptive_placementpb.ShardStats{
			{Id: 1, Owner: "node-a"},
			{Id: 2, Owner: "node-b"},
			{Id: 3, Owner: "node-c"},
			{Id: 4, Owner: "node-a"},
			{Id: 5, Owner: "node-c"},
		},
		CreatedAt: 2,
	}

	expected.CreatedAt = 2
	assert.Equal(t, expected.String(), ruler.BuildRules(update).String())

	ruler.Expire(time.Now())
	expected = &adaptive_placementpb.PlacementRules{CreatedAt: 3}
	empty := &adaptive_placementpb.DistributionStats{CreatedAt: 3}
	assert.Equal(t, expected.String(), ruler.BuildRules(empty).String())
}

func TestRulerDynamicRouting(t *testing.T) {
	cfg := DefaultConfig()
	var optIn PlacementLimits
	flags := new(flag.FlagSet)
	optIn.RegisterFlags(flags)
	legacy := optIn
	require.Equal(t, DynamicLoadBalancing, legacy.LoadBalancing)
	require.NoError(t, flags.Set("adaptive-placement.load-balancing", "dynamic-v2"))

	unit := optIn.UnitSizeBytes
	var samples []Sample
	for i, size := range []uint64{3 * unit, unit / 4, unit / 4, unit / 4} {
		samples = append(samples, Sample{TenantID: "tenant", DatasetName: "api", ShardID: uint32(i + 1), Size: size})
	}

	// The legacy rate calculation divides the deviation by the build interval in seconds.
	for _, tc := range []struct {
		interval   time.Duration
		wantLegacy LoadBalancing
	}{
		{time.Second, RoundRobinLoadBalancing},
		{cfg.PlacementUpdateInterval, FingerprintLoadBalancing},
		{30 * time.Second, FingerprintLoadBalancing},
	} {
		t.Run(tc.interval.String(), func(t *testing.T) {
			stats := NewDistributionStats(cfg.StatsAggregationWindow)
			now := time.Unix(1, 0)
			var snapshot *adaptive_placementpb.DistributionStats
			for range int(2 * cfg.StatsAggregationWindow / tc.interval) {
				for range int(tc.interval / time.Second) {
					stats.recordStats(now.UnixNano(), iter.NewSliceIterator(samples))
					now = now.Add(time.Second)
				}
				snapshot = stats.build(now.UnixNano())
			}

			route := func(policy PlacementLimits) adaptive_placementpb.LoadBalancing {
				limits := new(mockLimits)
				limits.On("PlacementLimits", "tenant").Return(policy)
				return NewRuler(limits).BuildRules(snapshot).Datasets[0].LoadBalancing
			}
			assert.Equal(t, tc.wantLegacy.proto(), route(legacy))
			assert.Equal(t, RoundRobinLoadBalancing.proto(), route(optIn))
		})
	}
}

func TestRulerDynamicV2Relocation(t *testing.T) {
	var policy PlacementLimits
	policy.RegisterFlags(new(flag.FlagSet))
	policy.LoadBalancing = DynamicV2LoadBalancing
	policy.UnitSizeBytes = 10_000
	limits := new(mockLimits)
	limits.On("PlacementLimits", "tenant").Return(policy)

	// Shard 8 moved from writer A to writer B. Both owners still have a rate.
	stats := &adaptive_placementpb.DistributionStats{
		Tenants: []*adaptive_placementpb.TenantStats{{TenantId: "tenant"}},
		Shards: []*adaptive_placementpb.ShardStats{
			{Id: 8, Owner: "A"}, {Id: 1}, {Id: 2}, {Id: 3}, {Id: 4},
			{Id: 5}, {Id: 6}, {Id: 7}, {Id: 8, Owner: "B"},
		},
	}
	for _, tc := range []struct {
		usage  []uint64
		target uint64
		want   LoadBalancing
	}{
		// Counting both owners separately raises relative deviation from 45% to 58%.
		{[]uint64{21000, 8000, 8000, 8000, 8000, 8000, 8000, 7500, 500}, 8, FingerprintLoadBalancing},
		// Neither owner alone exceeds the hot shard threshold, but their sum does.
		{[]uint64{7500, 7500, 7500, 7500, 7500, 7500, 7500, 12500, 12500}, 8, RoundRobinLoadBalancing},
		// Eight shards fall below half the target of 17, even with nine owner entries.
		{[]uint64{110000, 8000, 8000, 8000, 8000, 8000, 8000, 7500, 500}, 17, FingerprintLoadBalancing},
	} {
		stats.Datasets = []*adaptive_placementpb.DatasetStats{{
			Name: "api", Shards: []uint32{1, 2, 3, 4, 5, 6, 7, 0, 8}, Usage: tc.usage,
		}}
		rule := NewRuler(limits).BuildRules(stats).Datasets[0]
		assert.Equal(t, tc.target, rule.DatasetShardLimit)
		assert.Equal(t, tc.want.proto(), rule.LoadBalancing, "usage %v", tc.usage)
	}
}
