package querybackend

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	"github.com/grafana/pyroscope/v2/pkg/block/metadata"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/providers/memory"
	"github.com/grafana/pyroscope/v2/pkg/test"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

const cpuProfileType = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"

func TestBlockContext_LookupDatasetsInMetadata_SharedSegment(t *testing.T) {
	ctx := context.Background()
	bucket := memory.NewInMemBucket()
	footer := uploadSharedSegment(t, bucket)

	for _, tc := range []struct {
		name       string
		query      queryv1.QueryType
		tenants    []string
		start, end int64
		expected   []string
	}{
		{
			name:     "single tenant",
			query:    queryv1.QueryType_QUERY_TREE,
			tenants:  []string{"tenant-b"},
			end:      5000,
			expected: []string{"tenant-b/shared"},
		},
		{
			name:     "federated",
			query:    queryv1.QueryType_QUERY_TREE,
			tenants:  []string{"tenant-a", "tenant-b"},
			end:      5000,
			expected: []string{"tenant-a/shared", "tenant-b/shared"},
		},
		{
			name:     "federated, partial time range",
			query:    queryv1.QueryType_QUERY_TREE,
			tenants:  []string{"tenant-a", "tenant-b"},
			start:    2500,
			end:      5000,
			expected: []string{"tenant-b/shared"},
		},
		{
			name:     "index-only query",
			query:    queryv1.QueryType_QUERY_LABEL_NAMES,
			tenants:  []string{"tenant-b"},
			end:      5000,
			expected: []string{"tenant-b/shared"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := queryMetadataResponse(footer, tc.tenants...)
			require.NotEqual(t, slices.Index(footer.StringTable, "tenant-b"), slices.Index(meta.StringTable, "tenant-b"))

			b := &blockContext{
				ctx: ctx,
				req: &request{
					src: &queryv1.InvokeRequest{
						StartTime: tc.start,
						EndTime:   tc.end,
						Query:     []*queryv1.Query{{QueryType: tc.query}},
					},
					matchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, phlaremodel.LabelNameServiceName, "shared"),
						labels.MustNewMatcher(labels.MatchEqual, phlaremodel.LabelNameProfileType, cpuProfileType),
					},
				},
				obj:                       block.NewObject(&objstore.ReaderAtBucket{Bucket: bucket}, meta),
				datasetLookupFromMetadata: true,
			}
			indices := b.datasetIndices()
			require.Len(t, indices, len(tc.tenants))
			require.NoError(t, b.lookupDatasets(indices))

			md := b.obj.Metadata()
			actual := make([]string, len(md.Datasets))
			for i, ds := range md.Datasets {
				actual[i] = md.StringTable[ds.Tenant] + "/" + md.StringTable[ds.Name]
			}
			require.Equal(t, tc.expected, actual)
		})
	}
}

func uploadSharedSegment(t *testing.T, bucket *memory.InMemBucket) *metastorev1.BlockMeta {
	st := metadata.NewStringTable()
	md := &metastorev1.BlockMeta{
		FormatVersion: 1,
		Id:            test.ULID("2024-01-01T10:00:00Z"),
		Shard:         1,
		CreatedBy:     st.Put("segment-writer-0"),
	}
	for _, d := range []struct {
		tenant, service  string
		minTime, maxTime int64
	}{
		{"tenant-a", "only-a", 1000, 4000},
		{"tenant-a", "shared", 1000, 2000},
		{"tenant-a", "", 1000, 4000},
		{"tenant-b", "shared", 3000, 4000},
		{"tenant-b", "", 3000, 4000},
		{"tenant-c", "shared", 1000, 4000},
		{"tenant-c", "", 1000, 4000},
	} {
		ds := &metastorev1.Dataset{
			Tenant:  st.Put(d.tenant),
			Name:    st.Put(d.service),
			MinTime: d.minTime,
			MaxTime: d.maxTime,
		}
		if d.service == "" {
			ds.Format = uint32(block.DatasetFormat1)
			ds.Labels = metadata.NewLabelBuilder(st).
				WithLabelSet(metadata.LabelNameTenantDataset, metadata.LabelValueDatasetTSDBIndex).
				Build()
		} else {
			ds.Labels = metadata.NewLabelBuilder(st).
				WithLabelSet(phlaremodel.LabelNameServiceName, d.service, phlaremodel.LabelNameProfileType, cpuProfileType).
				Build()
		}
		md.Datasets = append(md.Datasets, ds)
	}
	md.StringTable = st.Strings

	var buf bytes.Buffer
	buf.WriteString("datasets")
	md.MetadataOffset = uint64(buf.Len())
	require.NoError(t, metadata.Encode(&buf, md))
	md.Size = uint64(buf.Len())
	require.NoError(t, bucket.Upload(context.Background(), block.ObjectPath(md), bytes.NewReader(buf.Bytes())))
	return md
}

