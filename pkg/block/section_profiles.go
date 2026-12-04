package block

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/parquet-go/parquet-go"
	"github.com/prometheus/common/model"

	"github.com/grafana/pyroscope/v2/pkg/iter"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	phlareparquet "github.com/grafana/pyroscope/v2/pkg/parquet"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/query"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/tsdb/index"
	"github.com/grafana/pyroscope/v2/pkg/util/bufferpool"
	"github.com/grafana/pyroscope/v2/pkg/util/build"
	"github.com/grafana/pyroscope/v2/pkg/util/loser"
)

func openProfileTable(ctx context.Context, s *Dataset) (err error) {
	offset := s.sectionOffset(SectionProfiles)
	size := s.sectionSize(SectionProfiles)
	if buf, relOff := s.inMemorySection(SectionProfiles); buf != nil {
		s.profiles, err = openParquetFile(
			ctx,
			s.inMemoryBucket(buf), s.obj.path, relOff, size,
			0, // Do not prefetch the footer.
			parquet.SkipBloomFilters(true),
			parquet.FileReadMode(parquet.ReadModeSync),
			parquet.ReadBufferSize(4<<10))
	} else if s.obj.local != nil {
		// A downloaded object is read from local disk, where read-ahead
		// and large buffers only hold more memory per column.
		s.profiles, err = openParquetFile(
			ctx,
			s.obj.storage, s.obj.path, offset, size,
			estimateFooterSize(size),
			parquet.SkipBloomFilters(true),
			parquet.FileReadMode(parquet.ReadModeSync),
			parquet.ReadBufferSize(localReadBufferSize))
	} else {
		// Compressed column chunks are cached in memory by the coalescer, so keep
		// parquet-go's per-column bufio buffer minimal to avoid double-buffering.
		s.profiles, err = openParquetFileWithCoalescer(
			ctx,
			s.obj.storage, s.obj.path, offset, size,
			estimateFooterSize(size),
			parquet.SkipBloomFilters(true),
			parquet.FileReadMode(parquet.ReadModeSync),
			parquet.ReadBufferSize(4<<10))
	}
	if err != nil {
		return fmt.Errorf("opening profile parquet table: %w", err)
	}
	return nil
}

type ParquetFile struct {
	*parquet.File

	reader    objstore.ReaderAtCloser
	coalescer *coalescedSectionReader
	cancel    context.CancelFunc

	storage objstore.BucketReader
	path    string
	off     int64
	size    int64
}

func openParquetFile(
	parentCtx context.Context,
	storage objstore.BucketReader,
	path string,
	offset, size, footerSize int64,
	options ...parquet.FileOption,
) (*ParquetFile, error) {
	return openParquetFileInternal(parentCtx, storage, path, offset, size, footerSize, false, options...)
}

func openParquetFileWithCoalescer(
	parentCtx context.Context,
	storage objstore.BucketReader,
	path string,
	offset, size, footerSize int64,
	options ...parquet.FileOption,
) (*ParquetFile, error) {
	return openParquetFileInternal(parentCtx, storage, path, offset, size, footerSize, true, options...)
}

func openParquetFileInternal(
	parentCtx context.Context,
	storage objstore.BucketReader,
	path string,
	offset, size, footerSize int64,
	enableCoalescer bool,
	options ...parquet.FileOption,
) (p *ParquetFile, err error) {
	// Derive from parentCtx without inheriting its cancellation directly, because
	// Dataset.open runs inside an errgroup whose derived context is canceled as
	// soon as Dataset.open returns; instead, Dataset.Open/Close controls lifetime
	// unless parentCtx is already canceled during open.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parentCtx))
	defer func() {
		if err != nil {
			cancel()
		}
	}()

	p = &ParquetFile{
		cancel:  cancel,
		storage: storage,
		path:    path,
		off:     offset,
		size:    size,
	}

	r, err := storage.ReaderAt(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("creating object reader: %w", err)
	}

	var ra io.ReaderAt = io.NewSectionReader(r, offset, size)
	if enableCoalescer {
		p.coalescer = newCoalescedSectionReader(ctx, cancel, ra, storage, path, offset)
		ra = p.coalescer
	}
	if footerSize > 0 {
		buf := bufferpool.GetBuffer(int(footerSize))
		defer func() {
			// Footer is not used after the file was opened.
			bufferpool.Put(buf)
		}()
		if err = p.fetchFooter(parentCtx, buf, footerSize); err != nil {
			_ = r.Close()
			return nil, err
		}
		rf := newReaderWithFooter(ra, buf.B, size)
		defer rf.free()
		ra = rf
	}

	f, err := parquet.OpenFile(ra, size, options...)
	if err != nil {
		if p.coalescer != nil {
			p.coalescer.close()
		}
		_ = r.Close()
		return nil, err
	}

	p.reader = r
	p.File = f
	return p, nil
}

func (f *ParquetFile) RowReader() parquet.RowReader {
	return parquet.NewReader(f.File, schemav1.ProfilesSchema)
}

func footerSize(buf []byte) int64 {
	sb := buf[len(buf)-8 : len(buf)-4]
	s := int64(binary.LittleEndian.Uint32(sb))
	s += 8 // Include the footer size itself and the magic signature.
	return s
}

