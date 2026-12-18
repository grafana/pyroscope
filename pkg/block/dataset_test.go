package block

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	thanosobjstore "github.com/thanos-io/objstore"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/providers/memory"
	"github.com/grafana/pyroscope/v2/pkg/util/bufferpool"
)

func TestDatasetReleaseIndexIdempotent(t *testing.T) {
	ds := &Dataset{tsdb: &tsdbBuffer{buf: bufferpool.GetBuffer(1024)}}
	require.NoError(t, ds.ReleaseIndex())
	require.Nil(t, ds.tsdb)
	require.NoError(t, ds.ReleaseIndex())
}

func TestDatasetOpenTSDBErrorLeavesNilTSDB(t *testing.T) {
	bucket := memory.NewInMemBucket()
	data := []byte("corrupt")
	size := uint64(len(data))
	md := &metastorev1.BlockMeta{Id: "test", Size: size, StringTable: []string{""}}
	require.NoError(t, bucket.Upload(t.Context(), ObjectPath(md), bytes.NewReader(data)))

	obj := NewObject(objstore.NewBucket(bucket), md, WithObjectMaxSizeLoadInMemory(0))
	ds := NewDataset(&metastorev1.Dataset{Size: size, TableOfContents: []uint64{0, 0, size}}, obj)
	WithDatasetMaxSizeLoadInMemory(0)(ds)

	require.Error(t, ds.Open(t.Context(), SectionTSDB))
	require.Nil(t, ds.tsdb)
	require.PanicsWithValue(t, "bug: dataset TSDB index is not open or has been released", func() {
		ds.Index()
	})
}

func TestCoalescedDatasetsCloseBufferedObject(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewBucket(thanosobjstore.NewInMemBucket())
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	md := &metastorev1.BlockMeta{
		Id:          "01J000000000000000000000A1",
		Size:        128,
		StringTable: []string{"tenant"},
		Datasets: []*metastorev1.Dataset{
			{Size: 64, TableOfContents: []uint64{0, 16, 32}},
			{Size: 64, TableOfContents: []uint64{64, 80, 96}},
		},
	}
	require.NoError(t, bucket.Upload(ctx, ObjectPath(md), bytes.NewReader(make([]byte, md.Size))))
	obj := NewObject(bucket, md)
	datasets := NewCoalescedDatasets(md.Datasets, obj, []Section{SectionProfiles})
	require.NotNil(t, datasets[0].region)
	require.Same(t, datasets[0].region, datasets[1].region)

	// No section decoding is needed to exercise region ownership. Opening
	// the small object buffers it, so neither dataset acquires its region.
	for _, ds := range datasets {
		require.NoError(t, ds.Open(ctx))
		require.NotNil(t, obj.buf)
	}
	for _, ds := range datasets {
		require.NotPanics(t, func() { require.NoError(t, ds.Close()) })
	}
	require.Nil(t, obj.buf)
}

func TestCoalescedDatasetGroupsSequentialLifecycle(t *testing.T) {
	ctx := context.Background()
	mem := thanosobjstore.NewInMemBucket()
	counting := &countingBucket{Bucket: mem}
	bucket := &objstore.ReaderAtBucket{Bucket: counting}
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })

	// Object size > DefaultObjectSizeLoadInMemory (1 MiB) so Object.Open doesn't
	// load the entire object, while two small datasets share one region.
	md := &metastorev1.BlockMeta{
		Id:          "01J000000000000000000000A2",
		Size:        2 << 20,
		StringTable: []string{"tenant", "svc-a", "svc-b"},
		Datasets: []*metastorev1.Dataset{
			{Tenant: 0, Name: 1, Size: 1024, TableOfContents: []uint64{0, 512, 768}},
			{Tenant: 0, Name: 2, Size: 1024, TableOfContents: []uint64{1024, 1536, 1792}},
		},
	}
	require.NoError(t, mem.Upload(ctx, ObjectPath(md), bytes.NewReader(make([]byte, md.Size))))
	obj := NewObject(bucket, md)
	groups := NewCoalescedDatasetGroups(md.Datasets, obj, []Section{SectionProfiles})
	require.Len(t, groups, 1)
	require.Len(t, groups[0], 2)
	reg := groups[0][0].region
	require.NotNil(t, reg)

	counting.getRanges.Store(0)
	release, err := groups[0][0].AcquireSharedRegion(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), counting.getRanges.Load())
	require.NotNil(t, reg.buf)

	// Sequential Open/Close of each dataset in the group reuses the pinned region
	// without re-fetching and releases individual dataset state immediately.
	for _, ds := range groups[0] {
		require.NoError(t, ds.Open(ctx))
		require.NoError(t, ds.Close())
	}
	require.Equal(t, int64(1), counting.getRanges.Load())
	require.NotNil(t, reg.buf)

	release()
	require.Nil(t, reg.buf)
}
