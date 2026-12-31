package queryfrontend

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/dustin/go-humanize"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/tracing"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/grafana/pyroscope/api/gen/proto/go/querier/v1/querierv1connect"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/anomalyapi"
	"github.com/grafana/pyroscope/v2/pkg/block"
	"github.com/grafana/pyroscope/v2/pkg/block/metadata"
	"github.com/grafana/pyroscope/v2/pkg/featureflags"
	"github.com/grafana/pyroscope/v2/pkg/frontend"
	"github.com/grafana/pyroscope/v2/pkg/frontend/async"
	"github.com/grafana/pyroscope/v2/pkg/frontend/readpath/queryfrontend/diagnostics"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/querybackend/queryplan"
	"github.com/grafana/pyroscope/v2/pkg/util/spanlogger"
	validationutil "github.com/grafana/pyroscope/v2/pkg/util/validation"
)

var _ querierv1connect.QuerierServiceClient = (*QueryFrontend)(nil)

type QueryBackend interface {
	Invoke(ctx context.Context, req *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error)
}

// DiagnosticsStore provides the ability to store query diagnostics.
type DiagnosticsStore interface {
	// Add stores diagnostics in memory for later flushing.
	Add(id string, diag *queryv1.Diagnostics)
}

type QueryFrontend struct {
	logger log.Logger
	limits frontend.Limits

	metadataQueryClient metastorev1.MetadataQueryServiceClient
	tenantServiceClient metastorev1.TenantServiceClient
	querybackend        QueryBackend
	queryBackendTimeout time.Duration
	diagnosticsStore    DiagnosticsStore
	now                 func() time.Time
	queryPlanType       string

	// anomalyAPI is nil when unconfigured.
	anomalyAPI *anomalyapi.Client

	metrics *queryFrontendMetrics
}

type queryFrontendMetrics struct {
	fetchedBytesTotal             *prometheus.CounterVec
	backendDurationSecondsTotal   *prometheus.CounterVec
	estimationAccuracyRatio       prometheus.Histogram
	backendInflightBlocks         prometheus.Gauge
	backendInflightEstimatedBytes prometheus.Gauge
}

func newQueryFrontendMetrics(reg prometheus.Registerer) *queryFrontendMetrics {
	m := &queryFrontendMetrics{
		backendInflightBlocks: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "pyroscope",
			Subsystem: "query_frontend",
			Name:      "backend_inflight_blocks",
			Help:      "Number of blocks in frontend queries awaiting a query-backend response.",
		}),
		backendInflightEstimatedBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "pyroscope",
			Subsystem: "query_frontend",
			Name:      "backend_inflight_estimated_bytes",
			Help:      "Estimated dataset bytes in queries awaiting a query-backend response.",
		}),
		fetchedBytesTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "pyroscope",
				Subsystem: "query_frontend",
				Name:      "fetched_bytes_total",
				Help:      "Total bytes fetched per tenant per source (object_storage, metastore).",
			},
			[]string{"tenant", "kind"},
		),
		backendDurationSecondsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "pyroscope",
				Subsystem: "query_frontend",
				Name:      "backend_duration_seconds_total",
				Help:      "Total critical-path query-backend latency in seconds for successful queries, broken down by phase (processing, backoff, unaccounted).",
			},
			[]string{"phase"},
		),
		// estimationAccuracyRatio records the ratio of the pre-execution
		// metadata size estimate (weight.Total()) to the actual object-storage
		// bytes fetched per query.  A value of 1.0 means the estimate matched
		// exactly; values below 1.0 mean the query fetched less than estimated
		// (the common case, since the weight is an upper-bound derived from
		// section offsets).  Format1 index-lookup blocks have unknown
		// profile/symbol sizes pre-execution, so queries that hit those blocks
		// will tend to produce ratios below 1.0.
		// Both classic explicit buckets and native-histogram parameters are set
		// so that scrapers that support native histograms get higher resolution
		// automatically.
		estimationAccuracyRatio: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace:                       "pyroscope",
			Subsystem:                       "query_frontend",
			Name:                            "estimation_accuracy_ratio",
			Help:                            "Ratio of the pre-execution metadata size estimate to actual object-storage bytes fetched per query (estimate / actual). 1.0 = perfect estimate; <1.0 = under-estimated; >1.0 = over-estimated.",
			Buckets:                         []float64{0.1, 0.25, 0.5, 0.75, 0.9, 1.0, 1.1, 1.25, 1.5, 2, 5, 10},
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}),
	}
	if reg != nil {
		reg.MustRegister(
			m.fetchedBytesTotal,
			m.backendDurationSecondsTotal,
			m.estimationAccuracyRatio,
			m.backendInflightBlocks,
			m.backendInflightEstimatedBytes,
		)
	}
	return m
}

