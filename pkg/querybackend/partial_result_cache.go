package querybackend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/tracing"
	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/querybackend/internal/pushback"
	"github.com/grafana/pyroscope/v2/pkg/util"
)

const (
	partialResultCacheVersion = 1
	partialResultCachePrefix  = "results-cache/partial/v1/"
	// Concurrent writes; each may hold up to MaxSizeBytes of trees.
	partialResultCacheMaxWrites = 4
	partialResultCollectTimeout = 2 * resultCacheWriteTimeout
	maxFunctionTreeDepth        = 128
	partialResultReadPartSize   = 2 << 20
	partialResultReadParts      = 8

	partialResultCorrupt  = "corrupt"
	partialResultTooLarge = "too_large"
)

type PartialResultCacheConfig struct {
	MaxSizeBytes   int           `yaml:"max_size_bytes" category:"experimental"`
	ExecutionDelay time.Duration `yaml:"execution_delay" category:"experimental"`
	PageNodes      int           `yaml:"page_nodes" category:"experimental"`
	RecentEntryTTL time.Duration `yaml:"recent_entry_ttl" category:"experimental"`
}

func (cfg *PartialResultCacheConfig) RegisterFlags(f *flag.FlagSet) {
	f.IntVar(&cfg.MaxSizeBytes, "query-backend.result-cache.partial-results.max-size-bytes", 32<<20, "Maximum uncompressed size of the function stack trees collected for a flame graph query. Larger results are not cached.")
	f.DurationVar(&cfg.ExecutionDelay, "query-backend.result-cache.partial-results.execution-delay", 100*time.Millisecond, "Delay before executing a function projection query while its partial result cache lookup has not found an entry. A miss starts execution immediately.")
	f.IntVar(&cfg.PageNodes, "query-backend.result-cache.partial-results.page-nodes", 16384, "Approximate number of call tree nodes in a page of a partial result cache entry. Function projection queries of the flame graph read only the pages they need.")
	f.DurationVar(&cfg.RecentEntryTTL, "query-backend.result-cache.partial-results.recent-entry-ttl", 5*time.Minute, "How long an entry is used while profiles may still arrive for its time range: if it was written less than the tenant's validation.reject-older-than plus this duration after the range ended. The next flame graph query rewrites it afterwards.")
}

func (cfg *PartialResultCacheConfig) Validate() error {
	if cfg.MaxSizeBytes < 0 {
		return fmt.Errorf("query-backend.result-cache.partial-results.max-size-bytes must not be negative")
	}
	if cfg.ExecutionDelay < 0 {
		return fmt.Errorf("query-backend.result-cache.partial-results.execution-delay must not be negative")
	}
	if cfg.RecentEntryTTL < 0 {
		return fmt.Errorf("query-backend.result-cache.partial-results.recent-entry-ttl must not be negative")
	}
	if cfg.PageNodes <= 0 {
		return fmt.Errorf("query-backend.result-cache.partial-results.page-nodes must be positive")
	}
	return nil
}

type partialResultCache struct {
	*resultCache
	logger  log.Logger
	config  PartialResultCacheConfig
	metrics *partialResultCacheMetrics
	encoder *zstd.Encoder
	decoder *zstd.Decoder

	mu         sync.Mutex
	collecting map[string]struct{}
	background sync.WaitGroup
	stopped    context.Context
	stop       context.CancelFunc

	readPartSize uint64
	now          func() time.Time
}

type partialResultCacheMetrics struct {
	lookups, writes, skips, bytes *prometheus.CounterVec
	collected, pageReads          prometheus.Counter
	entrySize                     prometheus.Histogram
}

func newPartialResultCacheMetrics(reg prometheus.Registerer) *partialResultCacheMetrics {
	m := &partialResultCacheMetrics{
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_lookups_total",
			Help: "Partial result cache lookups for function projection queries.",
		}, []string{"query_type", "outcome"}),
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_writes_total",
			Help: "Partial result cache entry uploads.",
		}, []string{"outcome"}),
		skips: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_write_skips_total",
			Help: "Eligible flame graph queries whose partial result was not cached.",
		}, []string{"reason"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_bytes_total",
			Help: "Compressed partial result cache entry bytes read and written.",
		}, []string{"op"}),
		collected: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_collected_bytes_total",
			Help: "Uncompressed function stack tree bytes collected by read nodes for the partial result cache.",
		}),
		pageReads: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_page_reads_total",
			Help: "Pages of partial result cache entries read by function projection queries.",
		}),
		entrySize: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "pyroscope", Subsystem: "query_backend", Name: "partial_result_cache_entry_size_bytes",
			Help:    "Compressed size of written partial result cache entries, index and data.",
			Buckets: prometheus.ExponentialBuckets(4<<10, 4, 10),
		}),
	}
	if reg != nil {
		reg.MustRegister(m.lookups, m.writes, m.skips, m.bytes, m.collected, m.pageReads, m.entrySize)
	}
	return m
}

