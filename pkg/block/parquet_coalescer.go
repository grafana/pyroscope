package block

import (
	"context"
	"io"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/parquet-go/parquet-go"

	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/util"
	"github.com/grafana/pyroscope/v2/pkg/util/bufferpool"
)

const (
	// parquetCoalesceMaxGap bridges adjacent/nearby column chunks within or across
	// row groups (e.g. skipping tiny unused metadata or sample columns) to collapse
	// multiple GetRange RTTs into a single range read.
	parquetCoalesceMaxGap = 256 << 10
	// parquetCoalesceMaxRange caps a single coalesced range read at 4 MiB so it
	// fits cleanly inside bufferpool's 4 MiB + MinRead bucket without rounding up
	// to an 8 MiB or 16 MiB slab.
	parquetCoalesceMaxRange = 4 << 20
	// parquetPrefetchWindow limits how many coalesced spans are prefetched ahead
	// per ParquetFile: when span i is accessed, up to (parquetPrefetchWindow - 1)
	// subsequent spans are prefetched in the background, and earlier spans are
	// evicted once every prefetched column has consumed or advanced past them.
	parquetPrefetchWindow = 2
)

type chunkBound struct {
	colIdx int
	rgIdx  int
	lo     int64
	end    int64
	done   bool
}

type cachedSpan struct {
	off      int64
	size     int64
	streamID int
	chunks   []chunkBound

	started   atomic.Bool
	fetchDone chan struct{}

	mu         sync.Mutex
	fetching   bool
	fetched    bool
	err        error
	buf        *bufferpool.Buffer
	data       []byte
	inUse      int
	evicted    bool
	remChunks  int
	closedFlag bool
}

// coalescedSectionReader serves coalesced byte spans in [0, size) using a
// bounded sliding prefetch window and eager per-span buffer eviction once all
// prefetched column chunks within a span have either reached their end offset
// or had their column reader advance to a later row group.
type coalescedSectionReader struct {
	ctx      context.Context
	cancel   context.CancelFunc
	fallback io.ReaderAt
	storage  objstore.BucketReader
	path     string
	baseOff  int64

	wg       sync.WaitGroup
	mu       sync.RWMutex
	spans    []*cachedSpan
	colMaxRG []atomic.Int32
}

func newCoalescedSectionReader(
	ctx context.Context,
	cancel context.CancelFunc,
	fallback io.ReaderAt,
	storage objstore.BucketReader,
	path string,
	baseOff int64,
) *coalescedSectionReader {
	return &coalescedSectionReader{
		ctx:      ctx,
		cancel:   cancel,
		fallback: fallback,
		storage:  storage,
		path:     path,
		baseOff:  baseOff,
	}
}

// lookupSpan returns an index into the same snapshot as the returned slice.
func (r *coalescedSectionReader) lookupSpan(off, length int64) (int, []*cachedSpan, []atomic.Int32) {
	r.mu.RLock()
	spans := r.spans
	colMaxRG := r.colMaxRG
	r.mu.RUnlock()
	if len(spans) == 0 {
		return -1, nil, nil
	}
	// Binary search for the last span with span.off <= off.
	lo, hi := 0, len(spans)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if spans[mid].off <= off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return -1, nil, nil
	}
	sp := spans[lo-1]
	if off >= sp.off && off+length <= sp.off+sp.size {
		return lo - 1, spans, colMaxRG
	}
	return -1, nil, nil
}

