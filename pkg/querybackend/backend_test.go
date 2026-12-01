package querybackend

import (
	"context"
	"flag"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/querybackend/internal/pushback"
	"github.com/grafana/pyroscope/v2/pkg/querybackend/queryplan"
)

type testQueryHandler struct {
	invoke func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error)
}

func (h *testQueryHandler) Invoke(ctx context.Context, req *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
	return h.invoke(ctx, req)
}

type testServerStream struct {
	trailer metadata.MD
}

func (*testServerStream) Method() string               { return "" }
func (*testServerStream) SetHeader(metadata.MD) error  { return nil }
func (*testServerStream) SendHeader(metadata.MD) error { return nil }

func (s *testServerStream) SetTrailer(md metadata.MD) error {
	s.trailer = metadata.Join(s.trailer, md)
	return nil
}

func TestQueryBackend_ReadProcessingIncludesFinalization(t *testing.T) {
	for _, collectDiag := range []bool{false, true} {
		t.Run(map[bool]string{false: "without diagnostics", true: "with diagnostics"}[collectDiag], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var readerEnd time.Time
				handler := &testQueryHandler{invoke: func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
					readerEnd = time.Now()
					// Simulate local work after the reader snapshots its timing.
					time.Sleep(time.Millisecond)
					return &queryv1.InvokeResponse{
						Diagnostics: &queryv1.Diagnostics{ExecutionNode: &queryv1.ExecutionNode{
							EndTimeNs: readerEnd.UnixNano(),
							Stats:     &queryv1.ExecutionStats{ProcessingDurationNs: 1},
						}},
						Reports: []*queryv1.Report{{TimeSeriesAnalysis: &queryv1.TimeSeriesAnalysisReport{
							Query: &queryv1.TimeSeriesAnalysisQuery{Step: 1},
						}}},
					}, nil
				}}
				q, err := New(Config{}, log.NewNopLogger(), nil, nil, handler)
				require.NoError(t, err)
				resp, err := q.Invoke(context.Background(), &queryv1.InvokeRequest{
					QueryPlan: &queryv1.QueryPlan{Root: &queryv1.QueryNode{Type: queryv1.QueryNode_READ}},
					Options:   &queryv1.InvokeOptions{Finalize: true, CollectDiagnostics: collectDiag},
				})
				require.NoError(t, err)
				node := resp.Diagnostics.ExecutionNode
				require.Equal(t, int64(time.Millisecond), node.Stats.ProcessingDurationNs)
				require.Zero(t, node.Stats.UnaccountedDurationNs)
				require.Zero(t, node.Stats.BackoffDurationNs)
				if collectDiag {
					require.Greater(t, node.EndTimeNs, readerEnd.UnixNano())
					require.Equal(t, node.EndTimeNs-node.StartTimeNs, node.Stats.ProcessingDurationNs)
				}
			})
		})
	}
}

func TestQueryBackend_NoRetrySignal(t *testing.T) {
	readPlan := &queryv1.QueryPlan{Root: &queryv1.QueryNode{Type: queryv1.QueryNode_READ}}
	mergePlan := &queryv1.QueryPlan{Root: &queryv1.QueryNode{
		Type:     queryv1.QueryNode_MERGE,
		Children: []*queryv1.QueryNode{{Type: queryv1.QueryNode_READ}, {Type: queryv1.QueryNode_READ}},
	}}

	tests := []struct {
		name   string
		plan   *queryv1.QueryPlan
		invoke func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error)
		merge  bool
		want   bool
	}{
		{
			name: "response built",
			plan: readPlan,
			invoke: func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
				return &queryv1.InvokeResponse{}, nil
			},
			want: true,
		},
		{
			// Load shedding reports the same code as an undeliverable response.
			name: "query exhausted a resource",
			plan: readPlan,
			invoke: func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
				return nil, status.Error(codes.ResourceExhausted, "concurrency limit exceeded")
			},
		},
		{
			name: "query failed",
			plan: readPlan,
			invoke: func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
				return nil, status.Error(codes.Unavailable, "block reader unavailable")
			},
		},
		{
			name:  "every child failed",
			plan:  mergePlan,
			merge: true,
			invoke: func(context.Context, *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
				return nil, status.Error(codes.Unavailable, "backend unavailable")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &testQueryHandler{invoke: tt.invoke}
			var backendClient, blockReader QueryHandler = nil, handler
			if tt.merge {
				backendClient, blockReader = handler, nil
			}
			q, err := New(Config{}, log.NewNopLogger(), nil, backendClient, blockReader)
			require.NoError(t, err)

			stream := &testServerStream{}
			ctx := grpc.NewContextWithServerTransportStream(context.Background(), stream)
			_, _ = q.Invoke(ctx, &queryv1.InvokeRequest{QueryPlan: tt.plan})

			require.Equal(t, tt.want, pushback.IsNoRetry(stream.trailer))
		})
	}
}