func newPartialResultCache(cache *resultCache, logger log.Logger, config PartialResultCacheConfig, reg prometheus.Registerer) *partialResultCache {
	c := &partialResultCache{
		resultCache: cache,
		logger:      logger,
		config:      config,
		metrics:     newPartialResultCacheMetrics(reg),

		collecting:   make(map[string]struct{}),
		readPartSize: partialResultReadPartSize,
		now:          time.Now,
	}
	c.stopped, c.stop = context.WithCancel(context.Background())
	// Both are safe for concurrent EncodeAll and DecodeAll calls.
	c.encoder, _ = zstd.NewWriter(nil)
	c.decoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(uint64(max(config.MaxSizeBytes, 1))))
	return c
}

type partialResultMode int

const (
	partialResultNone partialResultMode = iota
	partialResultWrite
	partialResultRead
)

func (c *partialResultCache) mode(req *queryv1.InvokeRequest) (partialResultMode, string) {
	if c == nil || c.resultCacheBucket == nil || c.resultCacheOverrides == nil ||
		req.GetOptions().GetPartialResultCache() != queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_UNSPECIFIED ||
		req.GetOptions().GetCollectDiagnostics() || len(req.Tenant) != 1 || len(req.Query) != 1 || req.Query[0] == nil {
		return partialResultNone, ""
	}
	mode, queryType := partialResultQueryMode(req.Query[0])
	if mode == partialResultNone || !c.resultCacheOverrides.PartialResultCacheEnabled(req.Tenant[0]) ||
		len(planBlocks(req.GetQueryPlan().GetRoot(), nil)) == 0 {
		return partialResultNone, ""
	}
	if _, err := model.ParseMetricSelector(req.LabelSelector); err != nil {
		return partialResultNone, ""
	}
	return mode, queryType
}

func partialResultQueryMode(q *queryv1.Query) (partialResultMode, string) {
	switch q.QueryType {
	case queryv1.QueryType_QUERY_TREE:
		t := q.Tree
		if t == nil || t.FullSymbols || t.MaxNodes <= 0 || len(t.StackTraceSelector.GetCallSite()) > 0 || t.StackTraceSelector.GetGoPgo() != nil ||
			!validSampleSelectors(t.ProfileIdSelector, t.SpanSelector, t.TraceIdSelector) {
			return partialResultNone, ""
		}
		return partialResultWrite, "tree"
	case queryv1.QueryType_QUERY_FUNCTIONS:
		f := q.Functions
		if f == nil || f.StackTraceSelector.GetGoPgo() != nil || !validSampleSelectors(f.ProfileIdSelector, f.SpanSelector, f.TraceIdSelector) {
			return partialResultNone, ""
		}
		return partialResultRead, "functions"
	case queryv1.QueryType_QUERY_FUNCTION_TREE:
		f := q.FunctionTree
		if f == nil || f.StackTraceSelector.GetGoPgo() != nil || !validSampleSelectors(f.ProfileIdSelector, f.SpanSelector, f.TraceIdSelector) ||
			!supportedFunctionTreeOptions(f.Options, len(f.StackTraceSelector.GetCallSite())) {
			return partialResultNone, ""
		}
		return partialResultRead, "function_tree"
	}
	return partialResultNone, ""
}

// Requests that execution would reject must never be answered from the cache.
func validSampleSelectors(profileIDs, spans, traces []string) bool {
	if len(spans) > 0 && len(traces) > 0 {
		return false
	}
	if _, err := withProfileIDSelector(profileIDs...); err != nil {
		return false
	}
	if _, err := model.NewSpanSelector(spans); err != nil {
		return false
	}
	_, err := model.NewTraceSelector(traces)
	return err == nil
}

func supportedFunctionTreeOptions(o *typesv1.FunctionTreeOptions, callSite int) bool {
	if o == nil || o.GetMaxDepth() < 0 || o.GetMaxDepth() > maxFunctionTreeDepth {
		return false
	}
	switch o.GetDirection() {
	case typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES, typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLERS:
	case typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_BOTH:
		if callSite != 1 {
			return false
		}
	default:
		return false
	}
	switch o.GetSelection() {
	case typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH:
		return o.GetDirection() == typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES
	case typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_FUNCTION_CHAIN:
		return callSite > 0
	}
	return false
}

func planBlocks(n *queryv1.QueryNode, dst []*metastorev1.BlockMeta) []*metastorev1.BlockMeta {
	if n == nil {
		return dst
	}
	dst = append(dst, n.Blocks...)
	for _, c := range n.Children {
		dst = planBlocks(c, dst)
	}
	return dst
}

// partialResultCacheIdentity describes the samples a flame graph or function
// projection query selects. Stack trace selectors are not part of it: the
// cached flame graph has none, and projections apply theirs to the result.
func partialResultCacheIdentity(req *queryv1.InvokeRequest) (*queryv1.PartialResultCacheKey, error) {
	selector, err := canonicalResultCacheSelector(req.LabelSelector)
	if err != nil {
		return nil, err
	}
	var profileIDs, spans, traces []string
	switch q := req.Query[0]; q.QueryType {
	case queryv1.QueryType_QUERY_TREE:
		profileIDs, spans, traces = q.Tree.ProfileIdSelector, q.Tree.SpanSelector, q.Tree.TraceIdSelector
	case queryv1.QueryType_QUERY_FUNCTIONS:
		profileIDs, spans, traces = q.Functions.ProfileIdSelector, q.Functions.SpanSelector, q.Functions.TraceIdSelector
	case queryv1.QueryType_QUERY_FUNCTION_TREE:
		profileIDs, spans, traces = q.FunctionTree.ProfileIdSelector, q.FunctionTree.SpanSelector, q.FunctionTree.TraceIdSelector
	default:
		return nil, fmt.Errorf("unsupported query type %s", q.QueryType)
	}
	return &queryv1.PartialResultCacheKey{
		Version:           partialResultCacheVersion,
		Tenant:            req.Tenant[0],
		StartTime:         req.StartTime,
		EndTime:           req.EndTime,
		LabelSelector:     selector,
		ProfileIdSelector: sortedUnique(profileIDs),
		SpanSelector:      sortedUnique(spans),
		TraceIdSelector:   sortedUnique(traces),
	}, nil
}