func queryMetadataResponse(footer *metastorev1.BlockMeta, tenants ...string) *metastorev1.BlockMeta {
	shard := metadata.NewStringTable()
	stored := footer.CloneVT()
	shard.Import(stored)
	resp := &metastorev1.BlockMeta{
		FormatVersion:   stored.FormatVersion,
		Id:              stored.Id,
		Tenant:          stored.Tenant,
		Shard:           stored.Shard,
		CompactionLevel: stored.CompactionLevel,
		MinTime:         stored.MinTime,
		MaxTime:         stored.MaxTime,
		CreatedBy:       stored.CreatedBy,
		MetadataOffset:  stored.MetadataOffset,
		Size:            stored.Size,
	}
	for _, ds := range stored.Datasets {
		if block.DatasetFormat(ds.Format) == block.DatasetFormat1 && slices.Contains(tenants, shard.Lookup(ds.Tenant)) {
			resp.Datasets = append(resp.Datasets, ds)
		}
	}
	shard.Export(resp)
	return resp
}

type peakConcurrencyBucket struct {
	*memory.InMemBucket
	inFlight atomic.Int64
	peak     atomic.Int64
	gate     chan struct{}
	entered  atomic.Int64
	reached  chan struct{}
	once     sync.Once
}

func (b *peakConcurrencyBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	cur := b.inFlight.Add(1)
	for {
		prev := b.peak.Load()
		if cur <= prev || b.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	if b.entered.Add(1) >= maxDatasetConcurrency {
		b.once.Do(func() { close(b.reached) })
	}
	select {
	case <-b.gate:
	case <-ctx.Done():
		b.inFlight.Add(-1)
		return nil, ctx.Err()
	}
	rc, err := b.InMemBucket.GetRange(ctx, name, off, length)
	b.inFlight.Add(-1)
	return rc, err
}

func TestInvokeCapsDatasetConcurrencyAcrossBlocks(t *testing.T) {
	rawBucket := memory.NewInMemBucket()
	var sampleData []byte
	var sampleMeta metastorev1.BlockMeta
	err := filepath.WalkDir("testdata/samples", func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() || len(sampleData) > 0 {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := metadata.Decode(data, &sampleMeta); err != nil {
			return err
		}
		sampleMeta.Size = uint64(len(data))
		sampleData = data
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, sampleData)

	// Replicate the block under 16 distinct ULIDs so a single Invoke spans 16 blocks
	// (> maxDatasetConcurrency = 8) while sharing the gated bucket.
	const numBlocks = 16
	blocks := make([]*metastorev1.BlockMeta, 0, numBlocks)
	var tenants []string
	for i := range numBlocks {
		md := sampleMeta.CloneVT()
		md.Id = test.ULID(time.Date(2024, 1, 1, 10, i, 0, 0, time.UTC).Format(time.RFC3339))
		require.NoError(t, rawBucket.Upload(context.Background(), block.ObjectPath(md), bytes.NewReader(sampleData)))
		blocks = append(blocks, md)
		if i == 0 {
			for _, d := range md.Datasets {
				tenants = append(tenants, md.StringTable[d.Tenant])
			}
		}
	}
	sanitizeMetadata(blocks)

	gated := &peakConcurrencyBucket{
		InMemBucket: rawBucket,
		gate:        make(chan struct{}),
		reached:     make(chan struct{}),
	}
	reader := NewBlockReader(
		test.NewTestingLogger(t),
		&objstore.ReaderAtBucket{Bucket: gated},
		nil,
		validation.MockDefaultOverrides(),
	)

	req := &queryv1.InvokeRequest{
		StartTime:     0,
		EndTime:       time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(),
		LabelSelector: "{}",
		QueryPlan:     &queryv1.QueryPlan{Root: &queryv1.QueryNode{Type: queryv1.QueryNode_READ, Blocks: blocks}},
		Query: []*queryv1.Query{{
			QueryType:  queryv1.QueryType_QUERY_LABEL_NAMES,
			LabelNames: &queryv1.LabelNamesQuery{},
		}},
		Tenant: tenants,
	}

	done := make(chan error, 1)
	go func() {
		_, invokeErr := reader.Invoke(context.Background(), req)
		done <- invokeErr
	}()

	select {
	case <-gated.reached:
	case <-time.After(5 * time.Second):
		close(gated.gate)
		t.Fatal("timed out waiting for maxDatasetConcurrency concurrent reads")
	}

	// Give any extra unthrottled block goroutines a chance to hit GetRange if broken.
	time.Sleep(25 * time.Millisecond)
	require.LessOrEqual(t, gated.peak.Load(), int64(maxDatasetConcurrency))

	close(gated.gate)
	require.NoError(t, <-done)
	require.LessOrEqual(t, gated.peak.Load(), int64(maxDatasetConcurrency))
}
