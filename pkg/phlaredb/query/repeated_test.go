package query

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/pyroscope/v2/pkg/iter"
)

type repeatedTestRow struct {
	List []int64
}

type testRowGetter struct {
	RowNum int64
}

func (t testRowGetter) RowNumber() int64 {
	return t.RowNum
}

func Test_RepeatedRowIterator_SingleColumn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     []testRowGetter
		rgs      [][]repeatedTestRow
		expected []RepeatedRow[testRowGetter]
		readSize int
	}{
		{
			name: "single row group no repeated and repeated",
			rows: []testRowGetter{
				{0},
				{1},
				{2},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 1, 1, 1}},
					{[]int64{2}},
					{[]int64{3, 4}},
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1), parquet.ValueOf(1), parquet.ValueOf(1), parquet.ValueOf(1)}}},
				{testRowGetter{1}, [][]parquet.Value{{parquet.ValueOf(2)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(3), parquet.ValueOf(4)}}},
			},
		},
		{
			name: "multiple row group no repeated skip group and page",
			rows: []testRowGetter{
				{0},
				{2},
				{7},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1}},
					{[]int64{2}},
					{[]int64{3}},
				},
				{
					{[]int64{4}},
					{[]int64{5}},
					{[]int64{6}},
				},
				{
					{[]int64{7}},
					{[]int64{8}},
					{[]int64{9}},
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(3)}}},
				{testRowGetter{7}, [][]parquet.Value{{parquet.ValueOf(8)}}},
			},
		},
		{
			name: "single row group",
			rows: []testRowGetter{
				{0},
				{1},
				{2},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 2, 3}},
					{[]int64{4, 5, 6}},
					{[]int64{7, 8, 9}},
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1), parquet.ValueOf(2), parquet.ValueOf(3)}}},
				{testRowGetter{1}, [][]parquet.Value{{parquet.ValueOf(4), parquet.ValueOf(5), parquet.ValueOf(6)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(7), parquet.ValueOf(8), parquet.ValueOf(9)}}},
			},
		},
		{
			name: "skip row group",
			rows: []testRowGetter{
				{0}, {1}, {2}, {6}, {7}, {8},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 2, 3}},
					{[]int64{4, 5, 6}},
					{[]int64{7, 8, 9}},
				},
				{
					{[]int64{10, 11, 12}},
					{[]int64{13, 14, 15}},
					{[]int64{16, 17, 18}},
				},
				{
					{[]int64{19, 20, 21}},
					{[]int64{22, 23, 24}},
					{[]int64{25, 26, 27}},
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1), parquet.ValueOf(2), parquet.ValueOf(3)}}},
				{testRowGetter{1}, [][]parquet.Value{{parquet.ValueOf(4), parquet.ValueOf(5), parquet.ValueOf(6)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(7), parquet.ValueOf(8), parquet.ValueOf(9)}}},
				{testRowGetter{6}, [][]parquet.Value{{parquet.ValueOf(19), parquet.ValueOf(20), parquet.ValueOf(21)}}},
				{testRowGetter{7}, [][]parquet.Value{{parquet.ValueOf(22), parquet.ValueOf(23), parquet.ValueOf(24)}}},
				{testRowGetter{8}, [][]parquet.Value{{parquet.ValueOf(25), parquet.ValueOf(26), parquet.ValueOf(27)}}},
			},
		},
		{
			name: "single row group skip through page",
			rows: []testRowGetter{
				{1},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 2, 3}},
					{[]int64{4, 5, 6}},
					{[]int64{7, 8, 9}},
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{1}, [][]parquet.Value{{parquet.ValueOf(4), parquet.ValueOf(5), parquet.ValueOf(6)}}},
			},
		},
		{
			name: "multiple row group skip within page",
			rows: []testRowGetter{
				{0},
				{2},
				{5},
				{7},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 2, 3}}, // 0
					{[]int64{4, 5, 6}},
					{[]int64{7, 8, 9}}, // 2
					{[]int64{0, 0, 0}},
					{[]int64{0, 0, 0}},
				},
				{
					{[]int64{10, 11, 12}}, // 5
					{[]int64{0, 0, 0}},
					{[]int64{13, 14, 15}}, // 7

				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1), parquet.ValueOf(2), parquet.ValueOf(3)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(7), parquet.ValueOf(8), parquet.ValueOf(9)}}},
				{testRowGetter{5}, [][]parquet.Value{{parquet.ValueOf(10), parquet.ValueOf(11), parquet.ValueOf(12)}}},
				{testRowGetter{7}, [][]parquet.Value{{parquet.ValueOf(13), parquet.ValueOf(14), parquet.ValueOf(15)}}},
			},
		},
		{
			name: "multiple row group skip within and through pages and row group",
			rows: []testRowGetter{
				{0},
				{2},
				{8},
				{10},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 2, 3}}, // 0
					{[]int64{4, 5, 6}},
					{[]int64{7, 8, 9}}, // 2
					{[]int64{0, 0, 0}},
					{[]int64{0, 0, 0}},
				},
				{
					{[]int64{0, 0, 0}},
					{[]int64{0, 0, 0}},
					{[]int64{0, 0, 0}},
				},
				{
					{[]int64{10, 11, 12}}, // 8
					{[]int64{0, 0, 0}},
					{[]int64{13, 14, 15}}, // 10

				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1), parquet.ValueOf(2), parquet.ValueOf(3)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(7), parquet.ValueOf(8), parquet.ValueOf(9)}}},
				{testRowGetter{8}, [][]parquet.Value{{parquet.ValueOf(10), parquet.ValueOf(11), parquet.ValueOf(12)}}},
				{testRowGetter{10}, [][]parquet.Value{{parquet.ValueOf(13), parquet.ValueOf(14), parquet.ValueOf(15)}}},
			},
		},
		{
			name: "multiple row group skip within and through pages and row group mix repeated",
			rows: []testRowGetter{
				{0},
				{2},
				{8},
				{10},
			},
			rgs: [][]repeatedTestRow{
				{
					{[]int64{1, 2, 3}}, // 0
					{[]int64{4, 5}},
					{[]int64{7}}, // 2
					{[]int64{0}},
					{[]int64{0, 0, 0}},
				},
				{
					{[]int64{0, 0, 0}},
					{[]int64{0, 0, 0}},
					{[]int64{0, 0, 0}},
				},
				{
					{[]int64{10, 11, 12}}, // 8
					{[]int64{0, 0, 0}},
					{[]int64{13, 14}}, // 10

				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{testRowGetter{0}, [][]parquet.Value{{parquet.ValueOf(1), parquet.ValueOf(2), parquet.ValueOf(3)}}},
				{testRowGetter{2}, [][]parquet.Value{{parquet.ValueOf(7)}}},
				{testRowGetter{8}, [][]parquet.Value{{parquet.ValueOf(10), parquet.ValueOf(11), parquet.ValueOf(12)}}},
				{testRowGetter{10}, [][]parquet.Value{{parquet.ValueOf(13), parquet.ValueOf(14)}}},
			},
		},
	} {
		tc := tc
		for _, readSize := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 10000} {
			tc.readSize = readSize
			t.Run(tc.name+fmt.Sprintf("_rs_%d", readSize), func(t *testing.T) {
				var groups []parquet.RowGroup
				for _, rg := range tc.rgs {
					buffer := parquet.NewBuffer()
					for _, row := range rg {
						require.NoError(t, buffer.Write(row))
					}
					groups = append(groups, buffer)
				}
				actual := readRepeatedRowIterator(t,
					NewRepeatedRowIterator(context.Background(),
						iter.NewSliceIterator(tc.rows), groups, 0))
				if diff := cmp.Diff(tc.expected, actual, int64ParquetComparer()); diff != "" {
					t.Errorf("result mismatch (-want +got):\n%s", diff)
				}
			})
		}

	}
}

