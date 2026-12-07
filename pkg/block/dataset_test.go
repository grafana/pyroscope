package block

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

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
