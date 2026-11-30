package block

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
	thanos "github.com/thanos-io/objstore"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/testutil"
	phlareparquet "github.com/grafana/pyroscope/v2/pkg/parquet"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/symdb"
)

type rangeCountingBucket struct {
	thanos.Bucket
	requests int
}

func (b *rangeCountingBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	b.requests++
	return b.Bucket.GetRange(ctx, name, off, length)
}

func TestSectionSizesWithTailMetadata(t *testing.T) {
	for _, toc := range [][]uint64{{100, 300, 500}, {100, 300, 500, 1100}, {100, 300, 500, 1100, 80, 50}} {
		ds := &Dataset{meta: &metastorev1.Dataset{TableOfContents: toc, Size: 1000}}
		require.Equal(t, int64(200), ds.sectionSize(SectionProfiles))
		require.Equal(t, int64(200), ds.sectionSize(SectionTSDB))
		require.Equal(t, int64(600), ds.sectionSize(SectionSymbols))
		// Reproduce the pre-extension reader verbatim: it uses the next TOC
		// entry as the boundary unless this is the final entry. The explicit
		// dataset-end entry must keep all three section sizes unchanged.
		for idx, section := range []Section{SectionProfiles, SectionTSDB, SectionSymbols} {
			off := toc[idx]
			var next uint64
			if idx == len(toc)-1 {
				next = toc[0] + ds.meta.Size
			} else {
				next = toc[idx+1]
			}
			require.Equal(t, ds.sectionSize(section), int64(next-off), "legacy reader section %d, TOC %v", idx, toc)
		}
		require.Equal(t, DatasetWeight{ProfilesBytes: 200, TSDBBytes: 200, SymbolsBytes: 600}, WeightOf(ds.meta))
	}
	ds := &Dataset{meta: &metastorev1.Dataset{Format: uint32(DatasetFormat1), TableOfContents: []uint64{100}, Size: 1000}}
	require.Equal(t, int64(1000), ds.sectionSize(SectionDatasetIndex))
	require.Equal(t, int64(1000), ds.sectionSize(SectionTSDB))
}

func TestExactSymbolsTableOfContents(t *testing.T) {
	ctx := context.Background()
	data, err := os.ReadFile("../phlaredb/symdb/testdata/symbols/v3/" + symdb.DefaultFileName)
	require.NoError(t, err)
	indexOffset, err := symdb.IndexOffset(data)
	require.NoError(t, err)
	bucket, _ := testutil.NewFilesystemBucket(t, ctx, t.TempDir())
	payload := append(make([]byte, 17), data...)
	require.NoError(t, bucket.Upload(ctx, "symbols", bytes.NewReader(payload)))
	counter := &rangeCountingBucket{Bucket: bucket}
	ds := &Dataset{
		meta: &metastorev1.Dataset{TableOfContents: []uint64{17, 17, 17, uint64(len(payload)), 0, indexOffset}, Size: uint64(len(data))},
		obj:  &Object{storage: objstore.NewBucket(counter), path: "symbols"},
	}
	require.NoError(t, openSymbols(ctx, ds))
	require.Equal(t, 1, counter.requests)
}

func TestExactParquetFooter(t *testing.T) {
	ctx := context.Background()
	bucket, _ := testutil.NewFilesystemBucket(t, ctx, t.TempDir())
	var data bytes.Buffer
	createParquetTestFile(t, &data, 10000)
	f, err := parquet.OpenFile(bytes.NewReader(data.Bytes()), int64(data.Len()))
	require.NoError(t, err)
	size, err := phlareparquet.FooterSize(f)
	require.NoError(t, err)
	require.Greater(t, size, uint64(footerSize(data.Bytes()))) // Includes both page indexes.
	payload := append(bytes.Repeat([]byte{0}, 23), data.Bytes()...)
	require.NoError(t, bucket.Upload(ctx, "profiles", bytes.NewReader(payload)))
	counter := &rangeCountingBucket{Bucket: bucket}
	ds := &Dataset{
		meta: &metastorev1.Dataset{TableOfContents: []uint64{23, uint64(len(payload)), uint64(len(payload)), uint64(len(payload)), size, 0}, Size: uint64(data.Len())},
		obj:  &Object{storage: objstore.NewBucket(counter), path: "profiles"},
	}
	require.NoError(t, openProfileTable(ctx, ds))
	p := ds.profiles
	defer p.Close()
	require.Equal(t, 1, counter.requests)
	validateColumnIndex(t, p.File, 10000)
	require.Equal(t, 1, counter.requests)
}
