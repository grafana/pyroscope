package querybackend

import (
	"bytes"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
	"github.com/stretchr/testify/require"

	"github.com/grafana/pyroscope/v2/pkg/iter"
)

func TestSpanProfileIterator(t *testing.T) {
	entries := []ProfileEntry{{RowNum: 0}, {RowNum: 2}, {RowNum: 3}, {RowNum: 5}, {RowNum: 7}, {RowNum: 9}}
	filtered := &spanProfileIterator{
		Iterator: iter.NewSliceIterator(entries),
		ranges:   [][2]int64{{2, 4}, {7, 9}},
	}
	var rows []int64
	for filtered.Next() {
		rows = append(rows, filtered.At().RowNum)
	}
	require.NoError(t, filtered.Err())
	require.Equal(t, []int64{2, 3, 7}, rows)
	require.NoError(t, filtered.Close())
}

func TestIntersectSortedInts(t *testing.T) {
	require.Nil(t, intersectSortedInts(nil, []int{1, 2}))
	require.Nil(t, intersectSortedInts([]int{1, 2}, nil))
	require.Empty(t, intersectSortedInts([]int{0, 2, 4}, []int{1, 3, 5}))
	require.Equal(t, []int{1, 4}, intersectSortedInts([]int{0, 1, 3, 4, 6}, []int{1, 2, 4, 5}))
}

func TestSpanRowRangesSkipsSpanlessRowGroupsAndPreservesIndices(t *testing.T) {
	type row struct {
		SpanID uint64
		Pad    []byte
	}
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[row](
		&buf,
		parquet.MaxRowsPerRowGroup(2),
		parquet.Compression(&parquet.Uncompressed),
	)
	// RG 0 (rows 0..1): all zeros -> spanless
	// RG 1 (rows 2..3): nonzero span -> included
	// RG 2 (rows 4..5): all zeros -> spanless
	// RG 3 (rows 6..7): nonzero span -> included
	_, err := w.Write([]row{
		{SpanID: 0, Pad: make([]byte, 32)},
		{SpanID: 0, Pad: make([]byte, 32)},
		{SpanID: 42, Pad: make([]byte, 32)},
		{SpanID: 0, Pad: make([]byte, 32)},
		{SpanID: 0, Pad: make([]byte, 32)},
		{SpanID: 0, Pad: make([]byte, 32)},
		{SpanID: 99, Pad: make([]byte, 32)},
		{SpanID: 0, Pad: make([]byte, 32)},
	})
	require.NoError(t, err)
	require.NoError(t, w.Close())

	pf, err := parquet.OpenFile(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	ranges, rgs := spanRowRanges(pf.RowGroups(), 0)
	require.Equal(t, [][2]int64{{2, 4}, {6, 8}}, ranges)
	require.Equal(t, []int{1, 3}, rgs)
}

func TestColumnMayHaveSpans(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index *format.ColumnIndex
		want  bool
	}{
		{"missing", nil, true},
		{"empty", &format.ColumnIndex{}, true},
		{"null", &format.ColumnIndex{NullPages: []bool{true}, MinValues: [][]byte{nil}, MaxValues: [][]byte{nil}}, false},
		{"zero", &format.ColumnIndex{MinValues: [][]byte{make([]byte, 8)}, MaxValues: [][]byte{make([]byte, 8)}}, false},
		{"nonzero", &format.ColumnIndex{MinValues: [][]byte{make([]byte, 8)}, MaxValues: [][]byte{{0, 0, 0, 0, 0, 0, 0, 128}}}, true},
		{"mixed", &format.ColumnIndex{NullPages: []bool{true, false}, MinValues: [][]byte{nil, make([]byte, 8)}, MaxValues: [][]byte{nil, {1, 0, 0, 0, 0, 0, 0, 0}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ci parquet.ColumnIndex
			if tc.index != nil {
				ci = parquet.NewColumnIndex(parquet.Int64, tc.index)
			}
			require.Equal(t, tc.want, columnMayHaveSpans(ci))
		})
	}
}
