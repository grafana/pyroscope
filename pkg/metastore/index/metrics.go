package index

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	cacheRequests      *prometheus.CounterVec
	labelQueryDuration *prometheus.HistogramVec
	labelIndexShards   *prometheus.CounterVec
	labelIndexVerify   *prometheus.CounterVec
	labelIndexBuild    prometheus.Histogram
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		cacheRequests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "index_cache_requests_total",
				Help: "Total number of metastore index cache lookups, partitioned by cache and result. " +
					"The block cache has two tiers; result distinguishes which tier served the " +
					"lookup (read_hit / write_hit) or whether both tiers missed.",
			},
			[]string{"cache", "result"},
		),
		labelQueryDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "index_metadata_labels_query_duration_seconds",
				Help:    "Duration of metadata label queries, partitioned by whether the shard label index was used.",
				Buckets: prometheus.ExponentialBuckets(0.0005, 2, 16),
			},
			[]string{"path"},
		),
		labelIndexShards: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "index_shard_label_index_shards_total",
				Help: "Total number of shards visited by label queries using the shard label index, partitioned by " +
					"whether the shard was answered from the index, used to build the index, or scanned.",
			},
			[]string{"result"},
		),
		labelIndexVerify: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "index_shard_label_index_verify_total",
				Help: "Total number of verified label queries, partitioned by whether the shard label index " +
					"returned the same label sets as the scan, missed some, or returned extra ones.",
			},
			[]string{"result"},
		),
		labelIndexBuild: prometheus.NewHistogram(
			prometheus.HistogramOpts{
				Name:    "index_shard_label_index_build_duration_seconds",
				Help:    "Duration of building the label index of a shard from its blocks, as part of a label query.",
				Buckets: prometheus.ExponentialBuckets(0.001, 2, 15),
			},
		),
	}
	if reg != nil {
		reg.MustRegister(
			m.cacheRequests,
			m.labelQueryDuration,
			m.labelIndexShards,
			m.labelIndexVerify,
			m.labelIndexBuild,
		)
	}
	return m
}

func (m *metrics) observeLabelQuery(useIndex bool, stats labelQueryStats, d time.Duration) {
	if m == nil {
		return
	}
	path := "scan"
	if useIndex {
		path = "index"
		m.labelIndexShards.WithLabelValues("indexed").Add(float64(stats.indexed))
		m.labelIndexShards.WithLabelValues("built").Add(float64(stats.built))
		m.labelIndexShards.WithLabelValues("scanned").Add(float64(stats.scanned))
	}
	m.labelQueryDuration.WithLabelValues(path).Observe(d.Seconds())
}

func (m *metrics) observeLabelIndexVerify(missing, extra int) {
	if m == nil {
		return
	}
	switch {
	case missing > 0:
		m.labelIndexVerify.WithLabelValues("missing").Inc()
	case extra > 0:
		m.labelIndexVerify.WithLabelValues("extra").Inc()
	default:
		m.labelIndexVerify.WithLabelValues("match").Inc()
	}
}

func (m *metrics) recordShardReadHit() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("shard_read", "hit").Inc()
}

func (m *metrics) recordShardReadMiss() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("shard_read", "miss").Inc()
}

func (m *metrics) recordShardWriteHit() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("shard_write", "hit").Inc()
}

func (m *metrics) recordShardWriteMiss() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("shard_write", "miss").Inc()
}

func (m *metrics) recordBlockReadHit() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("block", "read_hit").Inc()
}

func (m *metrics) recordBlockWriteHit() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("block", "write_hit").Inc()
}

func (m *metrics) recordBlockMiss() {
	if m == nil {
		return
	}
	m.cacheRequests.WithLabelValues("block", "miss").Inc()
}

func (m *metrics) observeLabelIndexBuild(d time.Duration) {
	if m == nil {
		return
	}
	m.labelIndexBuild.Observe(d.Seconds())
}

type labelIndexCollector struct {
	shards    *shardCache
	labelSets *prometheus.Desc
	indexed   *prometheus.Desc
}

func newLabelIndexCollector(shards *shardCache) *labelIndexCollector {
	return &labelIndexCollector{
		shards: shards,
		labelSets: prometheus.NewDesc(
			"index_shard_label_index_label_sets",
			"Number of label sets held by the label indexes of cached shards, partitioned by whether any "+
				"dataset still carries the set (present) or all of them were deleted (absent).",
			[]string{"state"}, nil,
		),
		indexed: prometheus.NewDesc(
			"index_shard_label_index_cached_shards",
			"Number of cached shards with a label index, partitioned by whether the index is complete.",
			[]string{"state"}, nil,
		),
	}
}

func (c *labelIndexCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.labelSets
	ch <- c.indexed
}

func (c *labelIndexCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.shards.labelStats()
	ch <- prometheus.MustNewConstMetric(c.labelSets, prometheus.GaugeValue, float64(s.present), "present")
	ch <- prometheus.MustNewConstMetric(c.labelSets, prometheus.GaugeValue, float64(s.absent), "absent")
	ch <- prometheus.MustNewConstMetric(c.indexed, prometheus.GaugeValue, float64(s.ready), "ready")
	ch <- prometheus.MustNewConstMetric(c.indexed, prometheus.GaugeValue, float64(s.building), "building")
}
