package querybackend

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	thanosobjstore "github.com/thanos-io/objstore"
	"google.golang.org/protobuf/proto"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/querybackend/queryplan"
)

type resultCacheOverrides struct {
	partial bool
}

func (resultCacheOverrides) ResultCacheGeneration(string) uint       { return 0 }
func (o resultCacheOverrides) PartialResultCacheEnabled(string) bool { return o.partial }
func (resultCacheOverrides) RejectOlderThan(string) time.Duration    { return time.Hour }

func partialResultKeyTestRequest(query *queryv1.Query) *queryv1.InvokeRequest {
	blocks := []*metastorev1.BlockMeta{
		{Id: "block-a", StringTable: []string{"", "tenant-a", "service-a"}, Datasets: []*metastorev1.Dataset{{Tenant: 1, Name: 2}}},
		{Id: "block-b", StringTable: []string{"", "tenant-a", "service-a"}, Datasets: []*metastorev1.Dataset{{Tenant: 1, Name: 2}}},
	}
	return &queryv1.InvokeRequest{
		Tenant:        []string{"tenant-a"},
		StartTime:     100,
		EndTime:       200,
		LabelSelector: `{service_name="service-a",__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds"}`,
		Query:         []*queryv1.Query{query},
		QueryPlan:     queryplan.Build(blocks, 1, 2),
	}
}

func partialResultTestKey(t *testing.T, req *queryv1.InvokeRequest, generation uint) string {
	t.Helper()
	identity, err := partialResultCacheIdentity(req)
	require.NoError(t, err)
	key, err := partialResultCacheObjectKey(generation, identity)
	require.NoError(t, err)
	return key
}

func TestPartialResultCacheMode(t *testing.T) {
	bucket := objstore.NewBucket(thanosobjstore.NewInMemBucket())
	q, err := New(Config{}, log.NewNopLogger(), nil, nil, nil, bucket, resultCacheOverrides{partial: true})
	require.NoError(t, err)
	chain := &typesv1.FunctionTreeOptions{
		Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLERS,
		Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_FUNCTION_CHAIN,
	}
	rootPath := &typesv1.FunctionTreeOptions{
		Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES,
		Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
	}
	for _, tc := range []struct {
		name   string
		query  *queryv1.Query
		mutate func(*queryv1.InvokeRequest)
		want   partialResultMode
	}{
		{name: "tree", query: treeQuery(16), want: partialResultWrite},
		{name: "tree without node limit", query: treeQuery(0)},
		{name: "full symbols tree", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{MaxNodes: 16, FullSymbols: true}}},
		{name: "tree with call site", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{MaxNodes: 16, StackTraceSelector: callSiteSelector([]string{"main"})}}},
		{name: "tree with go pgo", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{MaxNodes: 16, StackTraceSelector: &typesv1.StackTraceSelector{GoPgo: &typesv1.GoPGO{}}}}},
		{name: "tree with invalid span selector", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{MaxNodes: 16, SpanSelector: []string{"x"}}}},
		{name: "tree with span and trace selectors", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{
			MaxNodes: 16, SpanSelector: []string{"9a517183f26a089d"}, TraceIdSelector: []string{"7c9e66797425440de944be07fc1f90ae"},
		}}},
		{name: "tree with span selector", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{MaxNodes: 16, SpanSelector: []string{"9a517183f26a089d"}}}, want: partialResultWrite},
		{name: "functions", query: functionsQuery([]string{"main"}), want: partialResultRead},
		{name: "function tree chain", query: functionTreeQuery([]string{"main", "F"}, chain), want: partialResultRead},
		{name: "function tree root path", query: functionTreeQuery(nil, rootPath), want: partialResultRead},
		{name: "function tree root path callers", query: functionTreeQuery(nil, &typesv1.FunctionTreeOptions{
			Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLERS,
			Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
		})},
		{name: "function tree both with chain", query: functionTreeQuery([]string{"main", "F"}, &typesv1.FunctionTreeOptions{
			Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_BOTH,
			Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_FUNCTION_CHAIN,
		})},
		{name: "function tree empty chain", query: functionTreeQuery(nil, chain)},
		{name: "function tree depth out of range", query: functionTreeQuery([]string{"main"}, &typesv1.FunctionTreeOptions{
			Direction: chain.Direction, Selection: chain.Selection, MaxDepth: proto.Int32(129),
		})},
		{name: "function tree without options", query: functionTreeQuery([]string{"main"}, nil)},
		{name: "pprof", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_PPROF, Pprof: &queryv1.PprofQuery{MaxNodes: 16}}},
		{name: "label names", query: &queryv1.Query{QueryType: queryv1.QueryType_QUERY_LABEL_NAMES, LabelNames: &queryv1.LabelNamesQuery{}}},
		{name: "multiple queries", query: treeQuery(16), mutate: func(r *queryv1.InvokeRequest) { r.Query = append(r.Query, functionsQuery(nil)) }},
		{name: "multiple tenants", query: treeQuery(16), mutate: func(r *queryv1.InvokeRequest) { r.Tenant = append(r.Tenant, "tenant-b") }},
		{name: "diagnostics", query: treeQuery(16), mutate: func(r *queryv1.InvokeRequest) { r.Options = &queryv1.InvokeOptions{CollectDiagnostics: true} }},
		{name: "child request", query: functionsQuery(nil), mutate: func(r *queryv1.InvokeRequest) {
			r.Options = &queryv1.InvokeOptions{PartialResultCache: queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_SKIP}
		}},
		{name: "collecting child request", query: treeQuery(16), mutate: func(r *queryv1.InvokeRequest) {
			r.Options = &queryv1.InvokeOptions{PartialResultCache: queryv1.PartialResultCacheMode_PARTIAL_RESULT_CACHE_MODE_COLLECT}
		}},
		{name: "invalid selector", query: treeQuery(16), mutate: func(r *queryv1.InvokeRequest) { r.LabelSelector = "{" }},
		{name: "no blocks", query: treeQuery(16), mutate: func(r *queryv1.InvokeRequest) {
			r.QueryPlan = &queryv1.QueryPlan{Root: &queryv1.QueryNode{Type: queryv1.QueryNode_READ}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := partialResultKeyTestRequest(tc.query)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			mode, _ := q.partialResults.mode(req)
			require.Equal(t, tc.want, mode)
		})
	}

	t.Run("disabled tenant", func(t *testing.T) {
		q, err := New(Config{}, log.NewNopLogger(), nil, nil, nil, bucket, resultCacheOverrides{})
		require.NoError(t, err)
		mode, _ := q.partialResults.mode(partialResultKeyTestRequest(treeQuery(16)))
		require.Equal(t, partialResultNone, mode)
	})
	t.Run("no bucket", func(t *testing.T) {
		q, err := New(Config{}, log.NewNopLogger(), nil, nil, nil, nil, resultCacheOverrides{partial: true})
		require.NoError(t, err)
		mode, _ := q.partialResults.mode(partialResultKeyTestRequest(treeQuery(16)))
		require.Equal(t, partialResultNone, mode)
	})
}

