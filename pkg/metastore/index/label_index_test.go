package index

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/block/metadata"
	indexstore "github.com/grafana/pyroscope/v2/pkg/metastore/index/store"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/test"
	"github.com/grafana/pyroscope/v2/pkg/util"
)

var (
	labelTestTenants      = []string{"tenant-a", "tenant-b", "tenant-c"}
	labelTestServices     = []string{"svc-0", "svc-1", "svc-2", "svc-3", "svc-4"}
	labelTestProfileTypes = []string{"cpu", "alloc", "inuse", "wall"}
	labelTestExprs        = []string{`{}`, `{service_name="svc-1"}`, `{service_name=~"svc-[12]"}`, `{service_name!="svc-1"}`, `{__profile_type__="cpu"}`}
	labelTestLabels       = [][]string{
		{model.LabelNameProfileType},
		{model.LabelNameServiceName, model.LabelNameProfileType},
		{model.LabelNameServiceName},
	}
)

type labelTestDataset struct {
	tenant       string
	service      string
	profileTypes []string
	minTime      int64
	maxTime      int64
}

type labelTestBlock struct {
	id       ulid.ULID
	tenant   string
	shard    uint32
	level    uint32
	datasets []labelTestDataset
}

func (b labelTestBlock) meta() *metastorev1.BlockMeta {
	st := metadata.NewStringTable()
	md := &metastorev1.BlockMeta{
		Id:              b.id.String(),
		Tenant:          st.Put(b.tenant),
		Shard:           b.shard,
		CompactionLevel: b.level,
		MinTime:         b.datasets[0].minTime,
		MaxTime:         b.datasets[0].maxTime,
	}
	lb := metadata.NewLabelBuilder(st)
	indexed := make(map[string]struct{})
	for _, d := range b.datasets {
		md.MinTime = min(md.MinTime, d.minTime)
		md.MaxTime = max(md.MaxTime, d.maxTime)
		for _, pt := range d.profileTypes {
			lb.WithLabelSet(model.LabelNameServiceName, d.service, model.LabelNameProfileType, pt)
		}
		md.Datasets = append(md.Datasets, &metastorev1.Dataset{
			Tenant:  st.Put(d.tenant),
			Name:    st.Put(d.service),
			MinTime: d.minTime,
			MaxTime: d.maxTime,
			Labels:  lb.Build(),
		})
		if _, ok := indexed[d.tenant]; !ok {
			indexed[d.tenant] = struct{}{}
			md.Datasets = append(md.Datasets, &metastorev1.Dataset{
				Tenant:  st.Put(d.tenant),
				Name:    st.Put(""),
				MinTime: d.minTime,
				MaxTime: d.maxTime,
				Labels:  lb.WithLabelSet(metadata.LabelNameTenantDataset, metadata.LabelValueDatasetTSDBIndex).Build(),
			})
		}
	}
	md.StringTable = st.Strings
	return md
}

type labelTestGenerator struct {
	r       *rand.Rand
	start   time.Time
	minTime int64
	maxTime int64
}

func (g *labelTestGenerator) l0Block(at time.Time, shard uint32) labelTestBlock {
	b := labelTestBlock{
		id:    ulid.MustNew(ulid.Timestamp(at), g.r),
		shard: shard,
	}
	for _, tenant := range labelTestTenants {
		for _, svc := range labelTestServices {
			if g.r.Intn(3) != 0 {
				continue
			}
			var types []string
			for _, pt := range labelTestProfileTypes {
				if g.r.Intn(2) == 0 {
					types = append(types, pt)
				}
			}
			if len(types) == 0 {
				continue
			}
			minTime := at.Add(-time.Duration(g.r.Intn(30)) * time.Minute).UnixMilli()
			maxTime := minTime + int64(g.r.Intn(int(10*time.Minute/time.Millisecond)))
			g.minTime = min(g.minTime, minTime)
			g.maxTime = max(g.maxTime, maxTime)
			b.datasets = append(b.datasets, labelTestDataset{
				tenant:       tenant,
				service:      svc,
				profileTypes: types,
				minTime:      minTime,
				maxTime:      maxTime,
			})
		}
	}
	if len(b.datasets) == 0 {
		return g.l0Block(at, shard)
	}
	return b
}