func (f *ParquetFile) fetchFooter(ctx context.Context, buf *bufferpool.Buffer, estimatedSize int64) error {
	if f.size < 8 {
		return fmt.Errorf("file size is too small to contain a footer")
	}

	// Ensure the footer is at least 8 bytes.
	if estimatedSize < 8 {
		estimatedSize = 8
	}

	// Ensure the footer is not bigger than the file.
	if estimatedSize > f.size {
		estimatedSize = f.size
	}

	// Fetch the footer of estimated size at the estimated offset.
	estimatedOffset := f.off + f.size - estimatedSize
	if err := objstore.ReadRange(ctx, buf, f.path, f.storage, estimatedOffset, estimatedSize); err != nil {
		return err
	}
	s := footerSize(buf.B)
	if estimatedSize >= s {
		// The footer has been fetched.
		return nil
	}

	// reset buffer
	buf.B = buf.B[:0]

	// Fetch exact footer to buf for sure.
	return objstore.ReadRange(ctx, buf, f.path, f.storage, f.off+f.size-s, s)
}

// CancelIO aborts any in-flight or future object-store range reads on this file.
func (f *ParquetFile) CancelIO() {
	if f != nil && f.cancel != nil {
		f.cancel()
	}
}

func (f *ParquetFile) Close() error {
	if f.cancel != nil {
		f.cancel()
	}
	if f.coalescer != nil {
		f.coalescer.close()
	}
	if f.reader != nil {
		return f.reader.Close()
	}
	return nil
}

func (f *ParquetFile) Column(ctx context.Context, columnName string, predicate query.Predicate) query.Iterator {
	idx, _ := query.GetColumnIndexByPath(f.Root(), columnName)
	if idx == -1 {
		return query.NewErrIterator(fmt.Errorf("column '%s' not found in parquet table", columnName))
	}
	return query.NewSyncIterator(ctx, f.RowGroups(), idx, columnName, 1<<10, predicate, columnName)
}

type profilesWriter struct {
	*parquet.GenericWriter[*schemav1.Profile]
	buf      []parquet.Row
	profiles uint64
}

func newProfileWriter(pageBufferSize int, w io.Writer) *profilesWriter {
	return &profilesWriter{
		buf: make([]parquet.Row, 1),
		GenericWriter: parquet.NewGenericWriter[*schemav1.Profile](w,
			parquet.CreatedBy("github.com/grafana/pyroscope/", build.Version, build.Revision),
			parquet.PageBufferSize(pageBufferSize),
			// Note that parquet keeps ALL RG pages in memory (ColumnPageBuffers).
			parquet.MaxRowsPerRowGroup(maxRowsPerRowGroup),
			schemav1.ProfilesSchema,
			// parquet.ColumnPageBuffers(),
		),
	}
}

func (p *profilesWriter) writeRow(e ProfileEntry) error {
	p.buf[0] = parquet.Row(e.Row)
	_, err := p.WriteRows(p.buf)
	p.profiles++
	return err
}

type readerWithFooter struct {
	reader io.ReaderAt
	footer []byte
	offset int64
	size   int64
}

func newReaderWithFooter(r io.ReaderAt, footer []byte, size int64) *readerWithFooter {
	footerSize := int64(len(footer))
	footerOffset := size - footerSize
	return &readerWithFooter{
		reader: r,
		footer: footer,
		offset: footerOffset,
		size:   footerSize,
	}
}

func (f *readerWithFooter) hitsHeaderMagic(off, length int64) bool {
	return off == 0 && length == 4
}

func (f *readerWithFooter) hitsFooter(off, length int64) bool {
	return length <= f.size && off >= f.offset && off+length <= f.offset+f.size
}

var parquetMagic = []byte("PAR1")

func (f *readerWithFooter) free() {
	f.footer = nil
	f.size = -1
}

func (f *readerWithFooter) ReadAt(p []byte, off int64) (n int, err error) {
	if f.hitsHeaderMagic(off, int64(len(p))) {
		copy(p, parquetMagic)
		return len(p), nil
	}
	if f.hitsFooter(off, int64(len(p))) {
		copy(p, f.footer[off-f.offset:])
		return len(p), nil
	}
	return f.reader.ReadAt(p, off)
}

type ProfileEntry struct {
	Dataset *Dataset

	Timestamp   int64
	Fingerprint model.Fingerprint
	Labels      phlaremodel.Labels
	Row         schemav1.ProfileRow

	labels immutableLabels
}

// ProfileEntryView exposes a compaction row to observers without granting
// access to the mutable label pairs used by the iterator.
type ProfileEntryView struct {
	Dataset     *Dataset
	Timestamp   int64
	Fingerprint model.Fingerprint
	Labels      LabelsView
	Row         schemav1.ProfileRow
}

// LabelsView is an immutable view of a profile's labels.
type LabelsView struct{ labels immutableLabels }

func (v LabelsView) Len() int { return len(v.labels) }

func (v LabelsView) Get(name string) string {
	for _, label := range v.labels {
		if label.name == name {
			return label.value
		}
	}
	return ""
}