func TestPartialResultCacheKey(t *testing.T) {
	base := partialResultKeyTestRequest(treeQuery(16))
	baseKey := partialResultTestKey(t, base, 1)

	// Inputs that select the same samples share the entry.
	for name, mutate := range map[string]func(*queryv1.InvokeRequest){
		"max nodes": func(r *queryv1.InvokeRequest) { r.Query[0].Tree.MaxNodes = 1 << 20 },
		"functions": func(r *queryv1.InvokeRequest) { r.Query[0] = functionsQuery([]string{"main"}) },
		"function tree": func(r *queryv1.InvokeRequest) {
			r.Query[0] = functionTreeQuery([]string{"main", "F"}, &typesv1.FunctionTreeOptions{
				Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLERS,
				Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_FUNCTION_CHAIN,
				MaxDepth:  proto.Int32(4),
			})
		},
		"matcher order": func(r *queryv1.InvokeRequest) {
			r.LabelSelector = `{__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds", service_name="service-a"}`
		},
		"plan shape": func(r *queryv1.InvokeRequest) {
			blocks := planBlocks(r.QueryPlan.Root, nil)
			blocks[0], blocks[1] = blocks[1], blocks[0]
			r.QueryPlan = queryplan.Build(blocks, 2, 2)
		},
		"diagnostics and sanitize": func(r *queryv1.InvokeRequest) {
			r.Options = &queryv1.InvokeOptions{SanitizeOnMerge: true, CollectDiagnostics: true}
		},
		"block id": func(r *queryv1.InvokeRequest) { r.QueryPlan.Root.Children[0].Blocks[0].Id = "block-c" },
		"block added": func(r *queryv1.InvokeRequest) {
			r.QueryPlan.Root.Children = append(r.QueryPlan.Root.Children, &queryv1.QueryNode{Type: queryv1.QueryNode_READ, Blocks: []*metastorev1.BlockMeta{{Id: "block-c"}}})
		},
		"block removed": func(r *queryv1.InvokeRequest) { r.QueryPlan.Root.Children = r.QueryPlan.Root.Children[:1] },
		"dataset": func(r *queryv1.InvokeRequest) {
			b := r.QueryPlan.Root.Children[0].Blocks[0]
			b.Datasets = append(b.Datasets, &metastorev1.Dataset{Tenant: 1, Name: 2, MinTime: 1})
		},
		"compaction level": func(r *queryv1.InvokeRequest) { r.QueryPlan.Root.Children[0].Blocks[0].CompactionLevel++ },
	} {
		t.Run("same/"+name, func(t *testing.T) {
			req := base.CloneVT()
			mutate(req)
			require.Equal(t, baseKey, partialResultTestKey(t, req, 1))
		})
	}

	withSelectors := func(profileIDs, spans, traces []string) func(*queryv1.InvokeRequest) {
		return func(r *queryv1.InvokeRequest) {
			r.Query[0].Tree.ProfileIdSelector = profileIDs
			r.Query[0].Tree.SpanSelector = spans
			r.Query[0].Tree.TraceIdSelector = traces
		}
	}
	spanKey := func(spans ...string) string {
		req := base.CloneVT()
		withSelectors(nil, spans, nil)(req)
		return partialResultTestKey(t, req, 1)
	}
	require.Equal(t, spanKey("9a517183f26a089d", "5a4fe264a9c987fe"), spanKey("5a4fe264a9c987fe", "9a517183f26a089d"))

	keys := map[string]string{"base": baseKey}
	for name, mutate := range map[string]func(*queryv1.InvokeRequest){
		"tenant": func(r *queryv1.InvokeRequest) { r.Tenant = []string{"tenant-b"} },
		"start":  func(r *queryv1.InvokeRequest) { r.StartTime++ },
		"end":    func(r *queryv1.InvokeRequest) { r.EndTime++ },
		"selector": func(r *queryv1.InvokeRequest) {
			r.LabelSelector = `{service_name="service-b",__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds"}`
		},
		"profile type": func(r *queryv1.InvokeRequest) {
			r.LabelSelector = `{service_name="service-a",__profile_type__="memory:alloc_space:bytes:space:bytes"}`
		},
		"extra matcher": func(r *queryv1.InvokeRequest) {
			r.LabelSelector = `{service_name="service-a",pod="a",__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds"}`
		},
		"profile ids": withSelectors([]string{"7c9e6679-7425-40de-944b-e07fc1f90ae7"}, nil, nil),
		"spans":       withSelectors(nil, []string{"9a517183f26a089d"}, nil),
		"traces":      withSelectors(nil, nil, []string{"7c9e66797425440de944be07fc1f90ae"}),
		"projection ids": func(r *queryv1.InvokeRequest) {
			r.Query[0] = functionsQuery(nil)
			r.Query[0].Functions.SpanSelector = []string{"5a4fe264a9c987fe"}
		},
	} {
		req := base.CloneVT()
		mutate(req)
		key := partialResultTestKey(t, req, 1)
		for other, k := range keys {
			require.NotEqual(t, k, key, "%s and %s must not share a key", name, other)
		}
		keys[name] = key
	}
	require.NotEqual(t, baseKey, partialResultTestKey(t, base, 2), "generation")

	identity, err := partialResultCacheIdentity(base)
	require.NoError(t, err)
	identity.Version++
	key, err := partialResultCacheObjectKey(1, identity)
	require.NoError(t, err)
	require.NotEqual(t, baseKey, key, "version")
}