// The child that cannot deliver may not be the one errgroup reports.
func TestQueryBackend_NoRetrySignal_SiblingErrorWins(t *testing.T) {
	first := status.Error(codes.Unavailable, "fast failure")
	undeliverable := pushback.Mark(status.Error(codes.ResourceExhausted, "trying to send message larger than max"))
	scheduled := make(chan struct{}, 1)

	handler := &testQueryHandler{
		invoke: func(ctx context.Context, _ *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
			select {
			case scheduled <- struct{}{}:
				return nil, first
			default:
				<-ctx.Done()
				return nil, undeliverable
			}
		},
	}
	q, err := New(Config{}, log.NewNopLogger(), nil, handler, nil)
	require.NoError(t, err)

	stream := &testServerStream{}
	ctx := grpc.NewContextWithServerTransportStream(context.Background(), stream)
	_, err = q.Invoke(ctx, &queryv1.InvokeRequest{QueryPlan: &queryv1.QueryPlan{
		Root: &queryv1.QueryNode{
			Type:     queryv1.QueryNode_MERGE,
			Children: []*queryv1.QueryNode{{Type: queryv1.QueryNode_READ}, {Type: queryv1.QueryNode_READ}},
		},
	}})

	require.ErrorIs(t, err, first)
	require.True(t, pushback.IsNoRetry(stream.trailer))
}

func TestConfig_AsyncQueryTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    time.Duration
		wantErr bool
	}{
		{name: "default", want: 2 * time.Minute},
		{name: "override", args: []string{"-query-backend.async-query-timeout=10m"}, want: 10 * time.Minute},
		{name: "fallback", args: []string{"-query-backend.async-query-timeout=0"}},
		{name: "negative", args: []string{"-query-backend.async-query-timeout=-1s"}, want: -time.Second, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			flags := flag.NewFlagSet("", flag.ContinueOnError)
			cfg.RegisterFlags(flags)
			require.NoError(t, flags.Parse(tc.args))
			require.Equal(t, tc.want, cfg.AsyncQueryTimeout)
			if tc.wantErr {
				require.ErrorContains(t, cfg.Validate(), "async-query-timeout")
			} else {
				require.NoError(t, cfg.Validate())
			}
		})
	}
}

func TestConfig_DisableClientRateLimitRetries(t *testing.T) {
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("", flag.PanicOnError))
	require.NoError(t, cfg.Validate())

	cfg.GRPCClientConfig.BackoffOnRatelimits = true
	cfg.DisableClientRateLimitRetries(log.NewNopLogger())
	require.False(t, cfg.GRPCClientConfig.BackoffOnRatelimits)
}

