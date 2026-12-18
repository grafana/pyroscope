package adaptiveplacement

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/grafana/pyroscope/v2/pkg/segmentwriter/client/distributor/placement/adaptiveplacement/adaptive_placementpb"
)

// Ruler builds placement rules based on distribution stats.
//
// Ruler is not safe for concurrent use: the caller should
// ensure synchronization.
type Ruler struct {
	limits   Limits
	datasets map[datasetKey]*datasetShards
}

func NewRuler(limits Limits) *Ruler {
	return &Ruler{
		limits:   limits,
		datasets: make(map[datasetKey]*datasetShards),
	}
}

func (r *Ruler) Load(rules *adaptive_placementpb.PlacementRules) {
	tenantLimits := make([]PlacementLimits, len(rules.Tenants))
	for i, t := range rules.Tenants {
		tenantLimits[i] = r.limits.PlacementLimits(t.TenantId)
	}
	for _, ds := range rules.Datasets {
		k := datasetKey{
			tenant:  rules.Tenants[ds.Tenant].TenantId,
			dataset: ds.Name,
		}
		limits := tenantLimits[ds.Tenant]
		dataset := &datasetShards{
			allocator:     newShardAllocator(limits),
			lastUpdate:    rules.CreatedAt,
			tenantShards:  ds.TenantShardLimit,
			datasetShards: ds.DatasetShardLimit,
			loadBalancing: ds.LoadBalancing,
		}
		// NOTE(kolesnikovae): We prohibit decreasing the number
		// of shards for the dataset till the expiration of the
		// decay window since the moment rules were created. Thus,
		// if statistics are not available or populated slowly,
		// we won't shrink the dataset prematurely but will be
		// able to scale out if needed.
		dataset.allocator.decayOffset = rules.CreatedAt
		dataset.allocator.currentMin = int(ds.DatasetShardLimit)
		r.datasets[k] = dataset
	}
}

func (r *Ruler) BuildRules(stats *adaptive_placementpb.DistributionStats) *adaptive_placementpb.PlacementRules {
	rules := adaptive_placementpb.PlacementRules{
		Tenants:   make([]*adaptive_placementpb.TenantPlacement, len(stats.Tenants)),
		Datasets:  make([]*adaptive_placementpb.DatasetPlacement, len(stats.Datasets)),
		CreatedAt: stats.CreatedAt,
	}

	tenantLimits := make([]PlacementLimits, len(stats.Tenants))
	tenants := make(map[string]int)
	for i, t := range stats.Tenants {
		tenants[t.TenantId] = i
		tenantLimits[i] = r.limits.PlacementLimits(t.TenantId)
		rules.Tenants[i] = &adaptive_placementpb.TenantPlacement{
			TenantId: t.TenantId,
		}
	}

	for i, datasetStats := range stats.Datasets {
		k := datasetKey{
			tenant:  rules.Tenants[datasetStats.Tenant].TenantId,
			dataset: datasetStats.Name,
		}
		limits := tenantLimits[datasetStats.Tenant]
		dataset, ok := r.datasets[k]
		if !ok {
			dataset = &datasetShards{
				allocator:     new(shardAllocator),
				lastUpdate:    stats.CreatedAt,
				tenantShards:  limits.TenantShards,
				datasetShards: limits.DefaultDatasetShards,
				loadBalancing: limits.LoadBalancing.proto(),
			}
			r.datasets[k] = dataset
		}
		rules.Datasets[i] = dataset.placement(datasetStats, limits, stats)
	}

	// Include datasets that were not present in the current stats.
	// Although, not strictly required, we iterate over the keys
	// in a deterministic order to make the output deterministic.
	keys := make([]datasetKey, 0, len(r.datasets))
	for k, dataset := range r.datasets {
		if dataset.lastUpdate < stats.CreatedAt {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b datasetKey) int {
		return a.compare(b)
	})

	for _, k := range keys {
		dataset := r.datasets[k]
		t, ok := tenants[k.tenant]
		if !ok {
			t = len(rules.Tenants)
			tenants[k.tenant] = t
			rules.Tenants = append(rules.Tenants, &adaptive_placementpb.TenantPlacement{
				TenantId: k.tenant,
			})
		}
		rules.Datasets = append(rules.Datasets, &adaptive_placementpb.DatasetPlacement{
			Tenant:            uint32(t),
			Name:              k.dataset,
			TenantShardLimit:  dataset.tenantShards,
			DatasetShardLimit: dataset.datasetShards,
			LoadBalancing:     dataset.loadBalancing,
		})
	}

	return &rules
}

func (r *Ruler) Expire(before time.Time) {
	for k, ds := range r.datasets {
		if time.Unix(0, ds.lastUpdate).Before(before) {
			delete(r.datasets, k)
		}
	}
}

type datasetKey struct{ tenant, dataset string }

func (k datasetKey) compare(x datasetKey) int {
	if c := strings.Compare(k.tenant, x.tenant); c != 0 {
		return c
	}
	return strings.Compare(k.dataset, x.dataset)
}

type datasetShards struct {
	allocator *shardAllocator
	// Last time the dataset was updated,
	// according to the stats update time.
	lastUpdate int64
	// Limits.
	tenantShards  uint64
	datasetShards uint64
	loadBalancing adaptive_placementpb.LoadBalancing
}

func (d *datasetShards) placement(
	stats *adaptive_placementpb.DatasetStats,
	limits PlacementLimits,
	snapshot *adaptive_placementpb.DistributionStats,
) *adaptive_placementpb.DatasetPlacement {
	d.lastUpdate = snapshot.CreatedAt
	d.allocator.setLimits(limits)
	d.tenantShards = limits.TenantShards
	d.datasetShards = uint64(d.allocator.observe(sum(stats.Usage), snapshot.CreatedAt))
	switch limits.LoadBalancing {
	case DynamicLoadBalancing, DynamicV2LoadBalancing:
		// Both dynamic modes retain round-robin once it has been selected.
		if d.loadBalancing == adaptive_placementpb.LoadBalancing_LOAD_BALANCING_ROUND_ROBIN {
			break
		}
		usage, deviation := stats.Usage, stats.StdDev
		if limits.LoadBalancing == DynamicV2LoadBalancing {
			usage = usageByShardID(stats, snapshot.Shards)
			deviation = stdDev(usage)
		}
		d.loadBalancing = loadBalancingStrategy(usage, deviation, d.allocator.unitSize, d.allocator.target).proto()
	default:
		d.loadBalancing = limits.LoadBalancing.proto()
	}
	return &adaptive_placementpb.DatasetPlacement{
		Tenant:            stats.Tenant,
		Name:              stats.Name,
		TenantShardLimit:  d.tenantShards,
		DatasetShardLimit: d.datasetShards,
		LoadBalancing:     d.loadBalancing,
	}
}

// After relocation, the previous owner's rate decays as the new owner's rate grows.
// Combine them for routing while retaining the per-owner statistics for reporting.
func usageByShardID(stats *adaptive_placementpb.DatasetStats, shards []*adaptive_placementpb.ShardStats) []uint64 {
	if len(stats.Shards) < 2 {
		return stats.Usage
	}
	byID := make(map[uint32]uint64, len(stats.Shards))
	for i, ref := range stats.Shards {
		byID[shards[ref].Id] += stats.Usage[i]
	}
	if len(byID) == len(stats.Usage) {
		return stats.Usage
	}
	return slices.Collect(maps.Values(byID))
}