func TestPartialResultCacheWritesOnlyTruncatedTrees(t *testing.T) {
	f := newPartialResultFixture(t)
	plan := f.plan()
	cache := objstore.NewBucket(thanosobjstore.NewInMemBucket())
	q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	objects := func() int {
		var n int
		require.NoError(t, cache.Iter(context.Background(), "", func(string) error { n++; return nil }, thanosobjstore.WithRecursiveIter()))
		return n
	}

	require.Equal(t,
		invokeReports(t, uncached, partialResultRequest(plan, partialResultTestSelector, treeQuery(1<<20))),
		invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, treeQuery(1<<20))))
	q.partialResults.background.Wait()
	require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.skips.WithLabelValues("not_truncated")))
	require.Zero(t, testutil.ToFloat64(q.partialResults.metrics.collected), "untruncated flame graphs do not collect trees")
	for _, query := range []*queryv1.Query{
		functionsQuery(nil),
		functionTreeQuery(nil, &typesv1.FunctionTreeOptions{
			Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES,
			Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
		}),
	} {
		require.Equal(t,
			invokeReports(t, uncached, partialResultRequest(plan, partialResultTestSelector, query)),
			invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, query)), "%v", query)
	}
	// Their merged results depend on the plan, which is not deterministic.
	for _, query := range []*queryv1.Query{
		{QueryType: queryv1.QueryType_QUERY_PPROF, Pprof: &queryv1.PprofQuery{MaxNodes: 16}},
		{QueryType: queryv1.QueryType_QUERY_TREE, Tree: &queryv1.TreeQuery{MaxNodes: 16, FullSymbols: true}},
	} {
		invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, query))
	}
	q.partialResults.background.Wait()
	require.Zero(t, testutil.ToFloat64(q.partialResults.metrics.collected), "only flame graph queries collect trees")
	require.Zero(t, objects())

	req := partialResultRequest(plan, partialResultTestSelector, treeQuery(16))
	require.Equal(t,
		invokeReports(t, uncached, req.CloneVT()),
		invokeReports(t, q, req.CloneVT()), "collecting trees must not change the flame graph")
	q.partialResults.background.Wait()
	require.Equal(t, 2, objects(), "the index and data are written after the flame graph query returns")
	require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.writes.WithLabelValues("success")))
	collected := testutil.ToFloat64(q.partialResults.metrics.collected)
	require.Positive(t, collected)

	// An existing entry is not collected again.
	require.Equal(t,
		invokeReports(t, uncached, req.CloneVT()),
		invokeReports(t, q, req.CloneVT()))
	q.partialResults.background.Wait()
	require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.skips.WithLabelValues("exists")))
	require.Equal(t, collected, testutil.ToFloat64(q.partialResults.metrics.collected))
}