func (v LabelsView) Range(f func(name, value string)) {
	for _, label := range v.labels {
		f(label.name, label.value)
	}
}

func (e ProfileEntry) View() ProfileEntryView {
	labels := e.labels
	if labels == nil {
		labels = newImmutableLabels(e.Labels)
	}
	return ProfileEntryView{
		Dataset:     e.Dataset,
		Timestamp:   e.Timestamp,
		Fingerprint: e.Fingerprint,
		Labels:      LabelsView{labels: labels},
		Row:         e.Row,
	}
}

func NewMergeRowProfileIterator(src []*Dataset) (iter.Iterator[ProfileEntry], error) {
	its := make([]iter.Iterator[ProfileEntry], len(src))
	for i, s := range src {
		it, err := NewProfileRowIterator(s)
		if err != nil {
			return nil, err
		}
		its[i] = it
	}
	if len(its) == 1 {
		return its[0], nil
	}
	return iter.NewTreeIterator(loser.New(
		its,
		ProfileEntry{
			Timestamp: math.MaxInt64,
		},
		func(it iter.Iterator[ProfileEntry]) ProfileEntry { return it.At() },
		func(r1, r2 ProfileEntry) bool {
			// first handle max profileRow if it's either r1 or r2
			if r1.Timestamp == math.MaxInt64 {
				return false
			}
			if r2.Timestamp == math.MaxInt64 {
				return true
			}
			// then handle normal profileRows
			if cmp := phlaremodel.CompareLabelPairs(r1.Labels, r2.Labels); cmp != 0 {
				return cmp < 0
			}
			return r1.Timestamp < r2.Timestamp
		},
		func(it iter.Iterator[ProfileEntry]) { _ = it.Close() },
	)), nil
}

type profileRowIterator struct {
	reader      *Dataset
	index       phlaredb.IndexReader
	profiles    iter.Iterator[parquet.Row]
	allPostings index.Postings
	err         error

	currentRow       ProfileEntry
	currentSeriesIdx uint32
	chunks           []index.ChunkMeta
}

// NewProfileRowIterator takes ownership of one open dataset reference on
// success. Closing the iterator releases that reference. On error, ownership
// remains with the caller.
func NewProfileRowIterator(s *Dataset) (iter.Iterator[ProfileEntry], error) {
	k, v := index.AllPostingsKey()
	tsdb := s.Index()
	allPostings, err := tsdb.Postings(k, nil, v)
	if err != nil {
		return nil, err
	}
	if s.profiles != nil && s.profiles.coalescer != nil {
		numRGs := len(s.profiles.RowGroups())
		numCols := len(s.profiles.Schema().Columns())
		if numRGs > 0 && numCols > 0 {
			rgs := make([]int, numRGs)
			for i := range rgs {
				rgs[i] = i
			}
			cols := make([]int, numCols)
			for i := range cols {
				cols[i] = i
			}
			if err := s.profiles.PrefetchColumns(s.profiles.coalescer.ctx, rgs, cols); err != nil {
				_ = allPostings.Close()
				return nil, err
			}
		}
	}
	return &profileRowIterator{
		reader:           s,
		index:            tsdb,
		profiles:         phlareparquet.NewBufferedRowReaderIterator(s.ProfileRowReader(), 4),
		allPostings:      allPostings,
		currentSeriesIdx: math.MaxUint32,
		chunks:           make([]index.ChunkMeta, 1),
	}, nil
}

func (p *profileRowIterator) At() ProfileEntry {
	return p.currentRow
}

func (p *profileRowIterator) Next() bool {
	if !p.profiles.Next() {
		return false
	}
	p.currentRow.Dataset = p.reader
	p.currentRow.Row = schemav1.ProfileRow(p.profiles.At())
	seriesIndex := p.currentRow.Row.SeriesIndex()
	p.currentRow.Timestamp = p.currentRow.Row.TimeNanos()
	// do we have a new series?
	if seriesIndex == p.currentSeriesIdx {
		return true
	}
	p.currentSeriesIdx = seriesIndex
	if !p.allPostings.Next() {
		if err := p.allPostings.Err(); err != nil {
			p.err = err
			return false
		}
		p.err = errors.New("unexpected end of postings")
		return false
	}

	fp, err := p.index.Series(p.allPostings.At(), &p.currentRow.Labels, &p.chunks)
	if err != nil {
		p.err = err
		return false
	}
	p.currentRow.Fingerprint = model.Fingerprint(fp)
	p.currentRow.labels = p.snapshotLabels(p.currentRow.Labels)
	return true
}

func (p *profileRowIterator) snapshotLabels(labels phlaremodel.Labels) immutableLabels {
	// Snapshots may outlive the current series through the dataset index or
	// observer views. Give each snapshot its own backing array so retaining
	// one series does not also retain labels from other input series.
	return newImmutableLabels(labels)
}

func (p *profileRowIterator) Err() error {
	if p.err != nil {
		return p.err
	}
	return p.profiles.Err()
}

func (p *profileRowIterator) Close() error {
	return p.reader.Close()
}
