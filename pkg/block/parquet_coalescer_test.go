package block

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	thanosobjstore "github.com/thanos-io/objstore"

	"github.com/grafana/pyroscope/v2/pkg/objstore"
)

func TestCoalescedSectionReaderSpanIndexSurvivesPrefetchInsertion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mem := thanosobjstore.NewInMemBucket()
	data := []byte{1, 2, 3, 4}
	require.NoError(t, mem.Upload(ctx, "profiles", bytes.NewReader(data)))
	r := newCoalescedSectionReader(ctx, cancel, bytes.NewReader(data), &objstore.ReaderAtBucket{Bucket: mem}, "profiles", 0)
	t.Cleanup(r.close)
	pf := &ParquetFile{coalescer: r}
	require.NoError(t, pf.installPrefetchRanges(ctx, 1, []chunkRange{{lo: 2, hi: 4}}))
	idx, snapshot, _ := r.lookupSpan(2, 1)
	require.Zero(t, idx)

	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		var b [1]byte
		for range 1000 {
			if n, err := r.ReadAt(b[:], 2); n != 1 || err != nil || b[0] != 3 {
				t.Errorf("ReadAt = %d, %v, byte %d; want 1, nil, byte 3", n, err, b[0])
				return
			}
		}
	}()
	err := pf.installPrefetchRanges(ctx, 1, []chunkRange{{lo: 0, hi: 2}})
	readers.Wait()
	require.NoError(t, err)

	newIdx, newSnapshot, _ := r.lookupSpan(2, 1)
	require.Equal(t, 1, newIdx)
	require.Same(t, snapshot[idx], newSnapshot[newIdx])
	r.triggerLookahead(snapshot, idx)
}

func TestCoalescedSectionReaderTrimsPartiallyOverlappingCandidate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mem := thanosobjstore.NewInMemBucket()
	counting := &countingBucket{Bucket: mem}
	data := []byte{10, 11, 12, 13, 14, 15, 16, 17}
	require.NoError(t, mem.Upload(ctx, "profiles", bytes.NewReader(data)))

	r := newCoalescedSectionReader(ctx, cancel, bytes.NewReader(data), &objstore.ReaderAtBucket{Bucket: counting}, "profiles", 0)
	t.Cleanup(r.close)
	pf := &ParquetFile{coalescer: r}

	// Phase 1 prefetches [2, 6) and keeps it resident via an unread chunkBound.
	require.NoError(t, pf.installPrefetchRanges(ctx, 1, []chunkRange{{colIdx: 0, rgIdx: 0, lo: 2, hi: 6}}))
	// Phase 2 requests [0, 8), which partially overlaps [2, 6) on both sides.
	require.NoError(t, pf.installPrefetchRanges(ctx, 1, []chunkRange{{colIdx: 0, rgIdx: 0, lo: 0, hi: 8}}))

	counting.getRanges.Store(0)
	var got [8]byte
	for off := int64(0); off < int64(len(data)); off += 2 {
		n, err := r.ReadAt(got[off:off+2], off)
		require.NoError(t, err)
		require.Equal(t, 2, n)
	}
	require.Equal(t, data, got[:])
	// [0, 2) and [2, 6) were already prefetched in the initial window; only [6, 8)
	// may trigger at most 1 lookahead/on-demand span fetch, never falling back to
	// uncoalesced reads.
	require.LessOrEqual(t, counting.getRanges.Load(), int64(1))
}