func TestPartialResultCacheRecentEntries(t *testing.T) {
	f := newPartialResultFixture(t)
	plan := f.plan()
	cache := objstore.NewBucket(thanosobjstore.NewInMemBucket())
	q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	ttl := testPartialResultConfig().ResultCache.PartialResults.RecentEntryTTL.Milliseconds()
	late := resultCacheOverrides{}.RejectOlderThan(partialResultTestTenant).Milliseconds()
	var now atomic.Int64
	q.partialResults.now = func() time.Time { return time.UnixMilli(now.Load()) }
	m := q.partialResults.metrics

	tree := partialResultRequest(plan, partialResultTestSelector, treeQuery(16))
	functions := partialResultRequest(plan, partialResultTestSelector, functionsQuery(nil))
	lookup := func(outcome string) {
		t.Helper()
		before := testutil.ToFloat64(m.lookups.WithLabelValues("functions", outcome))
		require.Equal(t, invokeReports(t, uncached, functions.CloneVT()), invokeReports(t, q, functions.CloneVT()))
		require.Equal(t, before+1, testutil.ToFloat64(m.lookups.WithLabelValues("functions", outcome)), outcome)
	}
	flameGraph := func(writes, exists float64) {
		t.Helper()
		invokeReports(t, q, tree.CloneVT())
		q.partialResults.background.Wait()
		require.Equal(t, writes, testutil.ToFloat64(m.writes.WithLabelValues("success")), "writes")
		require.Equal(t, exists, testutil.ToFloat64(m.skips.WithLabelValues("exists")), "skipped writes")
	}

	now.Store(partialResultTestEnd)
	flameGraph(1, 0)
	now.Add(ttl - 1)
	lookup(resultCacheOutcomeHit)
	flameGraph(1, 1)

	now.Add(1)
	lookup("expired")
	flameGraph(2, 1)
	now.Add(ttl - 1)
	lookup(resultCacheOutcomeHit)

	now.Store(partialResultTestEnd + late + ttl)
	lookup("expired")
	flameGraph(3, 1)
	now.Add(100 * late)
	lookup(resultCacheOutcomeHit)
	flameGraph(3, 2)
}

func TestPartialResultCacheTooLarge(t *testing.T) {
	f := newPartialResultFixture(t)
	cfg := testPartialResultConfig()
	cfg.ResultCache.PartialResults.MaxSizeBytes = 64
	cache := objstore.NewBucket(thanosobjstore.NewInMemBucket())
	q := newPartialResultBackend(t, cfg, f.primary, cache, resultCacheOverrides{partial: true})
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	req := partialResultRequest(f.plan(), partialResultTestSelector, treeQuery(16))
	require.Equal(t, invokeReports(t, uncached, req.CloneVT()), invokeReports(t, q, req.CloneVT()))
	q.partialResults.background.Wait()
	require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.skips.WithLabelValues("too_large")))
}

type failingUploadBucket struct {
	objstore.Bucket
	uploads atomic.Int32
	block   chan struct{}
}