func Test_RepeatedRowIterator_Cancellation(t *testing.T) {
	var groups []parquet.RowGroup
	for _, rg := range [][]repeatedTestRow{
		{
			{[]int64{1, 1, 1, 1}},
			{[]int64{2}},
			{[]int64{3, 4}},
		},
	} {
		buffer := parquet.NewBuffer()
		for _, row := range rg {
			require.NoError(t, buffer.Write(row))
		}
		groups = append(groups, buffer)
	}

	rows := iter.NewSliceIterator([]testRowGetter{{0}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	it := NewRepeatedRowIterator(ctx, rows, groups, 0)
	assert.False(t, it.Next())
	assert.Error(t, context.Canceled, it.Err())
	assert.NoError(t, it.Close())
}

type multiColumnItem struct {
	X int64
	Y int64
}

type multiColumnRepeatedTestRow struct {
	List []multiColumnItem
}

type rejectRepeatedPagePredicate struct{ pages int }

func (p *rejectRepeatedPagePredicate) KeepColumnChunk(parquet.ColumnIndex) bool { return true }
func (p *rejectRepeatedPagePredicate) KeepPage(parquet.Page) bool {
	p.pages++
	return false
}
func (p *rejectRepeatedPagePredicate) KeepValue(parquet.Value) bool {
	panic("page filtering must not decode individual values")
}

// Reading the payload column is a failure when the selector rejects every row.
type unreadPayloadRowGroup struct{ parquet.RowGroup }

func (g unreadPayloadRowGroup) ColumnChunks() []parquet.ColumnChunk {
	chunks := append([]parquet.ColumnChunk(nil), g.RowGroup.ColumnChunks()...)
	chunks[1] = unreadPayloadChunk{chunks[1]}
	return chunks
}

type unreadPayloadChunk struct{ parquet.ColumnChunk }

func (c unreadPayloadChunk) Pages() parquet.Pages {
	panic("payload column read despite selector page rejection")
}

func Test_RepeatedRowIterator_PagePredicate(t *testing.T) {
	buffer := parquet.NewBuffer()
	for i := 0; i < 3; i++ {
		require.NoError(t, buffer.Write(multiColumnRepeatedTestRow{List: []multiColumnItem{{X: 1, Y: 2}}}))
	}
	p := new(rejectRepeatedPagePredicate)
	rows := iter.NewSliceIterator([]testRowGetter{{0}, {1}, {2}})
	it := NewRepeatedRowIteratorWithOptions(context.Background(), rows, []parquet.RowGroup{unreadPayloadRowGroup{buffer}}, []int{0, 1},
		WithPagePredicate(0, p),
		WithSamplePredicate(func([][]parquet.Value, int) bool {
			t.Fatal("sample predicate called for rejected page")
			return true
		}))
	require.False(t, it.Next())
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	require.Equal(t, 1, p.pages)
}

func Test_RepeatedRowIterator_PagePredicate_Resume(t *testing.T) {
	rejected, accepted := parquet.NewBuffer(), parquet.NewBuffer()
	for i := 0; i < 2; i++ {
		require.NoError(t, rejected.Write(multiColumnRepeatedTestRow{List: []multiColumnItem{{X: 1, Y: 10}}}))
	}
	require.NoError(t, accepted.Write(multiColumnRepeatedTestRow{List: []multiColumnItem{{X: 2, Y: 20}, {X: 3, Y: 30}}}))
	rows := iter.NewSliceIterator([]testRowGetter{{0}, {1}, {2}})
	it := NewRepeatedRowIteratorWithOptions(context.Background(), rows,
		[]parquet.RowGroup{unreadPayloadRowGroup{rejected}, accepted}, []int{0, 1},
		WithPagePredicate(0, NewIntBetweenPredicate(2, 2)),
		WithSamplePredicate(func(values [][]parquet.Value, i int) bool { return values[0][i].Int64() == 2 }))
	defer func() { require.NoError(t, it.Close()) }()
	require.True(t, it.Next())
	got := it.At()
	require.Equal(t, int64(2), got.Row.RowNumber())
	require.Len(t, got.Values[0], 1)
	require.Len(t, got.Values[1], 1)
	require.Equal(t, int64(2), got.Values[0][0].Int64())
	require.Equal(t, int64(20), got.Values[1][0].Int64())
	require.False(t, it.Next())
	require.NoError(t, it.Err())
}

func Test_RepeatedRowIterator_Predicate(t *testing.T) {
	buffer := parquet.NewBuffer()
	for _, row := range []multiColumnRepeatedTestRow{
		{List: []multiColumnItem{{X: 1, Y: 10}, {X: 2, Y: 20}, {X: 3, Y: 30}}},
		{List: []multiColumnItem{{X: 1, Y: 40}}},
		{List: []multiColumnItem{{X: 2, Y: 50}}},
	} {
		require.NoError(t, buffer.Write(row))
	}
	rows := iter.NewSliceIterator([]testRowGetter{{0}, {1}, {2}})
	it := NewRepeatedRowIteratorWithOptions(context.Background(), rows, []parquet.RowGroup{buffer}, []int{0, 1},
		WithSamplePredicate(func(values [][]parquet.Value, i int) bool { return values[0][i].Int64() == 2 }))
	defer func() { require.NoError(t, it.Close()) }()
	for _, want := range []struct{ row, value int64 }{{0, 20}, {2, 50}} {
		require.True(t, it.Next())
		got := it.At()
		require.Equal(t, want.row, got.Row.RowNumber())
		require.Len(t, got.Values[0], 1)
		require.Len(t, got.Values[1], 1)
		require.Equal(t, int64(2), got.Values[0][0].Int64())
		require.Equal(t, want.value, got.Values[1][0].Int64())
	}
	require.False(t, it.Next())
	require.NoError(t, it.Err())
}

func Test_RepeatedRowPageIterator_MultipleColumns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     []testRowGetter
		rgs      [][]multiColumnRepeatedTestRow
		expected []RepeatedRow[testRowGetter]
	}{
		{
			name: "single row group",
			rows: []testRowGetter{
				{0},
			},
			rgs: [][]multiColumnRepeatedTestRow{
				{
					{
						List: []multiColumnItem{
							{1, 2},
							{3, 4},
							{5, 6},
						},
					},
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{
					testRowGetter{0},
					[][]parquet.Value{
						{parquet.ValueOf(1), parquet.ValueOf(3), parquet.ValueOf(5)},
						{parquet.ValueOf(2), parquet.ValueOf(4), parquet.ValueOf(6)},
					},
				},
			},
		},
		{
			name: "row group and page seek",
			rows: []testRowGetter{
				{1},
				{4},
				{7},
			},
			rgs: [][]multiColumnRepeatedTestRow{
				{
					{List: []multiColumnItem{{0, 0}, {0, 0}}},
					{List: []multiColumnItem{{1, 2}, {3, 4}}}, // 1
					{List: []multiColumnItem{{0, 0}, {0, 0}}},
				},
				{
					{List: []multiColumnItem{{0, 0}, {0, 0}}},
					{List: []multiColumnItem{{5, 6}, {7, 8}}}, // 4
					{List: []multiColumnItem{{0, 0}, {0, 0}}},
					{List: []multiColumnItem{{0, 0}, {0, 0}}},
					{List: []multiColumnItem{{9, 10}}}, // 7
				},
			},
			expected: []RepeatedRow[testRowGetter]{
				{
					testRowGetter{1},
					[][]parquet.Value{
						{parquet.ValueOf(1), parquet.ValueOf(3)},
						{parquet.ValueOf(2), parquet.ValueOf(4)},
					},
				},
				{
					testRowGetter{4},
					[][]parquet.Value{
						{parquet.ValueOf(5), parquet.ValueOf(7)},
						{parquet.ValueOf(6), parquet.ValueOf(8)},
					},
				},
				{
					testRowGetter{7},
					[][]parquet.Value{
						{parquet.ValueOf(9)},
						{parquet.ValueOf(10)},
					},
				},
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var groups []parquet.RowGroup
			for _, rg := range tc.rgs {
				buffer := parquet.NewBuffer()
				for _, row := range rg {
					require.NoError(t, buffer.Write(row))
				}
				groups = append(groups, buffer)
			}
			actual := readRepeatedRowIterator(t,
				NewRepeatedRowIterator(context.Background(),
					iter.NewSliceIterator(tc.rows), groups, 0, 1),
			)
			if diff := cmp.Diff(tc.expected, actual, int64ParquetComparer()); diff != "" {
				t.Errorf("result mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Repeated sample columns must stay aligned across asynchronous batch boundaries.
func Test_RepeatedRowIterator_MultipleColumnsAcrossDefaultBatches(t *testing.T) {
	buffer := parquet.NewBuffer()
	var rows []testRowGetter
	var expected []RepeatedRow[testRowGetter]
	for i := 0; i < 3*defaultBatchSize+1; i++ {
		var items []multiColumnItem
		values := make([][]parquet.Value, 2)
		for j := 0; j <= i%3; j++ {
			a, b := int64(i*10+j), int64(i*100+j)
			items = append(items, multiColumnItem{a, b})
			values[0] = append(values[0], parquet.ValueOf(a))
			values[1] = append(values[1], parquet.ValueOf(b))
		}
		require.NoError(t, buffer.Write(multiColumnRepeatedTestRow{List: items}))
		rows = append(rows, testRowGetter{int64(i)})
		expected = append(expected, RepeatedRow[testRowGetter]{Row: rows[i], Values: values})
	}
	actual := readRepeatedRowIterator(t, NewRepeatedRowIterator(
		context.Background(), iter.NewSliceIterator(rows), []parquet.RowGroup{buffer}, 0, 1,
	))
	if diff := cmp.Diff(expected, actual, int64ParquetComparer()); diff != "" {
		t.Errorf("result mismatch (-want +got):\n%s", diff)
	}
}

func readRepeatedRowIterator(t *testing.T, it iter.Iterator[RepeatedRow[testRowGetter]]) []RepeatedRow[testRowGetter] {
	defer func() {
		require.NoError(t, it.Close())
	}()
	var result []RepeatedRow[testRowGetter]
	for it.Next() {
		current := RepeatedRow[testRowGetter]{
			Row:    it.At().Row,
			Values: make([][]parquet.Value, len(it.At().Values)),
		}
		for i, v := range it.At().Values {
			current.Values[i] = make([]parquet.Value, len(v))
			copy(current.Values[i], v)
		}
		if len(result) > 0 && current.Row.RowNumber() == result[len(result)-1].Row.RowNumber() {
			for i, v := range current.Values {
				result[len(result)-1].Values[i] = append(result[len(result)-1].Values[i], v...)
			}
			continue
		}

		result = append(result, current)
	}
	require.NoError(t, it.Err())
	return result
}

func int64ParquetComparer() cmp.Option {
	return cmp.Comparer(func(x, y parquet.Value) bool {
		return x.Int64() == y.Int64()
	})
}