func compactLabelTestBlocks(sources []labelTestBlock) []labelTestBlock {
	ref := sources[0]
	r := rand.New(rand.NewSource(int64(ref.id.Time())))
	var compacted []labelTestBlock
	for _, tenant := range labelTestTenants {
		b := labelTestBlock{
			id:     ulid.MustNew(ref.id.Time(), r),
			tenant: tenant,
			shard:  ref.shard,
			level:  ref.level + 1,
		}
		for _, svc := range labelTestServices {
			var merged *labelTestDataset
			for _, s := range sources {
				for _, d := range s.datasets {
					if d.tenant != tenant || d.service != svc {
						continue
					}
					if merged == nil {
						merged = &labelTestDataset{tenant: tenant, service: svc, minTime: d.minTime, maxTime: d.maxTime}
					}
					merged.minTime = min(merged.minTime, d.minTime)
					merged.maxTime = max(merged.maxTime, d.maxTime)
					for _, pt := range d.profileTypes {
						if !slices.Contains(merged.profileTypes, pt) {
							merged.profileTypes = append(merged.profileTypes, pt)
						}
					}
				}
			}
			if merged != nil {
				b.datasets = append(b.datasets, *merged)
			}
		}
		if len(b.datasets) > 0 {
			compacted = append(compacted, b)
		}
	}
	return compacted
}

type labelTestSuite struct {
	t      *testing.T
	r      *rand.Rand
	db     *bbolt.DB
	config Config
	idx    *Index
	gen    *labelTestGenerator
	l0     map[uint32][]labelTestBlock
	l1     []labelTestBlock
}

func newLabelTestSuite(t *testing.T, config Config) *labelTestSuite {
	seed := time.Now().UnixNano()
	t.Logf("seed: %d", seed)
	r := rand.New(rand.NewSource(seed))
	s := &labelTestSuite{
		t:      t,
		r:      r,
		db:     test.BoltDB(t),
		config: config,
		gen:    &labelTestGenerator{r: r, start: test.Time("2024-09-23T00:00:00.000Z")},
		l0:     make(map[uint32][]labelTestBlock),
	}
	s.gen.minTime = s.gen.start.UnixMilli()
	s.gen.maxTime = s.gen.start.UnixMilli()
	s.idx = NewIndex(util.Logger, NewStore(), config, nil)
	require.NoError(t, s.db.Update(s.idx.Init))
	return s
}

func (s *labelTestSuite) insertL0(n int) {
	for range n {
		at := s.gen.start.Add(time.Duration(s.r.Intn(int(20*time.Hour/time.Second))) * time.Second)
		shard := uint32(s.r.Intn(3))
		b := s.gen.l0Block(at, shard)
		require.NoError(s.t, s.db.Update(func(tx *bbolt.Tx) error {
			return s.idx.InsertBlock(tx, b.meta())
		}))
		s.l0[shard] = append(s.l0[shard], b)
	}
}

func (s *labelTestSuite) compactL0() {
	for shard, blocks := range s.l0 {
		slices.SortFunc(blocks, func(a, b labelTestBlock) int { return a.id.Compare(b.id) })
		byPartition := make(map[time.Time][]labelTestBlock)
		for _, b := range blocks {
			k := s.idx.partitionKeyForBlock(b.id.String()).Timestamp
			byPartition[k] = append(byPartition[k], b)
		}
		var kept []labelTestBlock
		for _, sources := range byPartition {
			if s.r.Intn(2) == 0 {
				kept = append(kept, sources...)
				continue
			}
			compacted := compactLabelTestBlocks(sources)
			replace := &metastorev1.CompactedBlocks{
				SourceBlocks: &metastorev1.BlockList{Shard: shard},
			}
			for _, b := range sources {
				replace.SourceBlocks.Blocks = append(replace.SourceBlocks.Blocks, b.id.String())
			}
			for _, b := range compacted {
				replace.NewBlocks = append(replace.NewBlocks, b.meta())
			}
			require.NoError(s.t, s.db.Update(func(tx *bbolt.Tx) error {
				return s.idx.ReplaceBlocks(tx, replace)
			}))
			s.l1 = append(s.l1, compacted...)
		}
		s.l0[shard] = kept
	}
}

func (s *labelTestSuite) deleteL1(n int) {
	for range min(n, len(s.l1)) {
		i := s.r.Intn(len(s.l1))
		b := s.l1[i]
		s.l1 = slices.Delete(s.l1, i, i+1)
		require.NoError(s.t, s.db.Update(func(tx *bbolt.Tx) error {
			return s.idx.ReplaceBlocks(tx, &metastorev1.CompactedBlocks{
				SourceBlocks: &metastorev1.BlockList{
					Tenant: b.tenant,
					Shard:  b.shard,
					Blocks: []string{b.id.String()},
				},
			})
		}))
	}
}

