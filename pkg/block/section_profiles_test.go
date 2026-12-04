package block

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
	thanosobjstore "github.com/thanos-io/objstore"

	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/testutil"
)

func TestProfileRowIteratorSnapshotsLabels(t *testing.T) {
	var it profileRowIterator
	labels := phlaremodel.LabelsFromStrings("service_name", "original")
	first := it.snapshotLabels(labels)
	view := (ProfileEntry{labels: first}).View()
	w := NewDatasetIndexWriter()
	t.Cleanup(w.Close)
	w.addSeries(0, first, 1)

	// Reusing decoded labels and advancing series must not mutate retained
	// dataset-index labels or observer views.
	labels[0].Value = "next"
	second := it.snapshotLabels(labels)
	require.Equal(t, "original", first[0].value)
	require.Equal(t, "original", view.Labels.Get("service_name"))
	require.Equal(t, "original", w.series[0].labels[0].value)
	require.Equal(t, "next", second[0].value)
	require.NotSame(t, &first[0], &second[0])
	// A snapshot must not share an oversized accumulator backing array.
	require.Equal(t, len(first), cap(first))
	require.Equal(t, len(second), cap(second))
}

// BenchmarkProfileRowIteratorSnapshotLabels models merging overlapping series:
// every input snapshots its labels, but the output index retains only one
// snapshot per unique series. Keep the iterators alive through the merge, as
// the real merge tree does. In particular, do not benchmark repeated calls on
// one iterator across b.Loop iterations: that makes the old accumulator grow
// without bound rather than modeling independent compaction jobs.
func BenchmarkProfileRowIteratorSnapshotLabels(b *testing.B) {
	const seriesPerInput = 1000
	series := benchSeries(seriesPerInput)
	for _, inputs := range []int{1, 10} {
		b.Run("inputs="+strconv.Itoa(inputs), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				iterators := make([]profileRowIterator, inputs)
				retained := make([]immutableLabels, seriesPerInput)
				for s, labels := range series {
					for i := range iterators {
						snapshot := iterators[i].snapshotLabels(labels)
						iterators[i].currentRow.labels = snapshot
						if i == 0 {
							retained[s] = snapshot
						}
					}
				}
				runtime.KeepAlive(retained)
				runtime.KeepAlive(iterators)
			}
		})
	}
}

func createParquetFile[T any](t testing.TB, f io.Writer, rows []T, rowGroups int) {
	perRG := len(rows) / rowGroups

	w := parquet.NewGenericWriter[T](f)
	for i := 0; i < (rowGroups - 1); i++ {
		_, err := w.Write(rows[0:perRG])
		require.NoError(t, err)
		require.NoError(t, w.Flush())
		rows = rows[perRG:]
	}

	_, err := w.Write(rows)
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	require.NoError(t, w.Close())
}

func createParquetTestFile(t testing.TB, f io.Writer, count int) {
	type T struct{ A int }

	rows := []T{}
	for i := 0; i < count; i++ {
		rows = append(rows, T{i})
	}

	createParquetFile(t, f, rows, 4)
}

func validateColumnIndex(t *testing.T, pf *parquet.File, count int) {
	rgs := pf.RowGroups()
	require.Equal(t, 4, len(rgs))

	// check last row groups column index
	ci, err := rgs[3].ColumnChunks()[0].ColumnIndex()
	require.NoError(t, err)

	pages := ci.NumPages()
	require.Equal(t, int64(count-1), ci.MaxValue(pages-1).Int64())
}