func (b *failingUploadBucket) Upload(ctx context.Context, _ string, _ io.Reader, _ ...thanosobjstore.ObjectUploadOption) error {
	b.uploads.Add(1)
	if b.block != nil {
		select {
		case <-b.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.New("upload failed")
}

func TestPartialResultCacheWriteFailures(t *testing.T) {
	f := newPartialResultFixture(t)
	plan := f.plan()
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	want := invokeReports(t, uncached, partialResultRequest(plan, partialResultTestSelector, treeQuery(16)))

	t.Run("upload error", func(t *testing.T) {
		cache := &failingUploadBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket())}
		q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
		require.Equal(t, want, invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, treeQuery(16))))
		q.partialResults.background.Wait()
		require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.writes.WithLabelValues("error")))
		require.Equal(t, int32(1), cache.uploads.Load(), "the index is not written without its data")
		require.Empty(t, q.partialResults.collecting)
	})

	t.Run("concurrent writes are bounded", func(t *testing.T) {
		cache := &failingUploadBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket()), block: make(chan struct{})}
		q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
		request := func(i int) *queryv1.InvokeRequest {
			req := partialResultRequest(plan, partialResultTestSelector, treeQuery(16))
			req.EndTime += int64(i)
			return req
		}
		for i := range partialResultCacheMaxWrites {
			invokeReports(t, q, request(i))
		}
		require.Eventually(t, func() bool { return cache.uploads.Load() == partialResultCacheMaxWrites }, 10*time.Second, 10*time.Millisecond)
		invokeReports(t, q, request(0))
		require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.skips.WithLabelValues("in_progress")))
		for i := range 2 {
			invokeReports(t, q, request(partialResultCacheMaxWrites+i))
		}
		require.Equal(t, float64(2), testutil.ToFloat64(q.partialResults.metrics.skips.WithLabelValues("busy")))
		close(cache.block)
		q.partialResults.background.Wait()
		require.Empty(t, q.partialResults.collecting)
		require.Equal(t, float64(partialResultCacheMaxWrites), testutil.ToFloat64(q.partialResults.metrics.writes.WithLabelValues("error")))
	})

	t.Run("shutdown cancels writes", func(t *testing.T) {
		cache := &failingUploadBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket()), block: make(chan struct{})}
		q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
		require.Equal(t, want, invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, treeQuery(16))))
		require.Eventually(t, func() bool { return cache.uploads.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
		q.partialResults.shutdown()
		require.Empty(t, q.partialResults.collecting)
		require.Equal(t, want, invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, treeQuery(16))))
		require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.skips.WithLabelValues("stopping")))
	})
}