func sortedUnique(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	s = slices.Clone(s)
	slices.Sort(s)
	return slices.Compact(s)
}

func partialResultCacheObjectKey(generation uint, identity *queryv1.PartialResultCacheKey) (string, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(identity)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return fmt.Sprintf("%s%s/%04d-%s", partialResultCachePrefix, identity.Tenant, generation, hex.EncodeToString(digest[:])), nil
}

func withPartialResultCacheMode(req *queryv1.InvokeRequest, mode queryv1.PartialResultCacheMode) *queryv1.InvokeRequest {
	options := req.GetOptions().CloneVT()
	if options == nil {
		options = new(queryv1.InvokeOptions)
	}
	options.PartialResultCache = mode
	return &queryv1.InvokeRequest{
		Tenant:        req.Tenant,
		StartTime:     req.StartTime,
		EndTime:       req.EndTime,
		LabelSelector: req.LabelSelector,
		Query:         req.Query,
		QueryPlan:     req.QueryPlan,
		Options:       options,
	}
}

// Cache failures never fail the query.
func (q *QueryBackend) invokePartialResults(ctx context.Context, span *tracing.Span, req *queryv1.InvokeRequest, mode partialResultMode, queryType string) (*queryv1.InvokeResponse, error) {
	c := q.partialResults
	identity, err := partialResultCacheIdentity(req)
	var objectKey string
	if err == nil {
		objectKey, err = partialResultCacheObjectKey(c.resultCacheOverrides.ResultCacheGeneration(req.Tenant[0]), identity)
	}
	if err != nil {
		level.Warn(c.logger).Log("msg", "failed to compute partial result cache key", "err", err)
		return q.execute(ctx, withPartialResultCacheMode(req, queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_SKIP))
	}
	span.SetTag("partial_result_cache.key", objectKey)
	span.SetTag("partial_result_cache.blocks", len(planBlocks(req.QueryPlan.GetRoot(), nil)))
	if mode == partialResultWrite {
		return q.invokeWithPartialResultWrite(ctx, span, req, identity, objectKey)
	}
	resp, outcome, err := c.race(ctx,
		func(ctx context.Context, found func()) (*queryv1.InvokeResponse, string) {
			return c.lookup(ctx, span, objectKey, identity, req.Query[0], found)
		},
		func(ctx context.Context) (*queryv1.InvokeResponse, error) {
			return q.execute(ctx, withPartialResultCacheMode(req, queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_SKIP))
		},
	)
	if outcome != "" {
		c.metrics.lookups.WithLabelValues(queryType, outcome).Inc()
		span.SetTag("partial_result_cache.lookup", outcome)
	}
	if err != nil {
		return nil, err
	}
	if outcome == resultCacheOutcomeHit {
		level.Debug(c.logger).Log("msg", "partial result cache hit", "key", objectKey, "query_type", queryType)
		pushback.SetNoRetry(ctx)
	}
	return resp, nil
}

func (q *QueryBackend) invokeWithPartialResultWrite(ctx context.Context, span *tracing.Span, req *queryv1.InvokeRequest, identity *queryv1.PartialResultCacheKey, objectKey string) (*queryv1.InvokeResponse, error) {
	c := q.partialResults
	resp, err := q.execute(ctx, withPartialResultCacheMode(req, queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_SKIP))
	if err != nil {
		return nil, err
	}
	reason := partialResultTreeSkipReason(resp)
	if reason == "" {
		collect := req.CloneVT()
		reason = c.inBackground(ctx, objectKey, func(ctx context.Context) {
			q.writePartialResult(ctx, collect, identity, objectKey)
		})
	}
	if reason != "" {
		c.metrics.skips.WithLabelValues(reason).Inc()
		span.SetTag("partial_result_cache.write", "skipped")
		span.SetTag("partial_result_cache.skip_reason", reason)
	} else {
		span.SetTag("partial_result_cache.write", "background")
	}
	return resp, nil
}

func (c *partialResultCache) inBackground(ctx context.Context, objectKey string, f func(context.Context)) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch _, ok := c.collecting[objectKey]; {
	case c.stopped.Err() != nil:
		return "stopping"
	case ok:
		return "in_progress"
	case len(c.collecting) >= partialResultCacheMaxWrites:
		return "busy"
	}
	c.collecting[objectKey] = struct{}{}
	c.background.Add(1)
	ctx = grpc.NewContextWithServerTransportStream(context.WithoutCancel(ctx), nil)
	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.collecting, objectKey)
			c.mu.Unlock()
			c.background.Done()
		}()
		ctx, cancel := context.WithTimeout(ctx, partialResultCollectTimeout)
		defer cancel()
		defer context.AfterFunc(c.stopped, cancel)()
		err := util.RecoverPanic(func() error {
			f(ctx)
			return nil
		})()
		if err != nil {
			level.Error(c.logger).Log("msg", "partial result cache write failed", "key", objectKey, "err", err)
		}
	}()
	return ""
}

