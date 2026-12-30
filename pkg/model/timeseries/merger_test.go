package timeseries

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/testhelper"
)

func Test_SeriesMerger(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   [][]*typesv1.Series
		out  []*typesv1.Series
	}{
		{
			name: "empty",
			in:   [][]*typesv1.Series{},
			out:  []*typesv1.Series(nil),
		},
		{
			name: "merge two series",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foor", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
				},
				{
					{Labels: phlaremodel.LabelsFromStrings("foor", "bar"), Points: []*typesv1.Point{{Timestamp: 2, Value: 2}}},
				},
			},
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foor", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}}},
			},
		},
		{
			name: "merge multiple series",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foor", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foor", "buzz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}}},
				},
				{
					{Labels: phlaremodel.LabelsFromStrings("foor", "bar"), Points: []*typesv1.Point{{Timestamp: 2, Value: 2}}},
					{Labels: phlaremodel.LabelsFromStrings("foor", "buzz"), Points: []*typesv1.Point{{Timestamp: 3, Value: 3}}},
				},
			},
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foor", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}}},
				{Labels: phlaremodel.LabelsFromStrings("foor", "buzz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 3, Value: 3}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.EqualProto(t, tc.out, MergeSeries(nil, tc.in...))
		})
	}
}

func Test_SeriesMerger_Annotations(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   [][]*typesv1.Series
		out  []*typesv1.Series
	}{
		{
			name: "merge two distinct annotations",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     1,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value1"},
								},
							},
						},
					},
				},
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     2,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value2"},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1,
							Value:     3,
							Annotations: []*typesv1.ProfileAnnotation{
								{Key: "key1", Value: "value1"},
								{Key: "key1", Value: "value2"},
							},
						},
					},
				},
			},
		},
		{
			name: "merge duplicate annotations",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     1,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value1"},
									{Key: "key2", Value: "value2"},
								},
							},
						},
					},
				},
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     2,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value1"},
									{Key: "key3", Value: "value3"},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1,
							Value:     3,
							Annotations: []*typesv1.ProfileAnnotation{
								{Key: "key1", Value: "value1"},
								{Key: "key2", Value: "value2"},
								{Key: "key3", Value: "value3"},
							},
						},
					},
				},
			},
		},
		{
			name: "merge all duplicate annotations",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     1,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value1"},
									{Key: "key2", Value: "value2"},
								},
							},
						},
					},
				},
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     2,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value1"},
									{Key: "key2", Value: "value2"},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1,
							Value:     3,
							Annotations: []*typesv1.ProfileAnnotation{
								{Key: "key1", Value: "value1"},
								{Key: "key2", Value: "value2"},
							},
						},
					},
				},
			},
		},
		{
			name: "annotations sorted by key then value",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     1,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "z", Value: "last"},
									{Key: "a", Value: "first"},
								},
							},
						},
					},
				},
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     2,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "m", Value: "middle"},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1,
							Value:     3,
							Annotations: []*typesv1.ProfileAnnotation{
								{Key: "a", Value: "first"},
								{Key: "m", Value: "middle"},
								{Key: "z", Value: "last"},
							},
						},
					},
				},
			},
		},
		{
			name: "empty annotations on one side",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp:   1,
								Value:       1,
								Annotations: []*typesv1.ProfileAnnotation{},
							},
						},
					},
				},
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     2,
								Annotations: []*typesv1.ProfileAnnotation{
									{Key: "key1", Value: "value1"},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1,
							Value:     3,
							Annotations: []*typesv1.ProfileAnnotation{
								{Key: "key1", Value: "value1"},
							},
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.EqualProto(t, tc.out, MergeSeries(nil, tc.in...))
		})
	}
}

func Test_SeriesMerger_Overlap_Sum(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   [][]*typesv1.Series
		out  []*typesv1.Series
	}{
		{
			name: "merge deduplicate overlapping series",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
				},
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 1}}},
				},
			},
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 1}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 1}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.EqualProto(t, tc.out, MergeSeries(nil, tc.in...))
		})
	}
}