func NewQueryFrontend(
	logger log.Logger,
	limits frontend.Limits,
	cfg frontend.Config,
	queryBackendTimeout time.Duration,
	metadataQueryClient metastorev1.MetadataQueryServiceClient,
	tenantServiceClient metastorev1.TenantServiceClient,
	querybackendClient QueryBackend,
	diagnosticsStore DiagnosticsStore,
	reg prometheus.Registerer,
) *QueryFrontend {
	qf := &QueryFrontend{
		logger:              logger,
		limits:              limits,
		metadataQueryClient: metadataQueryClient,
		tenantServiceClient: tenantServiceClient,
		querybackend:        querybackendClient,
		queryBackendTimeout: queryBackendTimeout,
		diagnosticsStore:    diagnosticsStore,
		now:                 time.Now,
		queryPlanType:       cfg.QueryPlannerStrategy,
		anomalyAPI:          anomalyapi.New(cfg.AnomalyAPI, nil),
		metrics:             newQueryFrontendMetrics(reg),
	}
	return qf
}

// shuffleBlocks randomizes the order of blocks to avoid hotspots.
//
// The order is derived from the block IDs alone, so the same set of blocks
// always produces the same query plan, whatever order it arrives in. Results
// are truncated at every node of the plan, so the way blocks are grouped into
// nodes affects the response: a plan that changed between calls would make a
// repeated query return different results.
func shuffleBlocks(blocks []*metastorev1.BlockMeta) {
	slices.SortFunc(blocks, func(a, b *metastorev1.BlockMeta) int {
		return strings.Compare(a.Id, b.Id)
	})
	h := xxhash.New()
	for _, b := range blocks {
		_, _ = h.WriteString(b.Id)
	}
	r := rand.New(rand.NewPCG(h.Sum64(), uint64(len(blocks))))
	r.Shuffle(len(blocks), func(i, j int) {
		blocks[i], blocks[j] = blocks[j], blocks[i]
	})
}

type measuredQueryBackend struct {
	upstream       QueryBackend
	metrics        *queryFrontendMetrics
	blocks         float64
	estimatedBytes float64
}

func (b measuredQueryBackend) Invoke(ctx context.Context, req *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
	b.metrics.backendInflightBlocks.Add(b.blocks)
	b.metrics.backendInflightEstimatedBytes.Add(b.estimatedBytes)
	defer b.metrics.backendInflightBlocks.Sub(b.blocks)
	defer b.metrics.backendInflightEstimatedBytes.Sub(b.estimatedBytes)
	return b.upstream.Invoke(ctx, req)
}