func (c *partialResultCache) shutdown() {
	c.mu.Lock()
	c.stop()
	c.mu.Unlock()
	c.background.Wait()
}

func (q *QueryBackend) writePartialResult(ctx context.Context, req *queryv1.InvokeRequest, identity *queryv1.PartialResultCacheKey, objectKey string) {
	c := q.partialResults
	span, ctx := tracing.StartSpanFromContext(ctx, "QueryBackend.writePartialResult")
	defer span.Finish()
	span.SetTag("partial_result_cache.key", objectKey)
	reason, written := "exists", false
	if !c.current(ctx, objectKey, identity) {
		resp, err := q.execute(ctx, withPartialResultCacheMode(req, queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_COLLECT))
		if err != nil {
			level.Warn(c.logger).Log("msg", "failed to collect partial result", "key", objectKey, "err", err)
			reason = resultCacheOutcomeError
		} else if reason = partialResultSkipReason(resp.PartialResult); reason == "" {
			written, reason = c.write(ctx, span, identity, objectKey, resp.PartialResult.Trees)
		}
	}
	switch {
	case reason != "":
		c.metrics.skips.WithLabelValues(reason).Inc()
		span.SetTag("partial_result_cache.write", "skipped")
		span.SetTag("partial_result_cache.skip_reason", reason)
	case written:
		span.SetTag("partial_result_cache.write", "written")
	default:
		span.SetTag("partial_result_cache.write", resultCacheOutcomeError)
	}
}

// current reports whether a usable entry is already written. Collecting
// trees is skipped then; a slow or failed check collects them anyway.
func (c *partialResultCache) current(ctx context.Context, objectKey string, identity *queryv1.PartialResultCacheKey) bool {
	ctx, cancel := context.WithTimeout(ctx, c.config.ExecutionDelay)
	defer cancel()
	data, outcome := c.read(ctx, objectKey, 0, -1)
	if outcome != resultCacheOutcomeHit {
		return false
	}
	index := new(queryv1.PartialResultCacheIndex)
	return index.UnmarshalVT(data) == nil && proto.Equal(index.Key, identity) && c.fresh(index)
}

func (c *partialResultCache) fresh(index *queryv1.PartialResultCacheIndex) bool {
	ttl := c.config.RecentEntryTTL
	written := time.UnixMilli(index.WrittenAt)
	late := c.resultCacheOverrides.RejectOlderThan(index.Key.GetTenant())
	if late > 0 && written.Sub(time.UnixMilli(index.Key.GetEndTime())) >= late+ttl {
		return true
	}
	return c.now().Sub(written) < ttl
}

func partialResultSkipReason(partial *queryv1.PartialResult) string {
	switch {
	case partial == nil:
		return "incomplete"
	case partial.Incomplete != "":
		return partial.Incomplete
	case len(partial.Trees) == 0:
		return "empty"
	}
	return ""
}

func partialResultTreeSkipReason(resp *queryv1.InvokeResponse) string {
	for _, r := range resp.Reports {
		if r.GetReportType() != queryv1.ReportType_REPORT_TREE {
			continue
		}
		truncated, err := model.TreeBytesTruncated(r.Tree.GetTree())
		if err != nil {
			return "invalid_tree"
		}
		if truncated {
			return ""
		}
	}
	return "not_truncated"
}

func partialResultDataObjectKey(objectKey, dataObject string) string {
	return objectKey + "." + dataObject
}

func (c *partialResultCache) write(ctx context.Context, span *tracing.Span, identity *queryv1.PartialResultCacheKey, objectKey string, trees []*queryv1.FunctionStackTree) (bool, string) {
	data, index, err := c.encode(identity, trees)
	if errors.Is(err, errPartialResultTooLarge) {
		return false, partialResultTooLarge
	}
	var indexData []byte
	if err == nil {
		indexData, err = index.MarshalVT()
	}
	if err != nil {
		c.metrics.writes.WithLabelValues(resultCacheOutcomeError).Inc()
		level.Warn(c.logger).Log("msg", "failed to encode partial result cache entry", "key", objectKey, "err", err)
		return false, ""
	}
	writeCtx, cancel := context.WithTimeout(ctx, resultCacheWriteTimeout)
	defer cancel()
	err = c.resultCacheBucket.Upload(writeCtx, partialResultDataObjectKey(objectKey, index.DataObject), bytes.NewReader(data))
	if err == nil {
		err = c.resultCacheBucket.Upload(writeCtx, objectKey, bytes.NewReader(indexData))
	}
	span.SetTag("partial_result_cache.nodes", index.Nodes)
	span.SetTag("partial_result_cache.pages", len(index.PagePathHash))
	span.SetTag("partial_result_cache.data_bytes", len(data))
	if err != nil {
		c.metrics.writes.WithLabelValues(resultCacheOutcomeError).Inc()
		level.Warn(c.logger).Log("msg", "failed to write partial result cache entry", "key", objectKey, "err", err)
		return false, ""
	}
	size := len(data) + len(indexData)
	c.metrics.writes.WithLabelValues("success").Inc()
	c.metrics.bytes.WithLabelValues("write").Add(float64(size))
	c.metrics.entrySize.Observe(float64(size))
	level.Debug(c.logger).Log("msg", "partial result cache entry written", "key", objectKey, "size", size, "pages", len(index.PagePathHash))
	return true, ""
}