func Test_openParquetFile(t *testing.T) {
	path := "test.parquet"
	ctx := context.Background()
	bucket, _ := testutil.NewFilesystemBucket(t, ctx, t.TempDir())

	buf := bytes.NewBuffer(nil)
	count := 100
	createParquetTestFile(t, buf, count)

	actualFooterSize := footerSize(buf.Bytes())

	err := bucket.Upload(ctx, path, bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)

	pathOffset := "test.offset.parquet"
	require.NoError(t, bucket.Upload(ctx, pathOffset, bytes.NewReader(append(bytes.Repeat([]byte{0xab}, 16), buf.Bytes()...))))

	opts := []parquet.FileOption{
		parquet.SkipBloomFilters(true),
	}

	t.Run("withFooterSizeSmallerThanEstimate", func(t *testing.T) {
		pf, err := openParquetFile(ctx, bucket, path, 0, int64(buf.Len()), actualFooterSize*2, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })

		validateColumnIndex(t, pf.File, count)
	})

	t.Run("withFooterSizeExactEstimate", func(t *testing.T) {
		pf, err := openParquetFile(ctx, bucket, path, 0, int64(buf.Len()), actualFooterSize, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })

		validateColumnIndex(t, pf.File, count)
	})
	t.Run("withFooterSizeSmallerEstimate", func(t *testing.T) {
		pf, err := openParquetFile(ctx, bucket, path, 0, int64(buf.Len()), 200, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })

		validateColumnIndex(t, pf.File, count)
	})
	t.Run("withFooterSizeVerySmall", func(t *testing.T) {
		pf, err := openParquetFile(ctx, bucket, path, 0, int64(buf.Len()), 1, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })

		validateColumnIndex(t, pf.File, count)
	})

	t.Run("withOffsetAndFooterSmallerThanEstimate", func(t *testing.T) {
		pf, err := openParquetFile(ctx, bucket, pathOffset, 16, int64(buf.Len()), actualFooterSize*2, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })
		validateColumnIndex(t, pf.File, count)
	})

}

type countingBucket struct {
	thanosobjstore.Bucket
	getRanges  atomic.Int64
	rangeBytes atomic.Int64
}

func (c *countingBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	c.getRanges.Add(1)
	c.rangeBytes.Add(length)
	return c.Bucket.GetRange(ctx, name, off, length)
}

func TestParquetFile_PrefetchColumnsCoalescesReads(t *testing.T) {
	type multiColRow struct {
		A int64
		B int64
		C string
		D int64
	}
	ctx := context.Background()
	mem := thanosobjstore.NewInMemBucket()
	counting := &countingBucket{Bucket: mem}
	bucket := &objstore.ReaderAtBucket{Bucket: counting}

	var buf bytes.Buffer
	rows := make([]multiColRow, 400)
	for i := range rows {
		rows[i] = multiColRow{A: int64(i), B: int64(i * 10), C: "unused-payload", D: int64(i * 100)}
	}
	createParquetFile(t, &buf, rows, 4)

	const path = "multi.parquet"
	require.NoError(t, mem.Upload(ctx, path, bytes.NewReader(buf.Bytes())))

	counting.getRanges.Store(0)
	pf, err := openParquetFileWithCoalescer(
		ctx,
		bucket, path, 0, int64(buf.Len()), estimateFooterSize(int64(buf.Len())),
		parquet.SkipBloomFilters(true),
		parquet.FileReadMode(parquet.ReadModeSync),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pf.Close() })
	// Footer + ColumnIndex + OffsetIndex all fit in the single tail prefetch.
	require.Equal(t, int64(1), counting.getRanges.Load())

	// Prefetch columns 0, 1, and 3 across row groups 1 and 2; because the file is small,
	// all 6 column chunks coalesce into a single GetRange call.
	counting.getRanges.Store(0)
	require.NoError(t, pf.PrefetchColumns(ctx, []int{1, 2}, []int{0, 1, 3}))
	require.Equal(t, int64(1), counting.getRanges.Load())

	// Read columns in reverse offset order (3 -> 1 -> 0) to verify reading a
	// higher-offset column first never prematurely evicts earlier-offset columns
	// within the same coalesced span.
	counting.getRanges.Store(0)
	valBuf := make([]parquet.Value, 128)
	for _, rgIdx := range []int{1, 2} {
		chunks := pf.RowGroups()[rgIdx].ColumnChunks()
		for _, colIdx := range []int{3, 1, 0} {
			pages := chunks[colIdx].Pages()
			for {
				pg, pErr := pages.ReadPage()
				if pErr == io.EOF {
					break
				}
				require.NoError(t, pErr)
				vr := pg.Values()
				for {
					n, vErr := vr.ReadValues(valBuf)
					if n > 0 && vErr == io.EOF {
						parquet.Release(pg)
						break
					}
					if vErr == io.EOF {
						parquet.Release(pg)
						break
					}
					require.NoError(t, vErr)
				}
			}
			require.NoError(t, pages.Close())
		}
	}
	require.Equal(t, int64(0), counting.getRanges.Load())

	// Once all prefetched chunks inside the span have been read to their end offset,
	// the span's buffer must be eagerly evicted and returned to bufferpool before pf.Close().
	for _, sp := range pf.coalescer.spans {
		sp.mu.Lock()
		evicted := sp.evicted
		bufNil := sp.buf == nil
		sp.mu.Unlock()
		require.True(t, evicted)
		require.True(t, bufNil)
	}
}