func TestPartialResultCacheFallback(t *testing.T) {
	f := newPartialResultFixture(t)
	plan := f.plan()
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	query := functionTreeQuery([]string{}, &typesv1.FunctionTreeOptions{
		Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES,
		Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
		MaxDepth:  proto.Int32(4),
	})
	req := partialResultRequest(plan, partialResultTestSelector, query)
	want := invokeReports(t, uncached, req.CloneVT())
	sandwich := partialResultRequest(plan, partialResultTestSelector, functionTreeQuery([]string{"main"}, &typesv1.FunctionTreeOptions{
		Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_BOTH,
		Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_FUNCTION_CHAIN,
	}))
	wantSandwich := invokeReports(t, uncached, sandwich.CloneVT())
	identity, err := partialResultCacheIdentity(req)
	require.NoError(t, err)
	key, err := partialResultCacheObjectKey(0, identity)
	require.NoError(t, err)
	c := newPartialResultCache(new(resultCache), log.NewNopLogger(), testPartialResultConfig().ResultCache.PartialResults, nil)
	tree := model.NewFunctionStackTree()
	require.NoError(t, tree.MergeProto(&queryv1.FunctionStackTree{
		Names: []string{"", "main"}, NodeName: []uint32{0, 1}, NodeChildren: []uint32{1, 0}, NodeSelf: []uint64{0, 1},
	}))
	validData, validIndex, err := c.encode(identity.CloneVT(), []*queryv1.FunctionStackTree{tree.Proto()})
	require.NoError(t, err)
	index := func(mutate func(*queryv1.PartialResultCacheIndex)) []byte {
		x := validIndex.CloneVT()
		mutate(x)
		b, err := x.MarshalVT()
		require.NoError(t, err)
		return b
	}
	page := func(p *queryv1.FunctionStackPage) []byte {
		b, err := p.MarshalVT()
		require.NoError(t, err)
		return c.encoder.EncodeAll(b, nil)
	}

	for _, tc := range []struct {
		name     string
		index    []byte
		data     []byte
		outcome  string
		keep     bool
		sandwich bool
	}{
		{name: "miss", outcome: "miss"},
		{name: "corrupt index", index: []byte("not a protobuf index"), outcome: "corrupt"},
		{name: "old version", index: index(func(x *queryv1.PartialResultCacheIndex) { x.Key.Version = partialResultCacheVersion - 1 }), data: validData, outcome: "version_mismatch"},
		{name: "collision", index: index(func(x *queryv1.PartialResultCacheIndex) { x.Key.Tenant = "other" }), data: validData, outcome: "collision", keep: true},
		{name: "inconsistent offsets", index: index(func(x *queryv1.PartialResultCacheIndex) { x.PageOffset = x.PageOffset[:1] }), data: validData, outcome: "corrupt"},
		{name: "invalid data object", index: index(func(x *queryv1.PartialResultCacheIndex) { x.DataObject = "../../other" }), data: validData, outcome: "corrupt"},
		{name: "missing data", index: index(func(*queryv1.PartialResultCacheIndex) {}), outcome: "missing_data"},
		{name: "short data", index: index(func(*queryv1.PartialResultCacheIndex) {}), data: validData[:validIndex.PageOffset[1]-1], outcome: "corrupt"},
		{name: "corrupt compression", index: index(func(x *queryv1.PartialResultCacheIndex) {}), data: bytes.Repeat([]byte{1}, len(validData)), outcome: "corrupt"},
		{name: "corrupt page", index: index(func(x *queryv1.PartialResultCacheIndex) {
			x.PageOffset = []uint64{0, uint64(len(page(&queryv1.FunctionStackPage{Names: []string{""}, NodeName: []uint32{0}, NodeChildren: []uint32{1}, NodeSelf: []uint64{0}, NodeTotal: []uint64{0}})))}
			x.FunctionsOffset = x.PageOffset[1]
		}), data: append(page(&queryv1.FunctionStackPage{Names: []string{""}, NodeName: []uint32{0}, NodeChildren: []uint32{1}, NodeSelf: []uint64{0}, NodeTotal: []uint64{0}}), validData[validIndex.FunctionsOffset:]...), outcome: "corrupt"},
		{name: "inconsistent tree offset", index: index(func(x *queryv1.PartialResultCacheIndex) { x.TreeOffset++ }), data: validData, outcome: "corrupt"},
		{name: "no tree", index: index(func(x *queryv1.PartialResultCacheIndex) { x.TreeSize = 0 }), data: validData, outcome: "corrupt"},
		{name: "short tree", index: index(func(*queryv1.PartialResultCacheIndex) {}), data: validData[:len(validData)-1], outcome: "corrupt", sandwich: true},
		{name: "corrupt tree", index: index(func(*queryv1.PartialResultCacheIndex) {}), data: append(validData[:validIndex.TreeOffset:validIndex.TreeOffset], bytes.Repeat([]byte{1}, int(validIndex.TreeSize))...), outcome: "corrupt", sandwich: true},
		{name: "missing tree data", index: index(func(*queryv1.PartialResultCacheIndex) {}), outcome: "missing_data", sandwich: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, want := req, want
			if tc.sandwich {
				req, want = sandwich, wantSandwich
			}
			cache := objstore.NewBucket(thanosobjstore.NewInMemBucket())
			if tc.index != nil {
				require.NoError(t, cache.Upload(context.Background(), key, bytes.NewReader(tc.index)))
			}
			if tc.data != nil {
				require.NoError(t, cache.Upload(context.Background(), partialResultDataObjectKey(key, validIndex.DataObject), bytes.NewReader(tc.data)))
			}
			q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
			require.Equal(t, want, invokeReports(t, q, req.CloneVT()))
			require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.lookups.WithLabelValues("function_tree", tc.outcome)))
			if tc.index == nil {
				return
			}
			if tc.keep {
				ok, err := cache.Exists(context.Background(), key)
				require.NoError(t, err)
				require.True(t, ok, "entries of other identities are kept")
				return
			}
			require.Eventually(t, func() bool {
				ok, err := cache.Exists(context.Background(), key)
				return err == nil && !ok
			}, 10*time.Second, 10*time.Millisecond, "invalid entries are deleted so that they can be written again")
		})
	}

	t.Run("lookup error", func(t *testing.T) {
		cache := &erroringGetBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket())}
		q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
		require.Equal(t, want, invokeReports(t, q, req.CloneVT()))
		require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.lookups.WithLabelValues("function_tree", "error")))
	})

	t.Run("slow lookup", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		cache := &delayedCacheBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket()), release: release}
		q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
		require.Equal(t, want, invokeReports(t, q, req.CloneVT()))
		require.Equal(t, float64(1), testutil.ToFloat64(q.partialResults.metrics.lookups.WithLabelValues("function_tree", "slow")))
	})
}