func (q *QueryFrontend) Query(
	ctx context.Context,
	req *queryv1.QueryRequest,
) (*queryv1.QueryResponse, error) {
	span, ctx := tracing.StartSpanFromContext(ctx, "QueryFrontend.Query")
	defer span.Finish()
	span.SetTag("start_time", req.StartTime)
	span.SetTag("end_time", req.EndTime)
	span.SetTag("label_selector", req.LabelSelector)
	diagCtx := diagnostics.From(ctx)
	collectDiagnostics := diagCtx != nil && diagCtx.Collect && q.diagnosticsStore != nil
	if collectDiagnostics {
		span.SetTag("diagnostics_id", diagCtx.ID)
	}

	// This method is supposed to be the entry point of the read path
	// in the future versions. Therefore, validation, overrides, and
	// rest of the request handling should be moved here.
	tenants, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	span.SetTag("tenant_ids", tenants)

	blocks, err := q.QueryMetadata(ctx, req)
	if err != nil {
		return nil, err
	}
	// Count all metadata received, including segments skipped before planning.
	var metastoreBytes uint64
	for _, b := range blocks {
		metastoreBytes += uint64(b.SizeVT())
	}

	if caps, ok := featureflags.GetClientCapabilities(ctx); ok && caps.CompactedOnly {
		// Level zero objects are uncompacted, multi-tenant segments.
		blocks = slices.DeleteFunc(blocks, func(b *metastorev1.BlockMeta) bool {
			return b.CompactionLevel == 0
		})
	}
	span.SetTag("block_count", len(blocks))
	if len(blocks) == 0 {
		if metastoreBytes > 0 {
			q.recordMetastoreBytes(ctx, tenant.JoinTenantIDs(tenants), metastoreBytes)
		}
		return new(queryv1.QueryResponse), nil
	}

	var weight block.DatasetWeight
	var datasetsCount int
	blocksByLevel := make(map[uint32]int)
	for _, b := range blocks {
		datasetsCount += len(b.Datasets)
		blocksByLevel[b.CompactionLevel]++
		for _, ds := range b.Datasets {
			weight.Add(block.WeightOf(ds))
		}
	}
	span.SetTag("total_block_bytes", weight.Total())
	span.SetTag("profiles_bytes", weight.ProfilesBytes)
	span.SetTag("tsdb_bytes", weight.TSDBBytes)
	span.SetTag("symbols_bytes", weight.SymbolsBytes)
	span.SetTag("datasets_count", datasetsCount)
	span.SetTag("index_lookup_blocks", weight.IndexLookupCount)
	startTime := time.UnixMilli(req.StartTime)
	endTime := time.UnixMilli(req.EndTime)
	queryWindow := endTime.Sub(startTime).Round(time.Second)
	traceID, _ := tracing.ExtractTraceID(ctx)
	logArgs := []any{
		"msg", "query weight",
		"trace_id", traceID,
		"tenant", strings.Join(tenants, ","),
		"blocks", len(blocks),
		"total_block_bytes", humanize.Bytes(weight.Total()),
		"profiles_bytes", humanize.Bytes(weight.ProfilesBytes),
		"tsdb_bytes", humanize.Bytes(weight.TSDBBytes),
		"symbols_bytes", humanize.Bytes(weight.SymbolsBytes),
		"datasets", datasetsCount,
		"index_lookup_blocks", weight.IndexLookupCount,
		"start_time", startTime.UTC().Format(time.RFC3339),
		"end_time", endTime.UTC().Format(time.RFC3339),
		"query_window", queryWindow,
		"label_selector", req.LabelSelector,
	}
	for lvl, count := range blocksByLevel {
		logArgs = append(logArgs, fmt.Sprintf("blocks_level_%d", lvl), count)
	}
	level.Info(q.logger).Log(logArgs...)

	shuffleBlocks(blocks)

	var p *queryv1.QueryPlan
	switch q.queryPlanType {
	case "balanced":
		p = queryplan.BuildBalanced(blocks, 4, 20)
	default: // Always fallback to the classic planner
		p = queryplan.Build(blocks, 4, 20)
	}

	// Measure only the underlying query backend call
	backend := measuredQueryBackend{
		upstream:       q.querybackend,
		metrics:        q.metrics,
		blocks:         float64(len(blocks)),
		estimatedBytes: float64(weight.Total()),
	}

	timeout := q.queryBackendTimeout
	if asyncTimeout := async.QueryTimeout(ctx); asyncTimeout > 0 {
		timeout = asyncTimeout
	}
	// Preserve legacy behavior: negative timeouts disable the deadline.
	if timeout >= 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	resp, err := backend.Invoke(ctx, &queryv1.InvokeRequest{
		Tenant:        tenants,
		StartTime:     req.StartTime,
		EndTime:       req.EndTime,
		LabelSelector: req.LabelSelector,
		Options: &queryv1.InvokeOptions{
			SanitizeOnMerge:    q.limits.QuerySanitizeOnMerge(tenants[0]),
			CollectDiagnostics: collectDiagnostics,
			Finalize:           true,
		},
		QueryPlan: p,
		Query:     req.Query,
	})
	if err != nil {
		return nil, err
	}

	// Emit per-tenant bytes metrics. Object storage bytes come from the
	// query-backend response; metastore bytes were measured above.
	// Use dskit's JoinTenantIDs so the label matches the standard |-separated
	// org ID format used elsewhere in the Grafana stack.
	tenantLabel := tenant.JoinTenantIDs(tenants)
	execStats := resp.GetDiagnostics().GetExecutionNode().GetStats()
	objectBytes := execStats.GetBytesFetched()
	processingDuration := time.Duration(execStats.GetProcessingDurationNs())
	backoffDuration := time.Duration(execStats.GetBackoffDurationNs())
	unaccountedDuration := time.Duration(execStats.GetUnaccountedDurationNs())
	q.metrics.fetchedBytesTotal.WithLabelValues(tenantLabel, "object_storage").Add(float64(objectBytes))
	q.recordMetastoreBytes(ctx, tenantLabel, metastoreBytes)
	q.metrics.backendDurationSecondsTotal.WithLabelValues("processing").Add(processingDuration.Seconds())
	q.metrics.backendDurationSecondsTotal.WithLabelValues("backoff").Add(backoffDuration.Seconds())
	q.metrics.backendDurationSecondsTotal.WithLabelValues("unaccounted").Add(unaccountedDuration.Seconds())
	// Record estimation accuracy: ratio of pre-execution weight to actual bytes
	// fetched. Only observed when the backend fetched bytes to avoid division
	// by zero (e.g. empty result sets).
	if objectBytes > 0 {
		q.metrics.estimationAccuracyRatio.Observe(float64(weight.Total()) / float64(objectBytes))
	}
	if qs := spanlogger.QueryStatsFromContext(ctx); qs != nil {
		qs.Mu.Lock()
		qs.ObjectStorageBytes += objectBytes
		qs.EstimatedBytes += weight.Total()
		qs.ProcessingDuration += processingDuration
		qs.BackoffDuration += backoffDuration
		qs.UnaccountedDuration += unaccountedDuration
		qs.Mu.Unlock()
	}

	if resp.Diagnostics == nil {
		resp.Diagnostics = new(queryv1.Diagnostics)
	}

	resp.Diagnostics.QueryPlan = p

	if collectDiagnostics {
		q.diagnosticsStore.Add(diagCtx.ID, resp.Diagnostics)
	}

	return &queryv1.QueryResponse{Reports: resp.Reports}, nil
}