func TestParquetFile_SlidingWindowLimitsConcurrentSpans(t *testing.T) {
	type fatRow struct {
		A int64
		B []byte
	}
	ctx := context.Background()
	mem := thanosobjstore.NewInMemBucket()
	counting := &countingBucket{Bucket: mem}
	bucket := &objstore.ReaderAtBucket{Bucket: counting}

	// Build 6 row groups where column B (~300 KiB/RG) is NOT prefetched, creating
	// > parquetCoalesceMaxGap (256 KiB) gaps between each row group's column A so
	// every row group forms its own separate span (6 spans total) while only
	// parquetPrefetchWindow (2) spans are prefetched initially.
	var buf bytes.Buffer
	const totalRows = 60
	rows := make([]fatRow, totalRows)
	for i := range rows {
		payload := make([]byte, 32<<10) // 10 rows * 32 KiB = 320 KiB > 256 KiB gap per RG
		for j := range payload {
			payload[j] = byte((i*131 + j*17) ^ (j >> 3))
		}
		rows[i] = fatRow{A: int64(i), B: payload}
	}
	createParquetFile(t, &buf, rows, 6)

	const path = "sliding.parquet"
	require.NoError(t, mem.Upload(ctx, path, bytes.NewReader(buf.Bytes())))

	pf, err := openParquetFileWithCoalescer(
		ctx,
		bucket, path, 0, int64(buf.Len()), estimateFooterSize(int64(buf.Len())),
		parquet.SkipBloomFilters(true),
		parquet.FileReadMode(parquet.ReadModeSync),
		parquet.ReadBufferSize(4<<10),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pf.Close() })

	require.NoError(t, pf.PrefetchColumns(ctx, []int{0, 1, 2, 3, 4, 5}, []int{0}))
	require.Equal(t, 6, len(pf.coalescer.spans))

	// Spans beyond parquetPrefetchWindow must not be fetched yet.
	for i := parquetPrefetchWindow; i < len(pf.coalescer.spans); i++ {
		sp := pf.coalescer.spans[i]
		sp.mu.Lock()
		hasBuf := sp.buf != nil
		sp.mu.Unlock()
		require.False(t, hasBuf, "span %d should not be prefetched ahead of window", i)
	}

	// Consume column 0 across all 6 row groups sequentially and verify peak resident
	// spans stay bounded by the sliding window and all spans are evicted by the end.
	valBuf := make([]parquet.Value, 32)
	for rgIdx := 0; rgIdx < 6; rgIdx++ {
		chunks := pf.RowGroups()[rgIdx].ColumnChunks()
		pages := chunks[0].Pages()
		for {
			pg, pErr := pages.ReadPage()
			if pErr == io.EOF {
				break
			}
			require.NoError(t, pErr)
			vr := pg.Values()
			for {
				n, vErr := vr.ReadValues(valBuf)
				if (n > 0 && vErr == io.EOF) || vErr == io.EOF {
					parquet.Release(pg)
					break
				}
				require.NoError(t, vErr)
			}
		}
		require.NoError(t, pages.Close())

		resident := 0
		for _, sp := range pf.coalescer.spans {
			sp.mu.Lock()
			if sp.buf != nil {
				resident++
			}
			sp.mu.Unlock()
		}
		require.LessOrEqual(t, resident, parquetPrefetchWindow+1)
	}

	for i, sp := range pf.coalescer.spans {
		sp.mu.Lock()
		hasBuf := sp.buf != nil
		sp.mu.Unlock()
		require.False(t, hasBuf, "span %d should be evicted after consumption", i)
	}
}