var errPartialResultTooLarge = errors.New("partial result exceeds the maximum size")

func (c *partialResultCache) encode(identity *queryv1.PartialResultCacheKey, trees []*queryv1.FunctionStackTree) ([]byte, *queryv1.PartialResultCacheIndex, error) {
	if len(trees) == 0 {
		return nil, nil, errors.New("no function stack trees")
	}
	tree := trees[0]
	if len(trees) > 1 {
		merged := model.NewFunctionStackTree()
		for _, t := range trees {
			if err := merged.MergeProto(t); err != nil {
				return nil, nil, err
			}
		}
		tree = merged.Proto()
	}
	if tree.SizeVT() > c.config.MaxSizeBytes {
		return nil, nil, errPartialResultTooLarge
	}
	x, err := model.NewFunctionStackIndex(tree)
	if err != nil {
		return nil, nil, err
	}
	var section []byte
	var g errgroup.Group
	g.Go(func() error {
		raw, err := tree.MarshalVT()
		if err == nil {
			section = c.encoder.EncodeAll(raw, nil)
		}
		return err
	})
	data, index, err := c.encodePages(identity, x)
	if werr := g.Wait(); err == nil {
		err = werr
	}
	if err != nil {
		return nil, nil, err
	}
	index.Nodes = uint64(len(tree.NodeName))
	index.TreeOffset = uint64(len(data))
	index.TreeSize = uint64(len(section))
	return append(data, section...), index, nil
}

func (c *partialResultCache) encodePages(identity *queryv1.PartialResultCacheKey, x *model.FunctionStackIndex) ([]byte, *queryv1.PartialResultCacheIndex, error) {
	pages := x.Pages(c.config.PageNodes)
	index := &queryv1.PartialResultCacheIndex{
		Key:          identity,
		DataObject:   fmt.Sprintf("%016x", rand.Uint64()),
		PagePathHash: pages.PathHash,
		PageOffset:   make([]uint64, 0, len(pages.Pages)+1),
		WrittenAt:    c.now().UnixMilli(),
	}
	var data []byte
	for _, p := range pages.Pages {
		index.PageOffset = append(index.PageOffset, uint64(len(data)))
		raw, err := p.MarshalVT()
		if err != nil {
			return nil, nil, err
		}
		data = c.encoder.EncodeAll(raw, data)
	}
	index.PageOffset = append(index.PageOffset, uint64(len(data)))
	index.FunctionsOffset = uint64(len(data))
	raw, err := x.Functions(nil).MarshalVT()
	if err != nil {
		return nil, nil, err
	}
	data = c.encoder.EncodeAll(raw, data)
	index.FunctionsSize = uint64(len(data)) - index.FunctionsOffset
	return data, index, nil
}

type partialResultDirectory struct {
	data            string
	pages           map[uint64]uint32
	offsets         []uint64
	functionsOffset uint64
	functionsSize   uint64
	treeOffset      uint64
	treeSize        uint64
}

var errPartialResultIndex = errors.New("invalid partial result cache index")

func newPartialResultDirectory(objectKey string, index *queryv1.PartialResultCacheIndex) (*partialResultDirectory, error) {
	n := len(index.PagePathHash)
	if n == 0 || len(index.PageOffset) != n+1 || index.PageOffset[0] != 0 || index.FunctionsOffset != index.PageOffset[n] ||
		index.FunctionsSize == 0 || index.TreeOffset != index.FunctionsOffset+index.FunctionsSize || index.TreeSize == 0 ||
		len(index.DataObject) != 16 {
		return nil, errPartialResultIndex
	}
	if _, err := hex.DecodeString(index.DataObject); err != nil {
		return nil, errPartialResultIndex
	}
	d := &partialResultDirectory{
		data:            partialResultDataObjectKey(objectKey, index.DataObject),
		pages:           make(map[uint64]uint32, n),
		offsets:         index.PageOffset,
		functionsOffset: index.FunctionsOffset,
		functionsSize:   index.FunctionsSize,
		treeOffset:      index.TreeOffset,
		treeSize:        index.TreeSize,
	}
	for i, h := range index.PagePathHash {
		if index.PageOffset[i+1] <= index.PageOffset[i] {
			return nil, errPartialResultIndex
		}
		if _, ok := d.pages[h]; ok {
			return nil, errPartialResultIndex
		}
		d.pages[h] = uint32(i)
	}
	return d, nil
}

func (c *partialResultCache) lookup(ctx context.Context, span *tracing.Span, objectKey string, identity *queryv1.PartialResultCacheKey, query *queryv1.Query, found func()) (*queryv1.InvokeResponse, string) {
	d, outcome := c.directory(ctx, objectKey, identity)
	if outcome != resultCacheOutcomeHit {
		return nil, outcome
	}
	found()
	report, outcome := c.project(ctx, span, objectKey, d, query)
	if outcome != resultCacheOutcomeHit {
		return nil, outcome
	}
	if ctx.Err() != nil {
		return nil, resultCacheOutcomeCanceled
	}
	return &queryv1.InvokeResponse{
		Reports:     []*queryv1.Report{report},
		Diagnostics: &queryv1.Diagnostics{ExecutionNode: &queryv1.ExecutionNode{Stats: &queryv1.ExecutionStats{}}},
	}, resultCacheOutcomeHit
}

