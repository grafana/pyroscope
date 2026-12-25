// Package timeseries provides types for building and aggregating time series data.
//
// NOTE: This is the old time series implementation using string labels.
// Currently used for all time series queries except exemplar retrieval.
// Over time, we want to migrate to pkg/model/timeseriescompact which uses
// attribute table interning for better performance, and remove this package.
package timeseries

import (
	"cmp"
	"encoding/binary"
	"slices"
	"strconv"

	"github.com/prometheus/common/model"
	"github.com/samber/lo"

	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
)

// LabelNameSourceSeries holds the fingerprint of the source series a series
// was built from, when a Builder keeps source series apart. It never leaves
// the query backend: FinalizeAverage removes it.
const LabelNameSourceSeries = "__source_series__"

type Builder struct {
	labelBuf []byte
	by       []string

	separateSources bool

	series seriesByLabels

	exemplarBuilders map[string]*exemplarBuilder
}

func NewBuilder(by ...string) *Builder {
	var b Builder
	b.Init(by...)
	return &b
}

func (s *Builder) Init(by ...string) {
	s.series = make(seriesByLabels)
	s.labelBuf = make([]byte, 0, 1024)
	s.by = by
	s.exemplarBuilders = make(map[string]*exemplarBuilder)
}

// SeparateSources makes the builder keep a series per source series (per
// fingerprint) within each group, labelled with LabelNameSourceSeries. An
// average of a gauge is taken per source series and then summed, so the
// sources must stay apart until FinalizeAverage.
func (s *Builder) SeparateSources() {
	s.separateSources = true
}

// Add adds a data point with full labels.
// The series is grouped by the 'by' labels, but exemplars retain full labels.
func (s *Builder) Add(fp model.Fingerprint, lbs phlaremodel.Labels, ts int64, value float64, annotations schemav1.Annotations, profileID string) {
	s.labelBuf = lbs.BytesWithLabels(s.labelBuf, s.by...)
	if s.separateSources {
		s.labelBuf = binary.BigEndian.AppendUint64(s.labelBuf, uint64(fp))
	}

	pAnnotations := make([]*typesv1.ProfileAnnotation, 0, len(annotations.Keys))
	for i := range len(annotations.Keys) {
		pAnnotations = append(pAnnotations, &typesv1.ProfileAnnotation{
			Key:   annotations.Keys[i],
			Value: annotations.Values[i],
		})
	}

	// Inline string(s.labelBuf) map lookups do not allocate; the key is only materialized on insert.
	series, exists := s.series[string(s.labelBuf)]
	if !exists {
		series = &typesv1.Series{
			Labels: lbs.WithLabels(s.by...),
			Points: make([]*typesv1.Point, 0),
		}
		if s.separateSources {
			series.Labels = append(series.Labels, &typesv1.LabelPair{
				Name:  LabelNameSourceSeries,
				Value: strconv.FormatUint(uint64(fp), 16),
			})
		}
		s.series[string(s.labelBuf)] = series
	}

	series.Points = append(series.Points, &typesv1.Point{
		Timestamp:   ts,
		Value:       value,
		Annotations: pAnnotations,
	})

	if profileID != "" {
		eb := s.exemplarBuilders[string(s.labelBuf)]
		if eb == nil {
			eb = newExemplarBuilder()
			s.exemplarBuilders[string(s.labelBuf)] = eb
		}
		exemplarLabels := lbs.WithoutLabels(s.by...)
		eb.Add(fp, exemplarLabels, ts, profileID, int64(value))
	}
}

// Build returns the time series without exemplars.
func (s *Builder) Build() []*typesv1.Series {
	return s.series.normalize()
}

// BuildWithExemplars returns the time series with exemplars attached.
func (s *Builder) BuildWithExemplars() []*typesv1.Series {
	series := s.series.normalize()
	s.attachExemplars()
	return series
}

// ExemplarCount returns the number of raw exemplars added (before deduplication).
func (s *Builder) ExemplarCount() int {
	total := 0
	for _, builder := range s.exemplarBuilders {
		total += builder.Count()
	}
	return total
}

// attachExemplars attaches exemplars from exemplarBuilders to the corresponding points.
// Exemplar builders share their keys with s.series, and normalize returns the
// same series values, so the series are looked up there.
func (s *Builder) attachExemplars() {
	for seriesKey, exemplarBuilder := range s.exemplarBuilders {
		ser, found := s.series[seriesKey]
		if !found {
			continue
		}

		exemplars := exemplarBuilder.Build()
		if len(exemplars) == 0 {
			continue
		}

		// Attach exemplars to points with matching timestamps.
		// Both exemplars and points are sorted by timestamp; attach only once per
		// unique timestamp so same-timestamp points do not duplicate exemplars.
		exIdx := 0
		var prevTs int64
		hasPrevTs := false
		for _, point := range ser.Points {
			if hasPrevTs && point.Timestamp == prevTs {
				continue
			}
			prevTs = point.Timestamp
			hasPrevTs = true

			// Skip exemplars with timestamp < point timestamp
			for exIdx < len(exemplars) && exemplars[exIdx].Timestamp < point.Timestamp {
				exIdx++
			}

			// Collect all exemplars with timestamp == point timestamp
			start := exIdx
			for exIdx < len(exemplars) && exemplars[exIdx].Timestamp == point.Timestamp {
				exIdx++
			}
			if exIdx > start {
				point.Exemplars = exemplars[start:exIdx]
			}
		}
	}
}

type seriesByLabels map[string]*typesv1.Series

func (m seriesByLabels) normalize() []*typesv1.Series {
	result := lo.Values(m)
	slices.SortFunc(result, func(a, b *typesv1.Series) int {
		return phlaremodel.CompareLabelPairs(a.Labels, b.Labels)
	})
	for _, s := range result {
		slices.SortFunc(s.Points, func(a, b *typesv1.Point) int {
			return cmp.Compare(a.Timestamp, b.Timestamp)
		})
	}
	return result
}
