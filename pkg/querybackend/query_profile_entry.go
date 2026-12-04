package querybackend

import (
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/parquet-go/parquet-go"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/pyroscope/v2/pkg/iter"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb"
	parquetquery "github.com/grafana/pyroscope/v2/pkg/phlaredb/query"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/tsdb/index"
)

// As we expect rows to be very small, we want to fetch a bigger
// batch of rows at once to amortize the latency of reading.
const (
	bigBatchSize = 2 << 10
	// maxSamplePrefetchChunkSize limits speculative reads of sample chunks.
	maxSamplePrefetchChunkSize = 4 << 20
)

type ProfileEntry struct {
	RowNum      int64
	Timestamp   model.Time
	Fingerprint model.Fingerprint
	Labels      phlaremodel.Labels
	Partition   uint64
	ID          string
}

func (e ProfileEntry) RowNumber() int64 { return e.RowNum }

type profileIteratorOption struct {
	iterator func(*iteratorOpts)
	series   func(*seriesOpts)
}

func withAllLabels() profileIteratorOption {
	return profileIteratorOption{
		series: func(opts *seriesOpts) {
			opts.allLabels = true
		},
	}
}

func withGroupByLabels(by ...string) profileIteratorOption {
	return profileIteratorOption{
		series: func(opts *seriesOpts) {
			opts.groupBy = by
		},
	}
}

func withFetchPartition(v bool) profileIteratorOption {
	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.fetchPartition = v
		},
	}
}

func withFetchProfileIDs(v bool) profileIteratorOption {
	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.fetchProfileIDs = v
		},
	}
}

func withExcludeSampled() profileIteratorOption {
	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.excludeSampled = true
		},
	}
}

func withProfileIDSelector(ids ...string) (profileIteratorOption, error) {
	// convert profile ids into uuids
	uuids := make([]string, 0, len(ids))
	for _, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil {
			return profileIteratorOption{}, err
		}
		uuids = append(uuids, string(u[:]))
	}

	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.profileIDSelector = uuids
		},
	}, nil
}

func withPrefetchColumns(columns ...int) profileIteratorOption {
	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.prefetchColumns = append(opts.prefetchColumns, columns...)
		},
	}
}

func withAllowedRowGroups(rowGroups []int) profileIteratorOption {
	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.allowedRowGroups = rowGroups
			opts.hasAllowedRowGroups = true
		},
	}
}

func withEntryFilter(filter func(iter.Iterator[ProfileEntry]) iter.Iterator[ProfileEntry]) profileIteratorOption {
	return profileIteratorOption{
		iterator: func(opts *iteratorOpts) {
			opts.entryFilter = filter
		},
	}
}

type iteratorOpts struct {
	profileIDSelector   []string // this is a slice of the byte form of the UUID
	prefetchColumns     []int
	allowedRowGroups    []int
	hasAllowedRowGroups bool
	entryFilter         func(iter.Iterator[ProfileEntry]) iter.Iterator[ProfileEntry]
	fetchProfileIDs     bool
	fetchPartition      bool
	excludeSampled      bool
}

func iteratorOptsFromOptions(options []profileIteratorOption) iteratorOpts {
	opts := iteratorOpts{
		fetchPartition: true,
	}
	for _, f := range options {
		if f.iterator != nil {
			f.iterator(&opts)
		}
	}
	return opts
}

type queryColumn struct {
	name      string
	predicate parquetquery.Predicate
	priority  int
}

type queryColumns []queryColumn

func (c queryColumns) names() []string {
	result := make([]string, len(c))
	for idx := range result {
		result[idx] = c[idx].name
	}
	return result
}

func (c queryColumns) join(q *queryContext) parquetquery.Iterator {
	var result parquetquery.Iterator

	// sort columns by priority, without modifying queryColumn slice
	order := make([]int, len(c))
	for idx := range order {
		order[idx] = idx
	}
	slices.SortFunc(order, func(a, b int) int {
		if r := c[a].priority - c[b].priority; r != 0 {
			return r
		}
		return strings.Compare(c[a].name, c[b].name)
	})

	for _, idx := range order {
		it := q.ds.Profiles().Column(q.ctx, c[idx].name, c[idx].predicate)
		if result == nil {
			result = it
			continue
		}
		result = parquetquery.NewBinaryJoinIterator(0,
			result,
			it,
		)
	}
	return result
}