func (c *partialResultCache) directory(ctx context.Context, objectKey string, identity *queryv1.PartialResultCacheKey) (*partialResultDirectory, string) {
	data, outcome := c.read(ctx, objectKey, 0, -1)
	if outcome != resultCacheOutcomeHit {
		return nil, outcome
	}
	index := new(queryv1.PartialResultCacheIndex)
	if err := index.UnmarshalVT(data); err != nil {
		return nil, c.invalid(objectKey, partialResultCorrupt)
	}
	if index.Key.GetVersion() != partialResultCacheVersion {
		return nil, c.invalid(objectKey, "version_mismatch")
	}
	if !proto.Equal(index.Key, identity) {
		return nil, "collision"
	}
	if !c.fresh(index) {
		return nil, "expired"
	}
	d, err := newPartialResultDirectory(objectKey, index)
	if err != nil {
		return nil, c.invalid(objectKey, partialResultCorrupt)
	}
	return d, resultCacheOutcomeHit
}

func (c *partialResultCache) read(ctx context.Context, key string, off, length int64) ([]byte, string) {
	var r io.ReadCloser
	var err error
	if length < 0 {
		r, err = c.resultCacheBucket.Get(ctx, key)
	} else {
		r, err = c.resultCacheBucket.GetRange(ctx, key, off, length)
	}
	if err != nil {
		switch {
		case c.resultCacheBucket.IsObjNotFoundErr(err):
			return nil, resultCacheOutcomeMiss
		case errors.Is(err, context.Canceled):
			return nil, resultCacheOutcomeCanceled
		}
		return nil, resultCacheOutcomeError
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, int64(c.config.MaxSizeBytes)+1))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, resultCacheOutcomeCanceled
		}
		return nil, resultCacheOutcomeError
	}
	c.metrics.bytes.WithLabelValues("read").Add(float64(len(data)))
	if len(data) > c.config.MaxSizeBytes {
		return nil, partialResultTooLarge
	}
	return data, resultCacheOutcomeHit
}

type partialResultReadError struct{ outcome string }

func (e *partialResultReadError) Error() string { return "partial result cache read: " + e.outcome }

func (c *partialResultCache) readData(ctx context.Context, objectKey string, d *partialResultDirectory, off, length uint64) ([]byte, error) {
	data, outcome := c.read(ctx, d.data, int64(off), int64(length))
	switch outcome {
	case resultCacheOutcomeHit:
		return data, nil
	case resultCacheOutcomeMiss:
		outcome = c.invalid(objectKey, "missing_data")
	}
	return nil, &partialResultReadError{outcome: outcome}
}

