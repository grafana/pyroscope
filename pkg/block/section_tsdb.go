package block

import (
	"context"
	"fmt"

	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/tsdb/index"
	"github.com/grafana/pyroscope/v2/pkg/util/bufferpool"
)

func openDatasetIndex(ctx context.Context, s *Dataset) error {
	return openTSDB(ctx, s)
}

func openTSDB(ctx context.Context, s *Dataset) (err error) {
	offset := s.sectionOffset(SectionTSDB)
	size := s.sectionSize(SectionTSDB)
	tsdb := new(tsdbBuffer)
	defer func() {
		if err != nil {
			_ = tsdb.Close()
		}
	}()
	if buf := s.inMemoryBuffer(); buf != nil {
		offset -= int64(s.offset())
		tsdb.index, err = index.NewReader(index.RealByteSlice(buf[offset : offset+size]))
	} else {
		tsdb.buf = bufferpool.GetBuffer(int(size))
		if err = objstore.ReadRange(ctx, tsdb.buf, s.obj.path, s.obj.storage, offset, size); err == nil {
			tsdb.index, err = index.NewReader(index.RealByteSlice(tsdb.buf.B))
		}
	}
	if err != nil {
		return fmt.Errorf("opening tsdb: %w", err)
	}
	s.tsdb = tsdb
	return nil
}

type tsdbBuffer struct {
	index *index.Reader
	buf   *bufferpool.Buffer
}

func (b *tsdbBuffer) Close() (err error) {
	if b.index != nil {
		err = b.index.Close()
		b.index = nil
	}
	if b.buf != nil {
		bufferpool.Put(b.buf)
		b.buf = nil
	}
	return err
}