func (s *labelTestSuite) deleteL0() {
	for shard, blocks := range s.l0 {
		list := &metastorev1.BlockList{Shard: shard}
		for _, b := range blocks {
			list.Blocks = append(list.Blocks, b.id.String())
		}
		require.NoError(s.t, s.db.Update(func(tx *bbolt.Tx) error {
			return s.idx.ReplaceBlocks(tx, &metastorev1.CompactedBlocks{SourceBlocks: list})
		}))
	}
	clear(s.l0)
}

func (s *labelTestSuite) restart() {
	s.idx = NewIndex(util.Logger, NewStore(), s.config, nil)
	require.NoError(s.t, s.db.View(s.idx.Restore))
}

func (s *labelTestSuite) randomQuery() (MetadataQuery, bool) {
	var tenants []string
	for len(tenants) == 0 {
		for _, t := range labelTestTenants {
			if s.r.Intn(2) == 0 {
				tenants = append(tenants, t)
			}
		}
	}
	q := MetadataQuery{
		Expr:   labelTestExprs[s.r.Intn(len(labelTestExprs))],
		Tenant: tenants,
		Labels: labelTestLabels[s.r.Intn(len(labelTestLabels))],
	}
	if s.r.Intn(3) == 0 {
		q.StartTime = time.UnixMilli(s.gen.minTime).Add(-time.Hour)
		q.EndTime = time.UnixMilli(s.gen.maxTime).Add(time.Hour)
		return q, true
	}
	durations := []time.Duration{time.Minute, 15 * time.Minute, 2 * time.Hour, 6 * time.Hour}
	q.StartTime = time.UnixMilli(s.gen.minTime + s.r.Int63n(s.gen.maxTime-s.gen.minTime))
	q.EndTime = q.StartTime.Add(durations[s.r.Intn(len(durations))])
	return q, false
}

func (s *labelTestSuite) check(name string, expectBuilds bool) {
	s.t.Run(name, func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
			var built, scanned, indexed int
			for range 200 {
				q, full := s.randomQuery()
				expected, _, err := s.idx.queryMetadataLabels(tx, ctx, q, false)
				require.NoError(t, err)
				actual, stats, err := s.idx.queryMetadataLabels(tx, ctx, q, true)
				require.NoError(t, err)
				built += stats.built
				scanned += stats.scanned
				indexed += stats.indexed
				missing, extra := diffLabelSets(expected, actual)
				require.Zerof(t, missing, "query %+v: expected %v, got %v", q, labelStrings(expected), labelStrings(actual))
				if full {
					require.Zerof(t, extra, "query %+v: expected %v, got %v", q, labelStrings(expected), labelStrings(actual))
				}
			}
			assert.Zero(t, scanned)
			if !expectBuilds {
				assert.Zero(t, built)
			}
			assert.NotZero(t, indexed)
			return nil
		}))
	})
}

func labelStrings(ls []*typesv1.Labels) []string {
	s := make([]string, len(ls))
	for i, l := range ls {
		s[i] = model.LabelPairsString(l.Labels)
	}
	return s
}

func TestIndex_ShardLabelIndex_ConsistentWithScan(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)

	s.insertL0(60)
	s.check("cold", true)
	s.check("warm", false)

	s.insertL0(30)
	s.check("inserted", false)

	s.compactL0()
	s.check("compacted", false)

	s.deleteL1(5)
	s.check("deleted", false)

	s.restart()
	s.check("restarted", true)
	s.check("restarted warm", false)

	s.insertL0(20)
	s.compactL0()
	s.deleteL0()
	s.check("written after restart", false)
}

func TestIndex_ShardLabelIndex_Eviction(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	config.ShardCacheSize = 2
	s := newLabelTestSuite(t, config)
	s.insertL0(60)
	s.compactL0()
	s.deleteL1(5)
	ctx := context.Background()
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		for range 200 {
			q, full := s.randomQuery()
			expected, _, err := s.idx.queryMetadataLabels(tx, ctx, q, false)
			require.NoError(t, err)
			actual, _, err := s.idx.queryMetadataLabels(tx, ctx, q, true)
			require.NoError(t, err)
			missing, extra := diffLabelSets(expected, actual)
			require.Zero(t, missing)
			if full {
				require.Zero(t, extra)
			}
		}
		return nil
	}))
}

