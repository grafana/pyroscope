package block

import (
	"context"
	"fmt"

	"github.com/grafana/pyroscope/v2/pkg/phlaredb/symdb"
)

func openSymbols(ctx context.Context, s *Dataset) (err error) {
	offset := s.sectionOffset(SectionSymbols)
	size := s.sectionSize(SectionSymbols)
	options := []symdb.Option{symdb.WithPrefetchSize(symbolsPrefetchSize)}
	if len(s.meta.TableOfContents) > tocSymbolsIndexOffset {
		options = []symdb.Option{symdb.WithIndexOffset(s.meta.TableOfContents[tocSymbolsIndexOffset])}
	}
	if buf := s.inMemoryBuffer(); buf != nil {
		offset -= int64(s.offset())
		s.symbols, err = symdb.OpenObject(ctx, s.inMemoryBucket(buf), s.obj.path, offset, size)
	} else {
		s.symbols, err = symdb.OpenObject(ctx, s.obj.storage, s.obj.path, offset, size,
			options...)
	}
	if err != nil {
		return fmt.Errorf("opening symbols: %w", err)
	}
	return nil
}