type delayedCacheBucket struct {
	objstore.Bucket
	release <-chan struct{}
}

func (b *delayedCacheBucket) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.release:
		return b.Bucket.Get(ctx, key)
	}
}

type erroringGetBucket struct{ objstore.Bucket }

func (b *erroringGetBucket) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("unavailable")
}

func TestPartialResultCacheRace(t *testing.T) {
	hit := &queryv1.InvokeResponse{Reports: []*queryv1.Report{{ReportType: queryv1.ReportType_REPORT_FUNCTIONS}}}
	executed := &queryv1.InvokeResponse{}
	newCache := func(delay time.Duration) *partialResultCache {
		return newPartialResultCache(new(resultCache), log.NewNopLogger(), PartialResultCacheConfig{MaxSizeBytes: 1 << 20, ExecutionDelay: delay}, nil)
	}
	t.Run("found entry delays execution", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var executions atomic.Int32
			resp, outcome, err := newCache(time.Millisecond).race(t.Context(),
				func(_ context.Context, found func()) (*queryv1.InvokeResponse, string) {
					found()
					time.Sleep(time.Second)
					return hit, "hit"
				},
				func(context.Context) (*queryv1.InvokeResponse, error) {
					executions.Add(1)
					return executed, nil
				})
			require.NoError(t, err)
			require.Equal(t, "hit", outcome)
			require.Same(t, hit, resp)
			require.Zero(t, executions.Load())
		})
	})
	t.Run("miss starts execution immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			resp, outcome, err := newCache(time.Hour).race(t.Context(),
				func(context.Context, func()) (*queryv1.InvokeResponse, string) { return nil, "miss" },
				func(context.Context) (*queryv1.InvokeResponse, error) { return executed, nil })
			require.NoError(t, err)
			require.Equal(t, "miss", outcome)
			require.Same(t, executed, resp)
			require.Zero(t, time.Since(start))
		})
	})
	t.Run("late hit cancels execution", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var canceled atomic.Bool
			resp, outcome, err := newCache(time.Millisecond).race(t.Context(),
				func(context.Context, func()) (*queryv1.InvokeResponse, string) {
					time.Sleep(time.Second)
					return hit, "hit"
				},
				func(ctx context.Context) (*queryv1.InvokeResponse, error) {
					<-ctx.Done()
					canceled.Store(true)
					return nil, ctx.Err()
				})
			require.NoError(t, err)
			require.Equal(t, "hit", outcome)
			require.Same(t, hit, resp)
			require.True(t, canceled.Load(), "execution must be joined")
		})
	})
	t.Run("execution errors are returned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, _, err := newCache(0).race(t.Context(),
				func(context.Context, func()) (*queryv1.InvokeResponse, string) { return nil, "miss" },
				func(context.Context) (*queryv1.InvokeResponse, error) { return nil, errors.New("boom") })
			require.EqualError(t, err, "boom")
		})
	})
}

type countingGetBucket struct {
	objstore.Bucket
	gets, ranges atomic.Int32
}

func (b *countingGetBucket) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b.gets.Add(1)
	return b.Bucket.Get(ctx, key)
}

func (b *countingGetBucket) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	b.ranges.Add(1)
	return b.Bucket.GetRange(ctx, key, off, length)
}

type recordingUploadBucket struct {
	objstore.Bucket
	mu   sync.Mutex
	keys []string
}

func (b *recordingUploadBucket) Upload(ctx context.Context, key string, r io.Reader, opts ...thanosobjstore.ObjectUploadOption) error {
	b.mu.Lock()
	b.keys = append(b.keys, key)
	b.mu.Unlock()
	return b.Bucket.Upload(ctx, key, r, opts...)
}

func TestPartialResultCacheWritesIndexLast(t *testing.T) {
	f := newPartialResultFixture(t)
	cache := &recordingUploadBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket())}
	q, _ := f.backend(t, cache, resultCacheOverrides{partial: true})
	req := partialResultRequest(f.plan(), partialResultTestSelector, treeQuery(16))
	key := partialResultTestKey(t, req, 0)
	invokeReports(t, q, req)
	q.partialResults.background.Wait()
	require.Len(t, cache.keys, 2)
	require.True(t, strings.HasPrefix(cache.keys[0], key+"."), cache.keys[0])
	require.Equal(t, key, cache.keys[1])
}