func TestCoalescedSectionReaderDuplicateAndStraddlingChunksEvictCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mem := thanosobjstore.NewInMemBucket()
	data := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	require.NoError(t, mem.Upload(ctx, "profiles", bytes.NewReader(data)))

	r := newCoalescedSectionReader(ctx, cancel, bytes.NewReader(data), &objstore.ReaderAtBucket{Bucket: mem}, "profiles", 0)
	t.Cleanup(r.close)
	pf := &ParquetFile{coalescer: r}

	// Two queries on the same open ParquetFile prefetch overlapping/identical chunks:
	// chunk 0 = [0, 4), chunk 1 = [4, 8).
	chunks := []chunkRange{
		{colIdx: 0, rgIdx: 0, lo: 0, hi: 4},
		{colIdx: 1, rgIdx: 0, lo: 4, hi: 8},
	}
	require.NoError(t, pf.installPrefetchRanges(ctx, 2, chunks))
	require.NoError(t, pf.installPrefetchRanges(ctx, 2, chunks))

	require.Len(t, r.spans, 1)
	sp := r.spans[0]
	sp.mu.Lock()
	require.Equal(t, 2, sp.remChunks)
	sp.mu.Unlock()

	// Single straddling ReadAt covering both [0, 4) and [4, 8) must mark both chunks
	// done and immediately evict the span buffer.
	var got [8]byte
	n, err := r.ReadAt(got[:], 0)
	require.NoError(t, err)
	require.Equal(t, 8, n)
	require.Equal(t, data, got[:])

	sp.mu.Lock()
	evicted := sp.evicted
	bufNil := sp.buf == nil
	sp.mu.Unlock()
	require.True(t, evicted)
	require.True(t, bufNil)
}

type blockingRangeBucket struct {
	thanosobjstore.Bucket
	started chan struct{}
	unblock chan struct{}
}

func (b *blockingRangeBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.unblock:
		return b.Bucket.GetRange(ctx, name, off, length)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCoalescedSectionReaderRespectsCallerAndFileCancellation(t *testing.T) {
	mem := thanosobjstore.NewInMemBucket()
	data := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	require.NoError(t, mem.Upload(context.Background(), "profiles", bytes.NewReader(data)))

	t.Run("caller context cancel unblocks waiter while sibling reader still succeeds", func(t *testing.T) {
		blocking := &blockingRangeBucket{
			Bucket:  mem,
			started: make(chan struct{}, 1),
			unblock: make(chan struct{}),
		}
		fileCtx, fileCancel := context.WithCancel(context.Background())
		defer fileCancel()
		r := newCoalescedSectionReader(fileCtx, fileCancel, bytes.NewReader(data), &objstore.ReaderAtBucket{Bucket: blocking}, "profiles", 0)
		t.Cleanup(r.close)

		sp := &cachedSpan{
			off:       0,
			size:      8,
			chunks:    []chunkBound{{colIdx: 0, rgIdx: 0, lo: 0, end: 8}},
			remChunks: 1,
		}
		r.spans = []*cachedSpan{sp}
		r.startAsyncFetch(sp)
		<-blocking.started

		callerCtx, callerCancel := context.WithCancel(context.Background())
		callerCancel()
		err := r.ensureFetched(callerCtx, sp)
		require.ErrorIs(t, err, context.Canceled)

		// Unblocking the underlying file-scoped fetch still populates the shared span.
		close(blocking.unblock)
		require.NoError(t, r.ensureFetched(context.Background(), sp))
		var got [8]byte
		n, readErr := r.ReadAt(got[:], 0)
		require.NoError(t, readErr)
		require.Equal(t, 8, n)
		require.Equal(t, data, got[:])
	})

	t.Run("CancelIO aborts in-flight background span fetch immediately", func(t *testing.T) {
		blocking := &blockingRangeBucket{
			Bucket:  mem,
			started: make(chan struct{}, 1),
			unblock: make(chan struct{}),
		}
		fileCtx, fileCancel := context.WithCancel(context.Background())
		r := newCoalescedSectionReader(fileCtx, fileCancel, bytes.NewReader(data), &objstore.ReaderAtBucket{Bucket: blocking}, "profiles", 0)
		pf := &ParquetFile{coalescer: r, cancel: fileCancel}
		t.Cleanup(func() { _ = pf.Close() })

		sp := &cachedSpan{
			off:       0,
			size:      8,
			chunks:    []chunkBound{{colIdx: 0, rgIdx: 0, lo: 0, end: 8}},
			remChunks: 1,
		}
		r.spans = []*cachedSpan{sp}
		r.startAsyncFetch(sp)
		<-blocking.started

		pf.CancelIO()
		err := r.ensureFetched(context.Background(), sp)
		require.ErrorIs(t, err, context.Canceled)
	})
}