// prefetchPlan limits speculative reads to row groups that may match.
func (c queryColumns) prefetchPlan(pf *parquet.File) ([]int, []int, error) {
	rgs := pf.RowGroups()
	if len(rgs) == 0 {
		return nil, nil, nil
	}
	colIndices := make([]int, 0, len(c))
	predColIndices := make([]int, 0, len(c))
	preds := make([]parquetquery.Predicate, 0, len(c))
	for _, col := range c {
		idx, _ := parquetquery.GetColumnIndexByPath(pf.Root(), col.name)
		if idx == -1 {
			continue
		}
		colIndices = append(colIndices, idx)
		if col.predicate != nil {
			predColIndices = append(predColIndices, idx)
			preds = append(preds, col.predicate)
		}
	}

	matchingRGs := make([]int, 0, len(rgs))
	for rgIdx, rg := range rgs {
		chunks := rg.ColumnChunks()
		keep := true
		for i, colIdx := range predColIndices {
			ci, err := chunks[colIdx].ColumnIndex()
			if err != nil {
				return nil, nil, err
			}
			if !preds[i].KeepColumnChunk(ci) {
				keep = false
				break
			}
		}
		if keep {
			matchingRGs = append(matchingRGs, rgIdx)
		}
	}
	return matchingRGs, colIndices, nil
}

func profileEntryIterator(q *queryContext, options ...profileIteratorOption) (iter.Iterator[ProfileEntry], error) {
	opts := iteratorOptsFromOptions(options)

	matchers := q.req.matchers
	if opts.excludeSampled {
		matchers = append(matchers[:len(matchers):len(matchers)],
			labels.MustNewMatcher(labels.MatchNotEqual, phlaremodel.LabelNameSampled, "true"))
	}
	series, err := q.resolveProfileSeries(matchers, options...)
	if err != nil {
		return nil, err
	}

	columns := queryColumns{
		{schemav1.SeriesIndexColumnName, parquetquery.NewMapPredicate(series), 10},
		{schemav1.TimeNanosColumnName, parquetquery.NewIntBetweenPredicate(q.req.startTime, q.req.endTime), 15},
	}
	processor := []func([][]parquet.Value, *ProfileEntry){}

	// fetch partition if requested
	if opts.fetchPartition {
		offset := len(columns)
		columns = append(
			columns,
			queryColumn{schemav1.StacktracePartitionColumnName, nil, 20},
		)
		processor = append(processor, func(buf [][]parquet.Value, e *ProfileEntry) {
			e.Partition = buf[offset][0].Uint64()
		})
	}
	// fetch profile id if requested or part of the predicate
	if opts.fetchProfileIDs || len(opts.profileIDSelector) > 0 {
		var (
			predicate parquetquery.Predicate
			priority  = 20
		)
		if len(opts.profileIDSelector) > 0 {
			predicate = parquetquery.NewStringInPredicate(opts.profileIDSelector)
			priority = 5
		}
		offset := len(columns)
		columns = append(
			columns,
			queryColumn{schemav1.IDColumnName, predicate, priority},
		)
		var u uuid.UUID
		processor = append(processor, func(buf [][]parquet.Value, e *ProfileEntry) {
			b := buf[offset][0].Bytes()
			if len(b) != 16 {
				return
			}
			copy(u[:], b)
			e.ID = u.String()
		})
	}

	matchingRGs, entryCols, err := columns.prefetchPlan(q.ds.Profiles().File)
	if err != nil {
		return nil, err
	}

	sampleRGs := matchingRGs
	if opts.hasAllowedRowGroups {
		sampleRGs = intersectSortedInts(matchingRGs, opts.allowedRowGroups)
	}

	streamSamplePrefetch := false
	if len(opts.prefetchColumns) > 0 && len(sampleRGs) > 0 {
		if len(opts.profileIDSelector) == 0 &&
			q.ds.Profiles().MaxColumnChunkCompressedBytes(sampleRGs, opts.prefetchColumns) <= maxSamplePrefetchChunkSize {
			if len(sampleRGs) == len(matchingRGs) {
				prefetchCols := make([]int, 0, len(entryCols)+len(opts.prefetchColumns))
				prefetchCols = append(prefetchCols, entryCols...)
				prefetchCols = append(prefetchCols, opts.prefetchColumns...)
				if err := q.ds.Profiles().PrefetchColumns(q.ctx, matchingRGs, prefetchCols); err != nil {
					return nil, err
				}
			} else {
				if err := q.ds.Profiles().PrefetchColumns(q.ctx, matchingRGs, entryCols); err != nil {
					return nil, err
				}
				if err := q.ds.Profiles().PrefetchColumns(q.ctx, sampleRGs, opts.prefetchColumns); err != nil {
					return nil, err
				}
			}
		} else {
			if err := q.ds.Profiles().PrefetchColumns(q.ctx, matchingRGs, entryCols); err != nil {
				return nil, err
			}
			streamSamplePrefetch = true
		}
	} else {
		if err := q.ds.Profiles().PrefetchColumns(q.ctx, matchingRGs, entryCols); err != nil {
			return nil, err
		}
	}

	buf := make([][]parquet.Value, len(columns))
	columnNames := columns.names()

	var entries iter.Iterator[ProfileEntry] = iter.NewAsyncBatchIterator[*parquetquery.IteratorResult, ProfileEntry](
		columns.join(q), bigBatchSize,
		func(r *parquetquery.IteratorResult) ProfileEntry {
			buf = r.Columns(buf, columnNames...)
			x := series[buf[0][0].Uint32()]
			e := ProfileEntry{
				RowNum:      r.RowNumber[0],
				Timestamp:   model.TimeFromUnixNano(buf[1][0].Int64()),
				Fingerprint: x.fingerprint,
				Labels:      x.labels,
			}
			for _, proc := range processor {
				proc(buf, &e)
			}
			return e
		},
		func([]ProfileEntry) {},
	)
	if opts.entryFilter != nil {
		entries = opts.entryFilter(entries)
	}
	if streamSamplePrefetch {
		return newSamplePrefetchEntryIterator(q, entries, opts.prefetchColumns), nil
	}
	return entries, nil
}