func TestQueryBackend_MergeCriticalPathStats(t *testing.T) {
	for _, collectDiagnostics := range []bool{false, true} {
		name := "without diagnostics"
		if collectDiagnostics {
			name = "with diagnostics"
		}
		t.Run(name, func(t *testing.T) {
			// Both RPCs start before either responds. The slower child has
			// less processing but more backoff and unaccounted time.
			started := make(chan struct{}, 2)
			release := make(chan struct{})
			handler := &testQueryHandler{invoke: func(ctx context.Context, req *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
				started <- struct{}{}
				<-release
				stats := &queryv1.ExecutionStats{
					BytesFetched:          100,
					ProcessingDurationNs:  int64(20 * time.Millisecond),
					BackoffDurationNs:     int64(5 * time.Millisecond),
					UnaccountedDurationNs: int64(5 * time.Millisecond),
				}
				duration := 30 * time.Millisecond
				if req.QueryPlan.Root.Blocks[0].Id == "slow" {
					stats = &queryv1.ExecutionStats{
						BytesFetched:          200,
						ProcessingDurationNs:  int64(10 * time.Millisecond),
						BackoffDurationNs:     int64(70 * time.Millisecond),
						UnaccountedDurationNs: int64(20 * time.Millisecond),
					}
					duration = 100 * time.Millisecond
				}
				time.Sleep(duration)
				return &queryv1.InvokeResponse{Diagnostics: &queryv1.Diagnostics{
					ExecutionNode: &queryv1.ExecutionNode{Stats: stats},
				}}, nil
			}}
			q, err := New(Config{}, log.NewNopLogger(), nil, handler, nil)
			require.NoError(t, err)
			go func() {
				<-started
				<-started
				close(release)
			}()
			start := time.Now()
			resp, err := q.Invoke(t.Context(), &queryv1.InvokeRequest{
				Options: &queryv1.InvokeOptions{CollectDiagnostics: collectDiagnostics},
				QueryPlan: &queryv1.QueryPlan{Root: &queryv1.QueryNode{
					Type: queryv1.QueryNode_MERGE,
					Children: []*queryv1.QueryNode{
						{Type: queryv1.QueryNode_READ, Blocks: []*metastorev1.BlockMeta{{Id: "fast"}}},
						{Type: queryv1.QueryNode_READ, Blocks: []*metastorev1.BlockMeta{{Id: "slow"}}},
					},
				}},
			})
			elapsed := time.Since(start)
			require.NoError(t, err)
			node := resp.GetDiagnostics().GetExecutionNode()
			stats := node.GetStats()
			require.NotNil(t, stats)
			require.Equal(t, uint64(300), stats.BytesFetched)
			require.Equal(t, int64(70*time.Millisecond), stats.BackoffDurationNs)
			require.GreaterOrEqual(t, stats.UnaccountedDurationNs, int64(20*time.Millisecond))
			require.GreaterOrEqual(t, stats.ProcessingDurationNs, int64(10*time.Millisecond))
			total := stats.ProcessingDurationNs + stats.BackoffDurationNs + stats.UnaccountedDurationNs
			require.InDelta(t, elapsed.Nanoseconds(), total, float64(20*time.Millisecond))
			if collectDiagnostics {
				require.Len(t, node.Children, 2)
			} else {
				require.Empty(t, node.Children)
			}
		})
	}
}

func TestQueryBackend_MergeMaxConcurrency(t *testing.T) {
	// 27 reads of one block each under three levels of merge nodes with three
	// children each.
	const reads = 27
	for _, tc := range []struct {
		maxConcurrency int32
		wantPeak       int
	}{
		{maxConcurrency: 0, wantPeak: reads},
		{maxConcurrency: 1, wantPeak: 1},
		{maxConcurrency: 4, wantPeak: 4},
		{maxConcurrency: 10, wantPeak: 10},
		{maxConcurrency: 100, wantPeak: reads},
	} {
		t.Run(fmt.Sprintf("max concurrency %d", tc.maxConcurrency), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				blocks := make([]*metastorev1.BlockMeta, reads)
				want := make([]string, reads)
				for i := range blocks {
					want[i] = fmt.Sprintf("block-%02d", i)
					blocks[i] = &metastorev1.BlockMeta{Id: want[i]}
				}

				var mu sync.Mutex
				var inflight, peak int
				reader := &testQueryHandler{invoke: func(_ context.Context, req *queryv1.InvokeRequest) (*queryv1.InvokeResponse, error) {
					mu.Lock()
					inflight++
					peak = max(peak, inflight)
					mu.Unlock()
					// Every read that is allowed to start does so before the fake clock advances.
					time.Sleep(time.Millisecond)
					mu.Lock()
					inflight--
					mu.Unlock()
					return &queryv1.InvokeResponse{Reports: []*queryv1.Report{{
						ReportType: queryv1.ReportType_REPORT_LABEL_NAMES,
						LabelNames: &queryv1.LabelNamesReport{LabelNames: []string{req.QueryPlan.Root.Blocks[0].Id}},
					}}}, nil
				}}
				client := &testQueryHandler{}
				q, err := New(Config{}, log.NewNopLogger(), nil, client, reader)
				require.NoError(t, err)
				client.invoke = q.Invoke

				resp, err := q.Invoke(t.Context(), &queryv1.InvokeRequest{
					QueryPlan: queryplan.Build(blocks, 1, 3),
					Options:   &queryv1.InvokeOptions{MaxConcurrency: tc.maxConcurrency},
				})
				require.NoError(t, err)
				require.Equal(t, tc.wantPeak, peak)
				require.Len(t, resp.Reports, 1)
				require.Equal(t, want, resp.Reports[0].LabelNames.LabelNames)
			})
		})
	}
}