func TestParquetFile_PrefetchColumnRowsPrunesPagesAndTilesOversizedChunks(t *testing.T) {
	type sampleRow struct {
		A []int64
		B []int64
	}
	ctx := context.Background()
	mem := thanosobjstore.NewInMemBucket()
	counting := &countingBucket{Bucket: mem}
	bucket := &objstore.ReaderAtBucket{Bucket: counting}

	// Single row group with > 6 MiB per column (~120 rows * 6,800 pseudo-random int64s,
	// plain/delta encoded without dictionary) and 64 KiB page size so each column has
	// many pages and exceeds parquetCoalesceMaxRange (4 MiB).
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[sampleRow](
		&buf,
		parquet.PageBufferSize(64<<10),
		parquet.Compression(&parquet.Uncompressed),
		parquet.NewSchema("sampleRow", parquet.Group{
			"A": parquet.Repeated(parquet.Encoded(parquet.Int(64), &parquet.DeltaBinaryPacked)),
			"B": parquet.Repeated(parquet.Encoded(parquet.Int(64), &parquet.DeltaBinaryPacked)),
		}),
	)
	const numRows = 120
	const valsPerRow = 6800
	rows := make([]sampleRow, numRows)
	state := uint64(0x9e3779b97f4a7c15)
	nextRand := func() int64 {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		return int64(state)
	}
	for i := range rows {
		a := make([]int64, valsPerRow)
		b := make([]int64, valsPerRow)
		for j := range a {
			a[j] = nextRand()
			b[j] = nextRand()
		}
		rows[i] = sampleRow{A: a, B: b}
		_, err := w.Write(rows[i : i+1])
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	const path = "row_pruned.parquet"
	require.NoError(t, mem.Upload(ctx, path, bytes.NewReader(buf.Bytes())))

	t.Run("PrefetchColumnRows reads only tail pages", func(t *testing.T) {
		pf, err := openParquetFileWithCoalescer(
			ctx,
			bucket, path, 0, int64(buf.Len()), estimateFooterSize(int64(buf.Len())),
			parquet.SkipBloomFilters(true),
			parquet.FileReadMode(parquet.ReadModeSync),
			parquet.ReadBufferSize(4<<10),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })

		require.Greater(t, pf.MaxColumnChunkCompressedBytes([]int{0}, []int{0, 1}), int64(parquetCoalesceMaxRange))

		counting.getRanges.Store(0)
		counting.rangeBytes.Store(0)

		// Select only the last 3 rows of the 120-row group.
		targetRows := []int64{117, 118, 119}
		require.NoError(t, pf.PrefetchColumnRows(ctx, targetRows, []int{0, 1}))
		prefetchedBytes := counting.rangeBytes.Load()
		require.Less(t, prefetchedBytes, int64(1<<20), "should only fetch tail pages, not whole >12 MiB chunks")

		// Reading the target rows via SeekToRow should hit the prefetched pages with 0 fallback GetRanges.
		counting.getRanges.Store(0)
		valBuf := make([]parquet.Value, 8)
		for _, colIdx := range []int{0, 1} {
			pages := pf.RowGroups()[0].ColumnChunks()[colIdx].Pages()
			for _, rn := range targetRows {
				require.NoError(t, pages.SeekToRow(rn))
				pg, pErr := pages.ReadPage()
				require.NoError(t, pErr)
				n, _ := pg.Values().ReadValues(valBuf)
				require.Equal(t, len(valBuf), n)
				if colIdx == 0 {
					require.Equal(t, rows[rn].A[0], valBuf[0].Int64())
				} else {
					require.Equal(t, rows[rn].B[0], valBuf[0].Int64())
				}
				parquet.Release(pg)
			}
			require.NoError(t, pages.Close())
		}
		require.Equal(t, int64(0), counting.getRanges.Load())
	})

	t.Run("PrefetchColumns tiles >4MiB chunks along page boundaries", func(t *testing.T) {
		pf, err := openParquetFileWithCoalescer(
			ctx,
			bucket, path, 0, int64(buf.Len()), estimateFooterSize(int64(buf.Len())),
			parquet.SkipBloomFilters(true),
			parquet.FileReadMode(parquet.ReadModeSync),
			parquet.ReadBufferSize(4<<10),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pf.Close() })

		require.NoError(t, pf.PrefetchColumns(ctx, []int{0}, []int{0, 1}))
		require.GreaterOrEqual(t, len(pf.coalescer.spans), 4)
		for i, sp := range pf.coalescer.spans {
			require.LessOrEqual(t, sp.size, int64(parquetCoalesceMaxRange), "span %d exceeded max range", i)
		}
	})
}
