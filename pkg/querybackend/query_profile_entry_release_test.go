package querybackend

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/providers/memory"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/tsdb/index"
)

func TestResolveProfileSeriesIndexLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), index.IndexFilename)
	w, err := index.NewWriter(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, w.AddSymbol("api"))
	require.NoError(t, w.AddSymbol("service_name"))
	want := phlaremodel.LabelsFromStrings("service_name", "api")
	require.NoError(t, w.AddSeries(0, want, 1, index.ChunkMeta{SeriesIndex: 7, MaxTime: 1}))
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	t.Run("labels do not alias index storage", func(t *testing.T) {
		backing := bytes.Clone(data)
		reader, err := index.NewReader(index.RealByteSlice(backing))
		require.NoError(t, err)
		all, err := getSeries(reader, nil, withAllLabels())
		require.NoError(t, err)
		grouped, err := getSeries(reader, nil, withGroupByLabels("service_name"))
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		clear(backing)
		require.Equal(t, want, all[7].labels)
		require.Equal(t, want, grouped[7].labels)
	})

	for _, tc := range []struct {
		name    string
		queries int
	}{{"single query releases index", 1}, {"multiple queries retain index", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := memory.NewInMemBucket()
			size := uint64(len(data))
			md := &metastorev1.BlockMeta{Id: "test", Size: size, StringTable: []string{""}}
			require.NoError(t, bucket.Upload(t.Context(), block.ObjectPath(md), bytes.NewReader(data)))
			obj := block.NewObject(objstore.NewBucket(bucket), md, block.WithObjectMaxSizeLoadInMemory(0))
			ds := block.NewDataset(&metastorev1.Dataset{Size: size, TableOfContents: []uint64{0, 0, size}}, obj)
			block.WithDatasetMaxSizeLoadInMemory(0)(ds)
			require.NoError(t, ds.Open(t.Context(), block.SectionTSDB))
			t.Cleanup(func() { require.NoError(t, ds.Close()) })
			q := &queryContext{ds: ds, blockContext: &blockContext{req: &request{src: &queryv1.InvokeRequest{Query: make([]*queryv1.Query, tc.queries)}}}}
			got, err := q.resolveProfileSeries(nil, withAllLabels())
			require.NoError(t, err)
			require.Equal(t, want, got[7].labels)
			if tc.queries == 1 {
				require.PanicsWithValue(t, "bug: dataset TSDB index is not open or has been released", func() {
					ds.Index()
				})
			} else {
				require.NotNil(t, ds.Index())
				again, err := q.resolveProfileSeries(nil, withAllLabels())
				require.NoError(t, err)
				require.Equal(t, got, again)
			}
		})
	}
}