func (q *QueryFrontend) recordMetastoreBytes(ctx context.Context, tenantLabel string, size uint64) {
	q.metrics.fetchedBytesTotal.WithLabelValues(tenantLabel, "metastore").Add(float64(size))
	if qs := spanlogger.QueryStatsFromContext(ctx); qs != nil {
		qs.Mu.Lock()
		qs.MetastoreBytes += size
		qs.Mu.Unlock()
	}
}

func (q *QueryFrontend) QueryMetadata(
	ctx context.Context,
	req *queryv1.QueryRequest,
) (blocks []*metastorev1.BlockMeta, err error) {
	span, ctx := tracing.StartSpanFromContext(ctx, "QueryFrontend.QueryMetadata")
	defer func() {
		if err != nil {
			span.LogError(err)
			span.SetError()
		}
		span.Finish()
	}()
	span.SetTag("start_time", req.StartTime)
	span.SetTag("end_time", req.EndTime)
	span.SetTag("label_selector", req.LabelSelector)

	tenants, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	span.SetTag("tenant_ids", tenants)

	matchers, err := model.ParseMetricSelector(req.LabelSelector)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	query := &metastorev1.QueryMetadataRequest{
		TenantId:  tenants,
		StartTime: req.StartTime,
		EndTime:   req.EndTime,
	}

	// Delete all matchers but service_name with strict match. If no matchers
	// left, or all tenants are configured to always use the dataset index,
	// request the dataset index for query backend to lookup block datasets
	// locally.
	matchers = slices.DeleteFunc(matchers, func(m *labels.Matcher) bool {
		return m.Name != model.LabelNameServiceName || m.Type != labels.MatchEqual
	})
	forceLookup := len(matchers) > 0 && validationutil.AllTruePerTenant(tenants, q.limits.ForceDatasetIndexLookup)
	if len(matchers) == 0 || forceLookup {
		// We preserve the __tenant_dataset__= label: this is needed for the
		// query backend to identify that the dataset is the tenant-wide index,
		// and a dataset lookup is needed.
		query.Labels = []string{metadata.LabelNameTenantDataset}
		if forceLookup && validationutil.AllTruePerTenant(tenants, q.limits.DatasetIndexShardPruning) {
			query.ShardSelector = matchersToLabelSelector(matchers)
		}
		matchers = []*labels.Matcher{{
			Name:  metadata.LabelNameTenantDataset,
			Value: metadata.LabelValueDatasetTSDBIndex,
			Type:  labels.MatchEqual,
		}}
	}

	query.Query = matchersToLabelSelector(matchers)
	md, err := q.metadataQueryClient.QueryMetadata(ctx, query)
	if err != nil {
		return nil, err
	}
	span.SetTag("blocks_count", len(md.Blocks))

	return md.Blocks, nil
}