func (c *partialResultCache) readParts(ctx context.Context, objectKey string, d *partialResultDirectory, off, length uint64) ([]byte, error) {
	parts := make([][]byte, (length+c.readPartSize-1)/c.readPartSize)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(partialResultReadParts)
	for i := range parts {
		start := uint64(i) * c.readPartSize
		g.Go(func() error {
			var err error
			parts[i], err = c.readData(ctx, objectKey, d, off+start, min(c.readPartSize, length-start))
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(parts...), nil
}

func (c *partialResultCache) decodePage(objectKey string, d *partialResultDirectory, data []byte) (*model.FunctionStackPageIndex, error) {
	raw, err := c.decoder.DecodeAll(data, nil)
	if err == nil {
		page := new(queryv1.FunctionStackPage)
		if err = page.UnmarshalVT(raw); err == nil {
			var x *model.FunctionStackPageIndex
			if x, err = model.NewFunctionStackPageIndex(page, len(d.pages)); err == nil {
				return x, nil
			}
		}
	}
	return nil, &partialResultReadError{outcome: c.invalid(objectKey, partialResultCorrupt)}
}

func partialResultReadOutcome(err error) string {
	var readErr *partialResultReadError
	if errors.As(err, &readErr) {
		return readErr.outcome
	}
	if errors.Is(err, context.Canceled) {
		return resultCacheOutcomeCanceled
	}
	return resultCacheOutcomeError
}

func (c *partialResultCache) project(ctx context.Context, span *tracing.Span, objectKey string, d *partialResultDirectory, query *queryv1.Query) (*queryv1.Report, string) {
	switch {
	case query.QueryType == queryv1.QueryType_QUERY_FUNCTION_TREE &&
		query.FunctionTree.Options.GetSelection() == typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH:
		var reads, bytesRead atomic.Int64
		load := func(ids []uint32) ([]*model.FunctionStackPageIndex, error) {
			for _, id := range ids {
				if int(id) >= len(d.pages) {
					return nil, &partialResultReadError{outcome: c.invalid(objectKey, partialResultCorrupt)}
				}
			}
			pages := make([]*model.FunctionStackPageIndex, len(ids))
			g, ctx := errgroup.WithContext(ctx)
			for i, id := range ids {
				g.Go(func() error {
					data, err := c.readData(ctx, objectKey, d, d.offsets[id], d.offsets[id+1]-d.offsets[id])
					if err != nil {
						return err
					}
					reads.Add(1)
					bytesRead.Add(int64(len(data)))
					pages[i], err = c.decodePage(objectKey, d, data)
					return err
				})
			}
			return pages, g.Wait()
		}
		callSite := callSiteNames(query.FunctionTree.StackTraceSelector)
		first, consumed := model.FunctionStackPageFor(callSite, d.pages)
		var tree *typesv1.FunctionTree
		pages, err := load([]uint32{first})
		if err == nil {
			tree, err = model.FunctionStackPagesTree(callSite, consumed, pages[0], query.FunctionTree.Options, load)
		}
		c.metrics.pageReads.Add(float64(reads.Load()))
		span.SetTag("partial_result_cache.pages_read", reads.Load())
		span.SetTag("partial_result_cache.page_bytes", bytesRead.Load())
		if err != nil {
			return nil, partialResultReadOutcome(err)
		}
		return &queryv1.Report{
			ReportType: queryv1.ReportType_REPORT_FUNCTION_TREE,
			FunctionTree: &queryv1.FunctionTreeReport{
				Query: query.FunctionTree.CloneVT(),
				Tree:  tree,
			},
		}, resultCacheOutcomeHit

	case query.QueryType == queryv1.QueryType_QUERY_FUNCTIONS && len(query.Functions.StackTraceSelector.GetCallSite()) == 0:
		data, err := c.readData(ctx, objectKey, d, d.functionsOffset, d.functionsSize)
		if err != nil {
			return nil, partialResultReadOutcome(err)
		}
		raw, err := c.decoder.DecodeAll(data, nil)
		table := new(typesv1.FunctionTable)
		if err == nil {
			err = table.UnmarshalVT(raw)
		}
		if err != nil {
			return nil, c.invalid(objectKey, partialResultCorrupt)
		}
		return &queryv1.Report{
			ReportType: queryv1.ReportType_REPORT_FUNCTIONS,
			Functions: &queryv1.FunctionsReport{
				Query: query.Functions.CloneVT(),
				Table: table,
			},
		}, resultCacheOutcomeHit
	}

	x, outcome := c.wholeTree(ctx, span, objectKey, d)
	if outcome != resultCacheOutcomeHit {
		return nil, outcome
	}
	return projectFunctionStackIndex(x, query), resultCacheOutcomeHit
}

func (c *partialResultCache) wholeTree(ctx context.Context, span *tracing.Span, objectKey string, d *partialResultDirectory) (*model.FunctionStackIndex, string) {
	data, err := c.readParts(ctx, objectKey, d, d.treeOffset, d.treeSize)
	if err != nil {
		return nil, partialResultReadOutcome(err)
	}
	raw, err := c.decoder.DecodeAll(data, nil)
	tree := new(queryv1.FunctionStackTree)
	if err == nil {
		err = tree.UnmarshalVT(raw)
	}
	var x *model.FunctionStackIndex
	if err == nil {
		x, err = model.NewFunctionStackIndex(tree)
	}
	if err != nil {
		return nil, c.invalid(objectKey, partialResultCorrupt)
	}
	span.SetTag("partial_result_cache.tree_bytes", len(data))
	return x, resultCacheOutcomeHit
}

// invalid deletes an unusable index in the background, so that the next
// flame graph query writes the entry again instead of skipping it.
func (c *partialResultCache) invalid(objectKey, outcome string) string {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), resultCacheWriteTimeout)
		defer cancel()
		if err := c.resultCacheBucket.Delete(ctx, objectKey); err != nil && !c.resultCacheBucket.IsObjNotFoundErr(err) {
			level.Warn(c.logger).Log("msg", "failed to delete invalid partial result cache entry", "key", objectKey, "err", err)
		}
	}()
	return outcome
}

func projectFunctionStackIndex(x *model.FunctionStackIndex, query *queryv1.Query) *queryv1.Report {
	if query.QueryType == queryv1.QueryType_QUERY_FUNCTIONS {
		return &queryv1.Report{
			ReportType: queryv1.ReportType_REPORT_FUNCTIONS,
			Functions: &queryv1.FunctionsReport{
				Query: query.Functions.CloneVT(),
				Table: x.Functions(callSiteNames(query.Functions.StackTraceSelector)),
			},
		}
	}
	return &queryv1.Report{
		ReportType: queryv1.ReportType_REPORT_FUNCTION_TREE,
		FunctionTree: &queryv1.FunctionTreeReport{
			Query: query.FunctionTree.CloneVT(),
			Tree:  x.FunctionTree(callSiteNames(query.FunctionTree.StackTraceSelector), query.FunctionTree.Options),
		},
	}
}

func callSiteNames(selector *typesv1.StackTraceSelector) []string {
	names := make([]string, len(selector.GetCallSite()))
	for i, loc := range selector.GetCallSite() {
		names[i] = loc.GetName()
	}
	return names
}