func (r *coalescedSectionReader) ensureFetched(ctx context.Context, sp *cachedSpan) error {
	for {
		sp.mu.Lock()
		if sp.fetched || sp.closedFlag || sp.evicted {
			err := sp.err
			sp.mu.Unlock()
			return err
		}
		if sp.fetching {
			wait := sp.fetchDone
			sp.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		wait := make(chan struct{})
		sp.fetching = true
		sp.fetchDone = wait
		sp.mu.Unlock()

		// Run the underlying GetRange against r.ctx so one caller's sub-context
		// cancellation cannot poison a shared span for sibling readers. Callers
		// with a narrower ctx wait on both fetch completion and ctx.Done(); when
		// the dataset's execution context is canceled, ParquetFile.CancelIO cancels
		// r.ctx directly so the underlying GetRange aborts immediately.
		buf := bufferpool.GetBuffer(int(sp.size))
		if ctx == r.ctx {
			fetchErr := objstore.ReadRange(r.ctx, buf, r.path, r.storage, r.baseOff+sp.off, sp.size)
			return r.finishFetch(sp, buf, fetchErr, wait)
		}

		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			fetchErr := util.RecoverPanic(func() error {
				return objstore.ReadRange(r.ctx, buf, r.path, r.storage, r.baseOff+sp.off, sp.size)
			})()
			_ = r.finishFetch(sp, buf, fetchErr, wait)
		}()
		select {
		case <-wait:
			sp.mu.Lock()
			err := sp.err
			sp.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *coalescedSectionReader) finishFetch(sp *cachedSpan, buf *bufferpool.Buffer, fetchErr error, wait chan struct{}) error {
	sp.mu.Lock()
	sp.fetching = false
	if fetchErr != nil {
		bufferpool.Put(buf)
		sp.err = fetchErr
		sp.fetched = true
		close(wait)
		sp.mu.Unlock()
		return fetchErr
	}
	if sp.closedFlag || sp.evicted {
		close(wait)
		sp.mu.Unlock()
		bufferpool.Put(buf)
		return nil
	}
	sp.buf = buf
	sp.data = buf.B
	sp.fetched = true
	close(wait)
	sp.mu.Unlock()
	return nil
}

func (r *coalescedSectionReader) startAsyncFetch(sp *cachedSpan) {
	if !sp.started.CompareAndSwap(false, true) {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		_ = util.RecoverPanic(func() error {
			return r.ensureFetched(r.ctx, sp)
		})()
	}()
}

func (r *coalescedSectionReader) triggerLookahead(spans []*cachedSpan, fromIdx int) {
	streamID := spans[fromIdx].streamID
	count := 0
	for i := fromIdx + 1; i < len(spans) && count < parquetPrefetchWindow-1; i++ {
		if streamID == 0 || spans[i].streamID == streamID {
			r.startAsyncFetch(spans[i])
			count++
		}
	}
}

func (r *coalescedSectionReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	idx, spans, colMaxRG := r.lookupSpan(off, int64(len(p)))
	if idx < 0 {
		return r.fallback.ReadAt(p, off)
	}
	sp := spans[idx]
	r.triggerLookahead(spans, idx)

	if err := r.ensureFetched(r.ctx, sp); err != nil {
		return 0, err
	}

	readEnd := off + int64(len(p))
	sp.mu.Lock()
	if sp.evicted || sp.data == nil {
		sp.mu.Unlock()
		return r.fallback.ReadAt(p, off)
	}
	sp.inUse++
	data := sp.data
	sp.mu.Unlock()

	rel := off - sp.off
	n := copy(p, data[rel:rel+int64(len(p))])

	var matchedCols [4]struct {
		colIdx int
		rgIdx  int
	}
	numMatched := 0

	sp.mu.Lock()
	sp.inUse--
	for i := range sp.chunks {
		if off < sp.chunks[i].end && readEnd > sp.chunks[i].lo {
			if off >= sp.chunks[i].lo && numMatched < len(matchedCols) {
				already := false
				for k := 0; k < numMatched; k++ {
					if matchedCols[k].colIdx == sp.chunks[i].colIdx && matchedCols[k].rgIdx == sp.chunks[i].rgIdx {
						already = true
						break
					}
				}
				if !already {
					matchedCols[numMatched] = struct {
						colIdx int
						rgIdx  int
					}{colIdx: sp.chunks[i].colIdx, rgIdx: sp.chunks[i].rgIdx}
					numMatched++
				}
			}
			if !sp.chunks[i].done && readEnd >= sp.chunks[i].end {
				sp.chunks[i].done = true
				sp.remChunks--
			}
		}
	}
	var freeBuf *bufferpool.Buffer
	if sp.inUse == 0 && (sp.closedFlag || (len(sp.chunks) > 0 && sp.remChunks <= 0)) && sp.buf != nil {
		sp.evicted = true
		freeBuf = sp.buf
		sp.buf = nil
		sp.data = nil
	}
	sp.mu.Unlock()

	if freeBuf != nil {
		bufferpool.Put(freeBuf)
	}

	// Column readers scan row groups strictly monotonically. Once a column hits
	// rgIdx, any unfinished chunks of that same column in earlier row groups
	// (e.g. skipped trailing pages or skipped row groups) will never be read.
	for k := 0; k < numMatched; k++ {
		matchedCol := matchedCols[k].colIdx
		matchedRG := matchedCols[k].rgIdx
		if matchedCol >= 0 && matchedCol < len(colMaxRG) {
			for {
				prev := colMaxRG[matchedCol].Load()
				if int32(matchedRG) <= prev {
					break
				}
				if colMaxRG[matchedCol].CompareAndSwap(prev, int32(matchedRG)) {
					r.advanceColumnPriorRGs(spans, idx, matchedCol, matchedRG)
					break
				}
			}
		}
	}

	return n, nil
}

func (r *coalescedSectionReader) advanceColumnPriorRGs(spans []*cachedSpan, upToSpanIdx, colIdx, rgIdx int) {
	limit := min(len(spans)-1, upToSpanIdx)
	for i := 0; i <= limit; i++ {
		s := spans[i]
		var freeBuf *bufferpool.Buffer
		s.mu.Lock()
		if !s.evicted {
			for j := range s.chunks {
				if !s.chunks[j].done && s.chunks[j].colIdx == colIdx && s.chunks[j].rgIdx < rgIdx {
					s.chunks[j].done = true
					s.remChunks--
				}
			}
			if s.inUse == 0 && len(s.chunks) > 0 && s.remChunks <= 0 && s.buf != nil {
				s.evicted = true
				freeBuf = s.buf
				s.buf = nil
				s.data = nil
			}
		}
		s.mu.Unlock()
		if freeBuf != nil {
			bufferpool.Put(freeBuf)
		}
	}
}

func (r *coalescedSectionReader) close() {
	if r.cancel != nil {
		r.cancel()
	}
	r.mu.Lock()
	spans := r.spans
	r.spans = nil
	r.mu.Unlock()
	for _, sp := range spans {
		sp.started.Store(true)
		var freeBuf *bufferpool.Buffer
		sp.mu.Lock()
		sp.closedFlag = true
		sp.evicted = true
		if sp.inUse == 0 && sp.buf != nil {
			freeBuf = sp.buf
			sp.buf = nil
			sp.data = nil
		}
		sp.mu.Unlock()
		if freeBuf != nil {
			bufferpool.Put(freeBuf)
		}
	}
	r.wg.Wait()
}

type chunkRange struct {
	colIdx   int
	rgIdx    int
	lo       int64
	hi       int64
	streamID int
}

// MaxColumnChunkCompressedBytes returns the largest single column-chunk
// compressed byte size across the specified row groups and columns.
func (f *ParquetFile) MaxColumnChunkCompressedBytes(rowGroups []int, columns []int) int64 {
	if f == nil || len(rowGroups) == 0 || len(columns) == 0 {
		return 0
	}
	meta := f.Metadata()
	if meta == nil || len(meta.RowGroups) == 0 {
		return 0
	}
	var maxBytes int64
	for _, rgIdx := range rowGroups {
		if rgIdx < 0 || rgIdx >= len(meta.RowGroups) {
			continue
		}
		rgCols := meta.RowGroups[rgIdx].Columns
		for _, colIdx := range columns {
			if colIdx < 0 || colIdx >= len(rgCols) {
				continue
			}
			if sz := rgCols[colIdx].MetaData.TotalCompressedSize; sz > maxBytes {
				maxBytes = sz
			}
		}
	}
	return maxBytes
}

func appendColumnPageChunks(
	dst []chunkRange,
	colIdx, rgIdx int,
	dictOff, dataOff, totalComp int64,
	oi parquet.OffsetIndex,
	rgRows []int64,
) []chunkRange {
	chunkLo := dataOff
	if dictOff > 0 && dictOff < chunkLo {
		chunkLo = dictOff
	}
	chunkHi := chunkLo + totalComp
	if oi == nil || oi.NumPages() == 0 {
		return append(dst, chunkRange{colIdx: colIdx, rgIdx: rgIdx, lo: chunkLo, hi: chunkHi})
	}
	numPages := oi.NumPages()

	appendTiledPages := func(dst []chunkRange, firstPage, lastPage int) []chunkRange {
		// Include any dictionary prefix immediately preceding page 0, or if a subset
		// of later pages is selected on a dictionary-encoded chunk, prefetch the
		// dictionary prefix separately so lazy readDictionary() hits the cache.
		if dictOff > 0 && dictOff < dataOff {
			if firstPage == 0 {
				// Page 0 will attach directly to dictOff below.
			} else {
				dst = append(dst, chunkRange{
					colIdx:   colIdx,
					rgIdx:    rgIdx,
					lo:       dictOff,
					hi:       dataOff,
					streamID: colIdx + 1,
				})
			}
		}

		tileLo := oi.Offset(firstPage)
		if firstPage == 0 && dictOff > 0 && dictOff < tileLo {
			tileLo = dictOff
		}
		tileHi := tileLo
		for p := firstPage; p <= lastPage; p++ {
			pLo := oi.Offset(p)
			pHi := pLo + oi.CompressedPageSize(p)
			if p == firstPage {
				tileHi = pHi
				continue
			}
			if pHi-tileLo <= parquetCoalesceMaxRange {
				tileHi = pHi
				continue
			}
			dst = append(dst, chunkRange{
				colIdx:   colIdx,
				rgIdx:    rgIdx,
				lo:       tileLo,
				hi:       tileHi,
				streamID: colIdx + 1,
			})
			tileLo = pLo
			tileHi = pHi
		}
		return append(dst, chunkRange{
			colIdx:   colIdx,
			rgIdx:    rgIdx,
			lo:       tileLo,
			hi:       tileHi,
			streamID: colIdx + 1,
		})
	}

	if rgRows == nil {
		if chunkHi-chunkLo <= parquetCoalesceMaxRange {
			return append(dst, chunkRange{colIdx: colIdx, rgIdx: rgIdx, lo: chunkLo, hi: chunkHi})
		}
		return appendTiledPages(dst, 0, numPages-1)
	}
	if len(rgRows) == 0 {
		return dst
	}

	runStart := -1
	runEnd := -1
	searchFrom := 0
	for _, rn := range rgRows {
		// Binary search in [searchFrom, numPages) for the last page with FirstRowIndex <= rn.
		rel := sort.Search(numPages-searchFrom, func(i int) bool {
			return oi.FirstRowIndex(searchFrom+i) > rn
		}) - 1
		p := searchFrom + rel
		if p < 0 {
			continue
		}
		searchFrom = p
		if p == runEnd {
			continue
		}
		if runStart == -1 {
			runStart = p
			runEnd = p
			continue
		}
		prevEndOff := oi.Offset(runEnd) + oi.CompressedPageSize(runEnd)
		nextOff := oi.Offset(p)
		if p == runEnd+1 || nextOff-prevEndOff <= parquetCoalesceMaxGap {
			runEnd = p
			continue
		}
		dst = appendTiledPages(dst, runStart, runEnd)
		runStart = p
		runEnd = p
	}
	if runStart >= 0 {
		dst = appendTiledPages(dst, runStart, runEnd)
	}
	return dst
}

// PrefetchColumns coalesces the byte ranges of the specified columns across
// the matching row groups and kicks off a bounded sliding prefetch window
// (up to parquetPrefetchWindow spans of <= 4 MiB each). Subsequent spans are
// prefetched automatically as earlier spans are read, and consumed spans return
// their buffers to bufferpool immediately once all chunks inside them reach EOF
// or are passed by monotonic column progression.
func (f *ParquetFile) PrefetchColumns(ctx context.Context, rowGroups []int, columns []int) error {
	if f == nil || f.coalescer == nil || len(rowGroups) == 0 || len(columns) == 0 {
		return nil
	}
	meta := f.Metadata()
	if meta == nil || len(meta.RowGroups) == 0 {
		return nil
	}
	rgs := f.RowGroups()
	raw := make([]chunkRange, 0, len(rowGroups)*len(columns))
	for _, rgIdx := range rowGroups {
		if rgIdx < 0 || rgIdx >= len(meta.RowGroups) {
			continue
		}
		rgCols := meta.RowGroups[rgIdx].Columns
		rgChunks := rgs[rgIdx].ColumnChunks()
		for _, colIdx := range columns {
			if colIdx < 0 || colIdx >= len(rgCols) {
				continue
			}
			cc := rgCols[colIdx].MetaData
			if cc.TotalCompressedSize <= 0 {
				continue
			}
			var oi parquet.OffsetIndex
			if cc.TotalCompressedSize > parquetCoalesceMaxRange {
				oi, _ = rgChunks[colIdx].OffsetIndex()
			}
			raw = appendColumnPageChunks(
				raw, colIdx, rgIdx,
				cc.DictionaryPageOffset, cc.DataPageOffset, cc.TotalCompressedSize,
				oi, nil,
			)
		}
	}
	return f.installPrefetchRanges(ctx, len(meta.RowGroups[0].Columns), raw)
}

// PrefetchColumnRows prefetches only the Parquet pages covering the sorted
// global rowNumbers across the specified columns, tiling large page runs into
// <= parquetCoalesceMaxRange spans so mixed row groups never read or buffer
// unrelated pages.
func (f *ParquetFile) PrefetchColumnRows(ctx context.Context, rowNumbers []int64, columns []int) error {
	if f == nil || f.coalescer == nil || len(rowNumbers) == 0 || len(columns) == 0 {
		return nil
	}
	meta := f.Metadata()
	if meta == nil || len(meta.RowGroups) == 0 {
		return nil
	}
	rgs := f.RowGroups()
	var (
		raw     []chunkRange
		rgIdx   int
		rgStart int64
		rgRows  []int64
	)
	i := 0
	for i < len(rowNumbers) && rgIdx < len(rgs) {
		numRows := rgs[rgIdx].NumRows()
		rgEnd := rgStart + numRows
		if rowNumbers[i] >= rgEnd {
			rgStart = rgEnd
			rgIdx++
			continue
		}
		rgRows = rgRows[:0]
		for i < len(rowNumbers) && rowNumbers[i] < rgEnd {
			rgRows = append(rgRows, rowNumbers[i]-rgStart)
			i++
		}
		rgCols := meta.RowGroups[rgIdx].Columns
		rgChunks := rgs[rgIdx].ColumnChunks()
		for _, colIdx := range columns {
			if colIdx < 0 || colIdx >= len(rgCols) {
				continue
			}
			cc := rgCols[colIdx].MetaData
			if cc.TotalCompressedSize <= 0 {
				continue
			}
			oi, _ := rgChunks[colIdx].OffsetIndex()
			raw = appendColumnPageChunks(
				raw, colIdx, rgIdx,
				cc.DictionaryPageOffset, cc.DataPageOffset, cc.TotalCompressedSize,
				oi, rgRows,
			)
		}
		rgStart = rgEnd
		rgIdx++
	}
	return f.installPrefetchRanges(ctx, len(meta.RowGroups[0].Columns), raw)
}

func (f *ParquetFile) installPrefetchRanges(ctx context.Context, numSchemaCols int, raw []chunkRange) error {
	if len(raw) == 0 {
		return nil
	}

	slices.SortFunc(raw, func(a, b chunkRange) int {
		if a.lo != b.lo {
			if a.lo < b.lo {
				return -1
			}
			return 1
		}
		if a.hi < b.hi {
			return -1
		}
		if a.hi > b.hi {
			return 1
		}
		return 0
	})

	// Deduplicate identical chunk ranges (e.g. duplicate column indices).
	dedup := raw[:0]
	for _, cur := range raw {
		if len(dedup) > 0 && dedup[len(dedup)-1].lo == cur.lo && dedup[len(dedup)-1].hi == cur.hi {
			continue
		}
		dedup = append(dedup, cur)
	}
	raw = dedup

	var spans []*cachedSpan
	for _, cur := range raw {
		cb := chunkBound{colIdx: cur.colIdx, rgIdx: cur.rgIdx, lo: cur.lo, end: cur.hi}
		if len(spans) > 0 {
			last := spans[len(spans)-1]
			lastHi := last.off + last.size
			maxHi := max(lastHi, cur.hi)
			if maxHi-last.off <= parquetCoalesceMaxRange && (cur.lo <= lastHi || cur.lo-lastHi <= parquetCoalesceMaxGap) {
				if maxHi > lastHi {
					last.size = maxHi - last.off
				}
				if last.streamID != cur.streamID {
					last.streamID = 0
				}
				last.chunks = append(last.chunks, cb)
				last.remChunks = len(last.chunks)
				continue
			}
		}
		sp := &cachedSpan{
			off:       cur.lo,
			size:      cur.hi - cur.lo,
			streamID:  cur.streamID,
			chunks:    []chunkBound{cb},
			remChunks: 1,
		}
		spans = append(spans, sp)
	}

	f.coalescer.mu.Lock()
	if len(f.coalescer.colMaxRG) < numSchemaCols {
		colMaxRG := make([]atomic.Int32, numSchemaCols)
		for i := range colMaxRG {
			colMaxRG[i].Store(-1)
		}
		copy(colMaxRG, f.coalescer.colMaxRG)
		f.coalescer.colMaxRG = colMaxRG
	}
	if len(f.coalescer.spans) > 0 {
		// Drop any spans that have already been consumed and evicted so subsequent
		// PrefetchColumns calls (e.g. phase-2 sample columns) can coalesce and
		// prefetch any newly requested ranges cleanly.
		active := make([]*cachedSpan, 0, len(f.coalescer.spans))
		for _, ex := range f.coalescer.spans {
			ex.mu.Lock()
			evicted := ex.evicted
			ex.mu.Unlock()
			if !evicted {
				active = append(active, ex)
			}
		}

		var added []*cachedSpan
		all := make([]*cachedSpan, 0, len(active)+len(spans))
		all = append(all, active...)
		for _, cand := range spans {
			candHi := cand.off + cand.size
			handled := false
			for _, ex := range active {
				if cand.off >= ex.off && candHi <= ex.off+ex.size {
					ex.mu.Lock()
					if !ex.evicted {
						addedChunks := 0
						for _, cb := range cand.chunks {
							dup := false
							for _, existing := range ex.chunks {
								if existing.colIdx == cb.colIdx && existing.rgIdx == cb.rgIdx && existing.lo == cb.lo && existing.end == cb.end {
									dup = true
									break
								}
							}
							if !dup {
								ex.chunks = append(ex.chunks, cb)
								addedChunks++
							}
						}
						if addedChunks > 0 {
							slices.SortFunc(ex.chunks, func(a, b chunkBound) int {
								if a.lo < b.lo {
									return -1
								}
								if a.lo > b.lo {
									return 1
								}
								return 0
							})
							ex.remChunks += addedChunks
						}
						handled = true
					}
					ex.mu.Unlock()
					if handled {
						break
					}
				}
				if cand.off < ex.off+ex.size && candHi > ex.off {
					exHi := ex.off + ex.size
					if cand.off < ex.off {
						var preChunks []chunkBound
						for _, cb := range cand.chunks {
							if cb.lo < ex.off {
								preChunks = append(preChunks, chunkBound{
									colIdx: cb.colIdx,
									rgIdx:  cb.rgIdx,
									lo:     cb.lo,
									end:    min(cb.end, ex.off),
								})
							}
						}
						if len(preChunks) > 0 {
							pre := &cachedSpan{
								off:       cand.off,
								size:      ex.off - cand.off,
								streamID:  cand.streamID,
								chunks:    preChunks,
								remChunks: len(preChunks),
							}
							all = append(all, pre)
							added = append(added, pre)
						}
					}
					if candHi > exHi {
						var postChunks []chunkBound
						for _, cb := range cand.chunks {
							if cb.end > exHi {
								postChunks = append(postChunks, chunkBound{
									colIdx: cb.colIdx,
									rgIdx:  cb.rgIdx,
									lo:     max(cb.lo, exHi),
									end:    cb.end,
								})
							}
						}
						if len(postChunks) > 0 {
							cand = &cachedSpan{
								off:       exHi,
								size:      candHi - exHi,
								streamID:  cand.streamID,
								chunks:    postChunks,
								remChunks: len(postChunks),
							}
							continue
						}
					}
					handled = true
					break
				}
			}
			if !handled {
				all = append(all, cand)
				added = append(added, cand)
			}
		}
		slices.SortFunc(all, func(a, b *cachedSpan) int {
			if a.off < b.off {
				return -1
			}
			if a.off > b.off {
				return 1
			}
			return 0
		})
		f.coalescer.spans = all
		f.coalescer.mu.Unlock()
		return f.coalescer.prefetchInitialWindow(ctx, added)
	}

	f.coalescer.spans = spans
	f.coalescer.mu.Unlock()

	return f.coalescer.prefetchInitialWindow(ctx, spans)
}

func (r *coalescedSectionReader) prefetchInitialWindow(ctx context.Context, spans []*cachedSpan) error {
	if len(spans) == 0 {
		return nil
	}
	hasStreams := false
	for _, sp := range spans {
		if sp.streamID != 0 {
			hasStreams = true
			break
		}
	}
	if !hasStreams {
		spans[0].started.Store(true)
		// Kick off lookahead for the rest of the initial window asynchronously and
		// wait synchronously only on the first span so iteration can start immediately
		// with bounded memory.
		limit := min(len(spans), parquetPrefetchWindow)
		for i := 1; i < limit; i++ {
			r.startAsyncFetch(spans[i])
		}
		return r.ensureFetched(ctx, spans[0])
	}

	// When spans belong to distinct column streams (e.g. tiled StacktraceID and
	// Value page runs read in lockstep), start up to parquetPrefetchWindow spans
	// per stream concurrently so both column iterators hit warm initial spans.
	perStream := make(map[int]int, 4)
	var firstPerStream []*cachedSpan
	for _, sp := range spans {
		cnt := perStream[sp.streamID]
		if cnt >= parquetPrefetchWindow {
			continue
		}
		perStream[sp.streamID] = cnt + 1
		r.startAsyncFetch(sp)
		if cnt == 0 {
			firstPerStream = append(firstPerStream, sp)
		}
	}
	for _, sp := range firstPerStream {
		if err := r.ensureFetched(ctx, sp); err != nil {
			return err
		}
	}
	return nil
}