func Test_SeriesMerger_Top(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   [][]*typesv1.Series
		out  []*typesv1.Series
		top  int
	}{
		{
			name: "top == len",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
				},
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
				},
			},
			top: 2,
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 2}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 1}}},
			},
		},
		{
			name: "top < len",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
				},
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
				},
			},
			top: 1,
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 2}}},
			},
		},
		{
			name: "top > len",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
				},
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
				},
			},
			top: 3,
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foo", "baz"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 2}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "bar"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 1}}},
			},
		},
		{
			name: "order",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "d"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "e"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "c"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "a"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "b"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 3}}},
				},
			},
			top: 4,
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foo", "b"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 3}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "a"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "c"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "d"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
			},
		},
		{
			name: "k == 0",
			in: [][]*typesv1.Series{
				{
					{Labels: phlaremodel.LabelsFromStrings("foo", "d"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "c"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "a"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
					{Labels: phlaremodel.LabelsFromStrings("foo", "b"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 3}}},
				},
			},
			top: 0,
			out: []*typesv1.Series{
				{Labels: phlaremodel.LabelsFromStrings("foo", "b"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 3}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "a"), Points: []*typesv1.Point{{Timestamp: 2, Value: 1}, {Timestamp: 3, Value: 2}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "c"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
				{Labels: phlaremodel.LabelsFromStrings("foo", "d"), Points: []*typesv1.Point{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 1}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMerger(true)
			for _, s := range tc.in {
				m.MergeTimeSeries(s)
			}
			testhelper.EqualProto(t, tc.out, m.Top(tc.top))
		})
	}
}

func Test_SeriesMerger_WithExemplars(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   [][]*typesv1.Series
		out  []*typesv1.Series
	}{
		{
			name: "merge keeps highest value exemplar per profile ID",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     10,
								Exemplars: []*typesv1.Exemplar{
									{ProfileId: "prof-1", Value: 100, Timestamp: 1},
								},
							},
						},
					},
				},
				{
					{
						Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1,
								Value:     20,
								Exemplars: []*typesv1.Exemplar{
									{ProfileId: "prof-1", Value: 500, Timestamp: 1},
									{ProfileId: "prof-2", Value: 200, Timestamp: 1},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("foo", "bar"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1,
							Value:     30,
							Exemplars: []*typesv1.Exemplar{
								{ProfileId: "prof-1", Value: 500, Timestamp: 1},
								{ProfileId: "prof-2", Value: 200, Timestamp: 1},
							},
						},
					},
				},
			},
		},
		{
			name: "merge preserves exemplar labels",
			in: [][]*typesv1.Series{
				{
					{
						Labels: phlaremodel.LabelsFromStrings("service_name", "api"),
						Points: []*typesv1.Point{
							{
								Timestamp: 1000,
								Value:     100,
								Exemplars: []*typesv1.Exemplar{
									{
										ProfileId: "prof-1",
										Value:     100,
										Timestamp: 1000,
										Labels:    []*typesv1.LabelPair{}, // Simplified for test - merger tests don't need actual labels
									},
								},
							},
						},
					},
				},
			},
			out: []*typesv1.Series{
				{
					Labels: phlaremodel.LabelsFromStrings("service_name", "api"),
					Points: []*typesv1.Point{
						{
							Timestamp: 1000,
							Value:     100,
							Exemplars: []*typesv1.Exemplar{
								{
									ProfileId: "prof-1",
									Value:     100,
									Timestamp: 1000,
									Labels:    []*typesv1.LabelPair{},
								},
							},
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.EqualProto(t, tc.out, MergeSeries(nil, tc.in...))
		})
	}
}

var permutations3 = [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}

func Test_SeriesMerger_Sum_IndependentOfReportOrder(t *testing.T) {
	// The bucket total of series "a" is rounding-sensitive: depending on the
	// summation order it is either 0 or 1, which also decides whether "a"
	// or "b" (total 0.5) is the top series.
	values := []float64{1e16, 1, -1e16}
	reports := func() [][]*typesv1.Series {
		r := make([][]*typesv1.Series, len(values))
		for i, v := range values {
			r[i] = []*typesv1.Series{{
				Labels: phlaremodel.LabelsFromStrings("s", "a"),
				Points: []*typesv1.Point{{Timestamp: 1, Value: v}},
			}}
		}
		r[0] = append(r[0], &typesv1.Series{
			Labels: phlaremodel.LabelsFromStrings("s", "b"),
			Points: []*typesv1.Point{{Timestamp: 1, Value: 0.5}},
		})
		return r
	}

	var wantValue float64
	var wantTop string
	for i, perm := range permutations3 {
		r := reports()
		m := NewMerger(true)
		for _, idx := range perm {
			m.MergeTimeSeries(r[idx])
		}
		top := m.Top(1)
		require.Len(t, top, 1)
		var value float64
		for _, s := range top {
			if phlaremodel.Labels(s.Labels).Get("s") == "a" {
				value = s.Points[0].Value
			}
		}
		topName := phlaremodel.Labels(top[0].Labels).Get("s")
		if i == 0 {
			wantValue, wantTop = value, topName
			continue
		}
		assert.Equal(t, wantTop, topName, "top series for report order %v", perm)
		assert.Equal(t, wantValue, value, "bucket value for report order %v", perm)
	}
}

func Test_SeriesMerger_EqualValueExemplars_IndependentOfReportOrder(t *testing.T) {
	newReport := func(spanID string, labels ...string) []*typesv1.Series {
		return []*typesv1.Series{{
			Labels: phlaremodel.LabelsFromStrings("s", "a"),
			Points: []*typesv1.Point{{
				Timestamp: 1,
				Value:     1,
				Exemplars: []*typesv1.Exemplar{{
					ProfileId: "prof-1",
					SpanId:    spanID,
					Value:     100,
					Timestamp: 1,
					Labels:    phlaremodel.LabelsFromStrings(labels...),
				}},
			}},
		}}
	}
	for _, order := range [][]string{{"span-b", "span-a"}, {"span-a", "span-b"}} {
		m := NewMerger(true)
		for _, spanID := range order {
			m.MergeTimeSeries(newReport(spanID, "env", "prod", "span", spanID))
		}
		out := m.TimeSeries()
		require.Len(t, out, 1)
		require.Len(t, out[0].Points, 1)
		require.Len(t, out[0].Points[0].Exemplars, 1)
		ex := out[0].Points[0].Exemplars[0]
		assert.Equal(t, "span-a", ex.SpanId, "merge order %v", order)
		// Labels are still intersected across the merged exemplars.
		assert.Equal(t, []*typesv1.LabelPair{{Name: "env", Value: "prod"}}, ex.Labels, "merge order %v", order)
	}
}