func (q *queryContext) resolveProfileSeries(matchers []*labels.Matcher, options ...profileIteratorOption) (map[uint32]series, error) {
	series, err := getSeries(q.ds.Index(), matchers, options...)
	if err != nil {
		return nil, err
	}
	// Other queries in the same invocation may still need the index.
	if len(q.req.src.GetQuery()) == 1 {
		if err := q.ds.ReleaseIndex(); err != nil {
			return nil, err
		}
	}
	return series, nil
}

func intersectSortedInts(a, b []int) []int {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make([]int, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// samplePrefetchEntryIterator streams matched ProfileEntry rows in bounded
// per-row-group batches and prefetches only the Parquet sample pages covering
// each batch before yielding its entries, avoiding both full-dataset entry
// materialization and uncoalesced per-page GetRange fallback reads.
type samplePrefetchEntryIterator struct {
	q       *queryContext
	src     iter.Iterator[ProfileEntry]
	cols    []int
	rgs     []parquet.RowGroup
	rgIdx   int
	rgStart int64

	hasPeek bool
	peek    ProfileEntry

	batch   []ProfileEntry
	rowNums []int64
	idx     int
	err     error
}

func newSamplePrefetchEntryIterator(
	q *queryContext,
	src iter.Iterator[ProfileEntry],
	cols []int,
) *samplePrefetchEntryIterator {
	return &samplePrefetchEntryIterator{
		q:    q,
		src:  src,
		cols: cols,
		rgs:  q.ds.Profiles().RowGroups(),
		idx:  -1,
	}
}

func (it *samplePrefetchEntryIterator) Next() bool {
	if it.err != nil {
		return false
	}
	if it.idx+1 < len(it.batch) {
		it.idx++
		return true
	}

	it.batch = it.batch[:0]
	it.rowNums = it.rowNums[:0]
	it.idx = -1

	var first ProfileEntry
	if it.hasPeek {
		first = it.peek
		it.hasPeek = false
	} else {
		if !it.src.Next() {
			it.err = it.src.Err()
			return false
		}
		first = it.src.At()
	}

	for it.rgIdx < len(it.rgs) && first.RowNum >= it.rgStart+it.rgs[it.rgIdx].NumRows() {
		it.rgStart += it.rgs[it.rgIdx].NumRows()
		it.rgIdx++
	}
	rgEnd := first.RowNum + 1
	if it.rgIdx < len(it.rgs) {
		rgEnd = it.rgStart + it.rgs[it.rgIdx].NumRows()
	}

	it.batch = append(it.batch, first)
	it.rowNums = append(it.rowNums, first.RowNum)

	// Cap each streaming batch by row-group end (typically maxRowsPerRowGroup = 10,240
	// rows) so an entire row group's matched sample pages are coalesced in one pass
	// without materializing entries across the whole file.
	const maxSamplePrefetchBatch = 16 << 10
	for len(it.batch) < maxSamplePrefetchBatch {
		if !it.src.Next() {
			if err := it.src.Err(); err != nil {
				it.err = err
				return false
			}
			break
		}
		e := it.src.At()
		if e.RowNum >= rgEnd {
			it.peek = e
			it.hasPeek = true
			break
		}
		it.batch = append(it.batch, e)
		it.rowNums = append(it.rowNums, e.RowNum)
	}

	if err := it.q.ds.Profiles().PrefetchColumnRows(it.q.ctx, it.rowNums, it.cols); err != nil {
		it.err = err
		return false
	}
	it.idx = 0
	return true
}

func (it *samplePrefetchEntryIterator) At() ProfileEntry {
	return it.batch[it.idx]
}

func (it *samplePrefetchEntryIterator) Err() error {
	return it.err
}

func (it *samplePrefetchEntryIterator) Close() error {
	it.batch = nil
	it.rowNums = nil
	return it.src.Close()
}

type series struct {
	fingerprint model.Fingerprint
	labels      phlaremodel.Labels
}

type seriesOpts struct {
	allLabels bool // when this is true, groupBy is ignored
	groupBy   []string
}

func getSeries(reader phlaredb.IndexReader, matchers []*labels.Matcher, options ...profileIteratorOption) (map[uint32]series, error) {
	var opts seriesOpts
	for _, f := range options {
		if f.series != nil {
			f.series(&opts)
		}
	}

	postings, err := getPostings(reader, matchers...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = postings.Close()
	}()
	chunks := make([]index.ChunkMeta, 1)
	s := make(map[uint32]series)
	l := make(phlaremodel.Labels, 0, 6)
	for postings.Next() {
		var fp uint64
		if opts.allLabels {
			fp, err = reader.Series(postings.At(), &l, &chunks)
		} else {
			fp, err = reader.SeriesBy(postings.At(), &l, &chunks, opts.groupBy...)
		}
		if err != nil {
			return nil, err
		}
		_, ok := s[chunks[0].SeriesIndex]
		if ok {
			continue
		}
		s[chunks[0].SeriesIndex] = series{
			fingerprint: model.Fingerprint(fp),
			labels:      l.Clone(),
		}
	}
	return s, postings.Err()
}

func getPostings(reader phlaredb.IndexReader, matchers ...*labels.Matcher) (index.Postings, error) {
	if len(matchers) == 0 {
		k, v := index.AllPostingsKey()
		return reader.Postings(k, nil, v)
	}
	return phlaredb.PostingsForMatchers(reader, nil, matchers...)
}

func getSeriesIDs(reader phlaredb.IndexReader, matchers ...*labels.Matcher) (map[uint32]struct{}, error) {
	postings, err := getPostings(reader, matchers...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = postings.Close()
	}()
	visited := make(map[uint32]struct{})
	chunks := make([]index.ChunkMeta, 1)
	for postings.Next() {
		if _, err = reader.Series(postings.At(), nil, &chunks); err != nil {
			return nil, err
		}
		visited[chunks[0].SeriesIndex] = struct{}{}
	}
	if err = postings.Err(); err != nil {
		return nil, err
	}
	return visited, nil
}