func TestIndex_ShardLabelIndex_DeletedBlocks(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)
	s.insertL0(20)
	s.compactL0()
	s.check("before delete", true)

	s.deleteL1(len(s.l1))
	s.deleteL0()
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		labels, err := s.idx.QueryMetadataLabels(tx, context.Background(), MetadataQuery{
			Expr:      "{}",
			StartTime: time.UnixMilli(s.gen.minTime).Add(-time.Hour),
			EndTime:   time.UnixMilli(s.gen.maxTime).Add(time.Hour),
			Tenant:    labelTestTenants,
			Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
		})
		require.NoError(t, err)
		assert.Empty(t, labels)
		return nil
	}))
}

func TestIndex_ShardLabelIndex_CarriedOverOnWrite(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)
	at := s.gen.start.Add(time.Hour)
	first := s.gen.l0Block(at, 0)
	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.InsertBlock(tx, first.meta())
	}))
	s.restart()

	query := MetadataQuery{
		Expr:      "{}",
		StartTime: at.Add(-time.Hour),
		EndTime:   at.Add(time.Hour),
		Tenant:    labelTestTenants,
		Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
	}
	queryStats := func() labelQueryStats {
		var stats labelQueryStats
		require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
			var err error
			_, stats, err = s.idx.queryMetadataLabels(tx, context.Background(), query, true)
			return err
		}))
		stats.buildDuration = 0
		return stats
	}
	assert.Equal(t, labelQueryStats{built: 1}, queryStats())
	assert.Equal(t, labelQueryStats{indexed: 1}, queryStats())

	second := s.gen.l0Block(at.Add(time.Minute), 0)
	second.datasets = append(second.datasets, labelTestDataset{
		tenant:       "tenant-a",
		service:      "svc-new",
		profileTypes: []string{"cpu"},
		minTime:      at.UnixMilli(),
		maxTime:      at.UnixMilli() + 1000,
	})
	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.InsertBlock(tx, second.meta())
	}))
	assert.Equal(t, labelQueryStats{indexed: 1}, queryStats())
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		labels, err := s.idx.QueryMetadataLabels(tx, context.Background(), MetadataQuery{
			Expr:      `{service_name="svc-new"}`,
			StartTime: query.StartTime,
			EndTime:   query.EndTime,
			Tenant:    []string{"tenant-a"},
			Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{`{service_name="svc-new", __profile_type__="cpu"}`}, labelStrings(labels))
		return nil
	}))
}

func TestIndex_ShardLabelIndex_StaleReadTransaction(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)
	at := s.gen.start.Add(time.Hour)
	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.InsertBlock(tx, s.gen.l0Block(at, 0).meta())
	}))
	query := MetadataQuery{
		Expr:      "{}",
		StartTime: at.Add(-time.Hour),
		EndTime:   at.Add(time.Hour),
		Tenant:    labelTestTenants,
		Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
	}

	s.restart()
	stale, err := s.db.Begin(false)
	require.NoError(t, err)
	defer func() { require.NoError(t, stale.Rollback()) }()
	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.InsertBlock(tx, s.gen.l0Block(at.Add(time.Minute), 0).meta())
	}))

	expected, _, err := s.idx.queryMetadataLabels(stale, context.Background(), query, false)
	require.NoError(t, err)
	actual, stats, err := s.idx.queryMetadataLabels(stale, context.Background(), query, true)
	require.NoError(t, err)
	assert.Equal(t, labelQueryStats{scanned: 1}, stats)
	assert.Equal(t, labelStrings(expected), labelStrings(actual))
}

