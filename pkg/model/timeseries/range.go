package timeseries

import (
	"cmp"
	"slices"

	"github.com/samber/lo"

	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/v2/pkg/iter"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
)

// RangeSeries aggregates profiles into series.
// Series contains points spaced by step from start to end.
// Profiles from the same step are aggregated into one point.
func RangeSeries(it iter.Iterator[Value], start, end, step int64, aggregation *typesv1.TimeSeriesAggregationType) []*typesv1.Series {
	return rangeSeriesWithLimit(it, start, end, step, aggregation, DefaultMaxExemplarsPerPoint)
}

// RangeSeriesPartial is like RangeSeries with the AVERAGE aggregation, but
// it does not divide: each point holds the sum of its step and, in Count,
// the number of profiles in that sum. Partial series from different blocks
// can be merged and ranged again, and FinalizeAverage divides once at the end.
func RangeSeriesPartial(it iter.Iterator[Value], start, end, step int64) []*typesv1.Series {
	return rangeSeries(it, start, end, step, func() Aggregator {
		return &partialAggregator{sumAggregator: sumAggregator{ts: -1, maxExemplarsPerPoint: DefaultMaxExemplarsPerPoint}}
	})
}

// FinalizeAverage turns partial points made by RangeSeriesPartial into
// averages. Each source series is divided by its own count, and the sources
// of a group are then summed: two pods holding 1 GiB each average to 2 GiB,
// not 1 GiB. Points without a count are left as they are.
func FinalizeAverage(series []*typesv1.Series) []*typesv1.Series {
	for _, s := range series {
		for _, p := range s.Points {
			if p.Count > 0 {
				p.Value /= float64(p.Count)
				p.Count = 0
			}
		}
		s.Labels = slices.DeleteFunc(s.Labels, func(l *typesv1.LabelPair) bool {
			return l.Name == LabelNameSourceSeries
		})
	}
	m := NewMerger(true)
	m.MergeTimeSeries(series)
	return m.TimeSeries()
}

// rangeSeriesWithLimit is an internal function that allows specifying maxExemplarsPerPoint.
func rangeSeriesWithLimit(it iter.Iterator[Value], start, end, step int64, aggregation *typesv1.TimeSeriesAggregationType, maxExemplarsPerPoint int) []*typesv1.Series {
	return rangeSeries(it, start, end, step, func() Aggregator {
		return NewAggregatorWithLimit(aggregation, maxExemplarsPerPoint)
	})
}

func rangeSeries(it iter.Iterator[Value], start, end, step int64, newAggregator func() Aggregator) []*typesv1.Series {
	defer it.Close()
	seriesMap := make(map[uint64]*typesv1.Series)
	aggregators := make(map[uint64]Aggregator)

	if !it.Next() {
		return nil
	}

	// Aggregators consume the value synchronously; reuse one slot rather than
	// letting the interface call move a fresh Value to the heap per row.
	var point Value

	// advance from the start to the end, adding each step results to the map.
Outer:
	for currentStep := start; currentStep <= end; currentStep += step {
		for {
			point = it.At()
			aggregator, ok := aggregators[point.LabelsHash]
			if !ok {
				aggregator = newAggregator()
				aggregators[point.LabelsHash] = aggregator
			}
			if point.Ts > currentStep {
				if !aggregator.IsEmpty() {
					series := seriesMap[point.LabelsHash]
					series.Points = append(series.Points, aggregator.GetAndReset())
				}
				break // no more profiles for the currentStep
			}
			// find or create series
			series, ok := seriesMap[point.LabelsHash]
			if !ok {
				seriesMap[point.LabelsHash] = &typesv1.Series{
					Labels: point.Lbs,
					Points: []*typesv1.Point{},
				}
				aggregator.Add(currentStep, &point)
				if !it.Next() {
					break Outer
				}
				continue
			}
			// Aggregate point if it is in the current step.
			if aggregator.GetTimestamp() == currentStep {
				aggregator.Add(currentStep, &point)
				if !it.Next() {
					break Outer
				}
				continue
			}
			// Next step is missing
			if !aggregator.IsEmpty() {
				series.Points = append(series.Points, aggregator.GetAndReset())
			}
			aggregator.Add(currentStep, &point)
			if !it.Next() {
				break Outer
			}
		}
	}
	for lblHash, aggregator := range aggregators {
		if !aggregator.IsEmpty() {
			seriesMap[lblHash].Points = append(seriesMap[lblHash].Points, aggregator.GetAndReset())
		}
	}
	series := lo.Values(seriesMap)
	slices.SortFunc(series, func(a, b *typesv1.Series) int {
		return phlaremodel.CompareLabelPairs(a.Labels, b.Labels)
	})
	return series
}

// selectTopNExemplarsProto selects the top-N exemplars by value.
func selectTopNExemplarsProto(exemplars []*typesv1.Exemplar, maxExemplars int) []*typesv1.Exemplar {
	if maxExemplars <= 0 || len(exemplars) == 0 {
		return nil
	}
	if len(exemplars) <= maxExemplars {
		res := make([]*typesv1.Exemplar, len(exemplars))
		copy(res, exemplars)
		if len(res) > 1 {
			slices.SortFunc(res, cmpExemplarProto)
		}
		return res
	}
	if maxExemplars == 1 {
		best := exemplars[0]
		for _, ex := range exemplars[1:] {
			if cmpExemplarProto(ex, best) < 0 {
				best = ex
			}
		}
		return []*typesv1.Exemplar{best}
	}

	res := make([]*typesv1.Exemplar, len(exemplars))
	copy(res, exemplars)
	slices.SortFunc(res, cmpExemplarProto)
	return res[:maxExemplars]
}

func cmpExemplarProto(a, b *typesv1.Exemplar) int {
	if c := cmp.Compare(b.Value, a.Value); c != 0 {
		return c
	}
	return cmp.Compare(a.ProfileId, b.ProfileId)
}