func TestPartialResultCachePageReads(t *testing.T) {
	f := newPartialResultFixture(t)
	plan := f.plan()
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	cache := &countingGetBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket())}
	q := newPartialResultBackend(t, testPartialResultConfig(), f.primary, cache, resultCacheOverrides{partial: true})
	flameGraph := partialResultRequest(plan, partialResultTestSelector, treeQuery(16))
	writePartialResult(t, q, cache, flameGraph)

	r, err := cache.Get(context.Background(), partialResultTestKey(t, flameGraph, 0))
	require.NoError(t, err)
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	var index queryv1.PartialResultCacheIndex
	require.NoError(t, index.UnmarshalVT(b))
	require.Greater(t, len(index.PagePathHash), 1)

	reads := func(query *queryv1.Query) (pages, ranges int) {
		t.Helper()
		pagesBefore, rangesBefore := testutil.ToFloat64(q.partialResults.metrics.pageReads), cache.ranges.Load()
		require.Equal(t,
			invokeReports(t, uncached, partialResultRequest(plan, partialResultTestSelector, query)),
			invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, query)), "%v", query)
		return int(testutil.ToFloat64(q.partialResults.metrics.pageReads) - pagesBefore), int(cache.ranges.Load() - rangesBefore)
	}
	rootPath := func(path []string, depth int32) *queryv1.Query {
		return functionTreeQuery(path, &typesv1.FunctionTreeOptions{
			Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES,
			Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
			MaxDepth:  proto.Int32(depth),
		})
	}

	pages, ranges := reads(functionsQuery(nil))
	require.Zero(t, pages)
	require.Equal(t, 1, ranges, "the root function table is stored on its own")

	var deep, unaligned int
	for _, stack := range fixtureStacks(t, uncached, plan, partialResultTestSelector) {
		for n := 0; n <= len(stack); n += model.FunctionStackPageDepth {
			pages, _ := reads(rootPath(stack[:n], model.FunctionStackPageDepth))
			require.Equal(t, 1, pages, "aligned request %q", stack[:n])
			if n >= 2*model.FunctionStackPageDepth {
				deep++
			}
		}
		if len(stack) > model.FunctionStackPageDepth+2 {
			pages, _ := reads(rootPath(stack[:model.FunctionStackPageDepth+2], model.FunctionStackPageDepth))
			unaligned = max(unaligned, pages)
		}
	}
	require.Positive(t, deep)
	require.Greater(t, unaligned, 1, "unaligned requests cross page boundaries")
}

func TestPartialResultCacheTreeReads(t *testing.T) {
	f := newPartialResultFixture(t)
	plan := f.plan()
	uncached, _ := f.backend(t, nil, resultCacheOverrides{})
	cache := &countingGetBucket{Bucket: objstore.NewBucket(thanosobjstore.NewInMemBucket())}
	q := newPartialResultBackend(t, testPartialResultConfig(), f.primary, cache, resultCacheOverrides{partial: true})
	flameGraph := partialResultRequest(plan, partialResultTestSelector, treeQuery(16))
	writePartialResult(t, q, cache, flameGraph)

	r, err := cache.Get(context.Background(), partialResultTestKey(t, flameGraph, 0))
	require.NoError(t, err)
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	var index queryv1.PartialResultCacheIndex
	require.NoError(t, index.UnmarshalVT(b))

	const partSize = 32
	q.partialResults.readPartSize = partSize
	parts := int32((index.TreeSize + partSize - 1) / partSize)
	require.Greater(t, parts, int32(partialResultReadParts), "more parts than concurrent reads")
	stack := fixtureStacks(t, uncached, plan, partialResultTestSelector)[0]
	for _, query := range []*queryv1.Query{
		functionsQuery(stack[:1]),
		functionTreeQuery(stack[len(stack)-1:], &typesv1.FunctionTreeOptions{
			Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_BOTH,
			Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_FUNCTION_CHAIN,
		}),
	} {
		hits := func() float64 {
			m := q.partialResults.metrics.lookups
			return testutil.ToFloat64(m.WithLabelValues("functions", "hit")) + testutil.ToFloat64(m.WithLabelValues("function_tree", "hit"))
		}
		before, hitsBefore := cache.ranges.Load(), hits()
		require.Equal(t,
			invokeReports(t, uncached, partialResultRequest(plan, partialResultTestSelector, query)),
			invokeReports(t, q, partialResultRequest(plan, partialResultTestSelector, query)), "%v", query)
		require.Equal(t, parts, cache.ranges.Load()-before, "%v", query)
		require.Equal(t, float64(1), hits()-hitsBefore, "%v", query)
	}
}