func TestIndex_ShardLabelIndex_Verify(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndexVerify = true
	reg := prometheus.NewRegistry()
	db := test.BoltDB(t)
	idx := NewIndex(util.Logger, NewStore(), config, reg)
	require.NoError(t, db.Update(idx.Init))
	gen := &labelTestGenerator{r: rand.New(rand.NewSource(1)), start: test.Time("2024-09-23T00:00:00.000Z")}
	gen.minTime, gen.maxTime = gen.start.UnixMilli(), gen.start.UnixMilli()
	for i := range 10 {
		require.NoError(t, db.Update(func(tx *bbolt.Tx) error {
			return idx.InsertBlock(tx, gen.l0Block(gen.start.Add(time.Duration(i)*time.Minute), 0).meta())
		}))
	}
	query := MetadataQuery{
		Expr:      "{}",
		StartTime: time.UnixMilli(gen.minTime),
		EndTime:   time.UnixMilli(gen.maxTime),
		Tenant:    labelTestTenants,
		Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
	}
	require.NoError(t, db.View(func(tx *bbolt.Tx) error {
		for range 2 {
			labels, err := idx.QueryMetadataLabels(tx, context.Background(), query)
			require.NoError(t, err)
			assert.NotEmpty(t, labels)
		}
		return nil
	}))
	assert.Equal(t, 2.0, testutil.ToFloat64(idx.metrics.labelIndexVerify.WithLabelValues("match")))
	assert.Equal(t, 0.0, testutil.ToFloat64(idx.metrics.labelIndexShards.WithLabelValues("built")))
	assert.Equal(t, 2.0, testutil.ToFloat64(idx.metrics.labelIndexShards.WithLabelValues("indexed")))
	assert.Equal(t, 2, testutil.CollectAndCount(idx.metrics.labelQueryDuration))
}

func BenchmarkQueryMetadataLabels_ShardLabelIndex(b *testing.B) {
	for _, useIndex := range []bool{false, true} {
		b.Run(fmt.Sprintf("index=%v", useIndex), func(b *testing.B) {
			db := test.BoltDB(b)
			config := DefaultConfig
			idx := NewIndex(util.Logger, NewStore(), config, nil)
			requireNoError(b, db.Update(idx.Init))
			gen := &labelTestGenerator{r: rand.New(rand.NewSource(1)), start: test.Time("2024-09-23T00:00:00.000Z")}
			gen.minTime, gen.maxTime = gen.start.UnixMilli(), gen.start.UnixMilli()
			requireNoError(b, db.Update(func(tx *bbolt.Tx) error {
				for i := range 1000 {
					if err := idx.InsertBlock(tx, gen.l0Block(gen.start.Add(time.Duration(i)*10*time.Second), 0).meta()); err != nil {
						return err
					}
				}
				return nil
			}))
			query := MetadataQuery{
				Expr:      "{}",
				StartTime: gen.start.Add(time.Hour),
				EndTime:   gen.start.Add(2 * time.Hour),
				Tenant:    []string{"tenant-a"},
				Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				requireNoError(b, db.View(func(tx *bbolt.Tx) error {
					_, _, err := idx.queryMetadataLabels(tx, context.Background(), query, useIndex)
					return err
				}))
			}
		})
	}
}

func TestIndex_ShardLabelIndex_Metrics(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)
	at := s.gen.start.Add(time.Hour)
	var ids []string
	for i := range 5 {
		b := s.gen.l0Block(at.Add(time.Duration(i)*time.Minute), 0)
		ids = append(ids, b.id.String())
		require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
			return s.idx.InsertBlock(tx, b.meta())
		}))
	}

	reg := prometheus.NewRegistry()
	s.idx = NewIndex(util.Logger, NewStore(), config, reg)
	query := MetadataQuery{
		Expr:      "{}",
		StartTime: at.Add(-time.Hour),
		EndTime:   at.Add(time.Hour),
		Tenant:    labelTestTenants,
		Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
	}
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		_, err := s.idx.QueryMetadataLabels(tx, context.Background(), query)
		return err
	}))

	gauge := func(name, state string) float64 {
		families, err := reg.Gather()
		require.NoError(t, err)
		for _, f := range families {
			if f.GetName() != name {
				continue
			}
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "state" && l.GetValue() == state {
						return m.GetGauge().GetValue()
					}
				}
			}
		}
		t.Fatalf("metric %s{state=%q} not found", name, state)
		return 0
	}
	families, err := reg.Gather()
	require.NoError(t, err)
	builds := -1
	for _, f := range families {
		if f.GetName() == "index_shard_label_index_build_duration_seconds" {
			builds = int(f.GetMetric()[0].GetHistogram().GetSampleCount())
		}
	}
	assert.Equal(t, 1, builds)
	present := gauge("index_shard_label_index_label_sets", "present")
	assert.NotZero(t, present)
	assert.Zero(t, gauge("index_shard_label_index_label_sets", "absent"))
	assert.Equal(t, 1.0, gauge("index_shard_label_index_cached_shards", "ready"))
	assert.Zero(t, gauge("index_shard_label_index_cached_shards", "building"))

	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.ReplaceBlocks(tx, &metastorev1.CompactedBlocks{
			SourceBlocks: &metastorev1.BlockList{Shard: 0, Blocks: ids},
		})
	}))
	assert.Zero(t, gauge("index_shard_label_index_label_sets", "present"))
	assert.Equal(t, present, gauge("index_shard_label_index_label_sets", "absent"))
}