// race starts execution once the lookup misses, or after the execution delay
// unless the lookup has found an entry by then. A successful lookup cancels
// execution; execution is joined before returning.
func (c *partialResultCache) race(
	ctx context.Context,
	lookup func(ctx context.Context, found func()) (*queryv1.InvokeResponse, string),
	execute func(ctx context.Context) (*queryv1.InvokeResponse, error),
) (*queryv1.InvokeResponse, string, error) {
	raceCtx, cancel := context.WithCancel(ctx)
	start := make(chan struct{})
	found := make(chan struct{})
	var startOnce, foundOnce sync.Once
	type lookupResult struct {
		resp    *queryv1.InvokeResponse
		outcome string
	}
	type executionResult struct {
		resp *queryv1.InvokeResponse
		err  error
	}
	lookupDone := make(chan lookupResult, 1)
	executionDone := make(chan executionResult, 1)
	joined := make(chan struct{})
	defer func() {
		cancel()
		<-joined
	}()
	go func() {
		resp, outcome := lookup(raceCtx, func() { foundOnce.Do(func() { close(found) }) })
		if outcome != resultCacheOutcomeHit {
			startOnce.Do(func() { close(start) })
		}
		lookupDone <- lookupResult{resp: resp, outcome: outcome}
	}()
	go func() {
		defer close(joined)
		timer := time.NewTimer(c.config.ExecutionDelay)
		defer timer.Stop()
		delay, entry := timer.C, found
		for waiting := true; waiting; {
			select {
			case <-raceCtx.Done():
				return
			case <-start:
				waiting = false
			case <-entry:
				delay, entry = nil, nil
			case <-delay:
				waiting = false
			}
		}
		var resp *queryv1.InvokeResponse
		err := util.RecoverPanic(func() error {
			var err error
			resp, err = execute(raceCtx)
			return err
		})()
		executionDone <- executionResult{resp: resp, err: err}
	}()
	var outcome string
	for {
		select {
		case <-ctx.Done():
			return nil, outcome, ctx.Err()
		case r := <-lookupDone:
			lookupDone = nil
			outcome = r.outcome
			if r.outcome == resultCacheOutcomeHit {
				return r.resp, outcome, nil
			}
		case r := <-executionDone:
			if outcome == "" {
				outcome = "slow"
			}
			return r.resp, outcome, r.err
		}
	}
}

func (c *partialResultCache) collector(req *queryv1.InvokeRequest) *functionStackTreeCollector {
	if c == nil || req.GetOptions().GetPartialResultCache() != queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_COLLECT ||
		len(req.Query) != 1 || req.Query[0].GetQueryType() != queryv1.QueryType_QUERY_TREE || req.Query[0].GetTree().GetFullSymbols() {
		return nil
	}
	return &functionStackTreeCollector{maxSize: c.config.MaxSizeBytes}
}

func (c *partialResultCache) collected(span *tracing.Span, p *queryv1.PartialResult) {
	var size, nodes int
	for _, t := range p.Trees {
		size += t.SizeVT()
		nodes += len(t.NodeName)
	}
	c.metrics.collected.Add(float64(size))
	span.SetTag("partial_result_cache.collected_nodes", nodes)
	span.SetTag("partial_result_cache.collected_bytes", size)
	if p.Incomplete != "" {
		span.SetTag("partial_result_cache.incomplete", p.Incomplete)
	}
}

type functionStackTreeCollector struct {
	maxSize    int
	incomplete atomic.Bool
	mu         sync.Mutex
	tooLarge   bool
	tree       *model.FunctionStackTree
}

func (c *functionStackTreeCollector) add(stacks *model.StacktraceTree, names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tooLarge {
		return
	}
	if c.tree == nil {
		c.tree = model.NewFunctionStackTree()
	}
	c.tree.MergeStacktraceTree(stacks, names)
	if c.tree.SizeEstimate() > c.maxSize {
		c.tooLarge, c.tree = true, nil
	}
}

func (c *functionStackTreeCollector) result() *queryv1.PartialResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.incomplete.Load():
		return &queryv1.PartialResult{Incomplete: "incomplete"}
	case c.tooLarge:
		return &queryv1.PartialResult{Incomplete: partialResultTooLarge}
	case c.tree == nil:
		return &queryv1.PartialResult{}
	}
	return &queryv1.PartialResult{Trees: []*queryv1.FunctionStackTree{c.tree.Proto()}}
}

// partialResultMerger merges the trees of MERGE node children as they arrive,
// so that a node holds one merged tree instead of all child trees.
type partialResultMerger struct {
	maxSize    int
	mu         sync.Mutex
	incomplete string
	tree       *model.FunctionStackTree
}

func (m *partialResultMerger) add(p *queryv1.PartialResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.incomplete != "":
		return
	case p == nil:
		m.incomplete = "incomplete"
	case p.Incomplete != "":
		m.incomplete = p.Incomplete
	}
	for _, t := range p.GetTrees() {
		if m.incomplete != "" {
			break
		}
		if m.tree == nil {
			m.tree = model.NewFunctionStackTree()
		}
		if err := m.tree.MergeProto(t); err != nil {
			m.incomplete = "invalid"
		} else if m.tree.SizeEstimate() > m.maxSize {
			m.incomplete = partialResultTooLarge
		}
	}
	if m.incomplete != "" {
		m.tree = nil
	}
}

func (m *partialResultMerger) result() *queryv1.PartialResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.incomplete != "" || m.tree == nil {
		return &queryv1.PartialResult{Incomplete: m.incomplete}
	}
	return &queryv1.PartialResult{Trees: []*queryv1.FunctionStackTree{m.tree.Proto()}}
}