func TestIndex_ShardLabelIndex_BuildDoesNotCacheBlocks(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)
	at := s.gen.start.Add(time.Hour)
	for i := range 10 {
		b := s.gen.l0Block(at.Add(time.Duration(i)*time.Minute), 0)
		require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
			return s.idx.InsertBlock(tx, b.meta())
		}))
	}
	s.restart()

	query := MetadataQuery{
		Expr:      "{}",
		StartTime: time.UnixMilli(s.gen.maxTime).Add(time.Hour),
		EndTime:   time.UnixMilli(s.gen.maxTime).Add(2 * time.Hour),
		Tenant:    labelTestTenants,
		Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
	}
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		_, stats, err := s.idx.queryMetadataLabels(tx, context.Background(), query, true)
		assert.Equal(t, 1, stats.built)
		return err
	}))
	assert.Zero(t, s.idx.blocks.read.Len())
	assert.Zero(t, s.idx.blocks.write.Len())

	query.StartTime = time.UnixMilli(s.gen.minTime)
	query.EndTime = time.UnixMilli(s.gen.maxTime)
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		labels, stats, err := s.idx.queryMetadataLabels(tx, context.Background(), query, true)
		assert.Equal(t, 1, stats.indexed)
		assert.NotEmpty(t, labels)
		return err
	}))

	s.restart()
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		expected, _, err := s.idx.queryMetadataLabels(tx, context.Background(), query, false)
		require.NoError(t, err)
		s.restart()
		actual, stats, err := s.idx.queryMetadataLabels(tx, context.Background(), query, true)
		assert.Equal(t, 1, stats.built)
		assert.Equal(t, labelStrings(expected), labelStrings(actual))
		return err
	}))
	assert.Zero(t, s.idx.blocks.read.Len())
	assert.Zero(t, s.idx.blocks.write.Len())
}

func TestIndex_ShardLabelIndex_SnapshotSkipsNewStrings(t *testing.T) {
	config := DefaultConfig
	config.ShardLabelIndex = true
	s := newLabelTestSuite(t, config)
	at := s.gen.start.Add(time.Hour)
	first := s.gen.l0Block(at, 0)
	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.InsertBlock(tx, first.meta())
	}))

	p := s.idx.partitionKeyForBlock(first.id.String())
	var snapshot *indexstore.Shard
	require.NoError(t, s.db.View(func(tx *bbolt.Tx) error {
		version, err := s.idx.store.LoadShardVersion(tx, p, "", 0)
		require.NoError(t, err)
		snapshot, err = s.idx.shards.getForReadAtVersion(tx, p, "", 0, version)
		return err
	}))

	second := labelTestBlock{
		id:    ulid.MustNew(ulid.Timestamp(at.Add(time.Minute)), s.r),
		shard: 0,
		datasets: []labelTestDataset{{
			tenant:       first.datasets[0].tenant,
			service:      "svc-new",
			profileTypes: []string{"profile-type-new"},
			minTime:      at.UnixMilli(),
			maxTime:      at.UnixMilli() + 1000,
		}},
	}
	require.NoError(t, s.db.Update(func(tx *bbolt.Tx) error {
		return s.idx.InsertBlock(tx, second.meta())
	}))

	q, err := newMetadataQuery(s.idx, MetadataQuery{
		Expr:      "{}",
		StartTime: at.Add(-time.Hour),
		EndTime:   at.Add(time.Hour),
		Tenant:    labelTestTenants,
		Labels:    []string{model.LabelNameServiceName, model.LabelNameProfileType},
	})
	require.NoError(t, err)
	lq := &metadataLabelQuerier{query: q, labels: metadata.NewLabelsCollector(q.labels...)}
	matcher := metadata.NewLabelMatcher(snapshot.StringTable.Strings, q.matchers, q.labels...)
	tenants, ready := snapshot.Labels.Tenants()
	require.True(t, ready)
	lq.matchLabelSets(snapshot, matcher, tenants)
	lq.labels.CollectMatches(matcher)
	for ls := range lq.labels.Unique() {
		assert.NotContains(t, model.LabelPairsString(ls.Labels), "svc-new")
	}
}
