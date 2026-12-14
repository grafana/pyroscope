package pprofsplit

import (
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

func TestNormalizeSpanLabels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels []*profilev1.Label
		want   string
	}{
		{"canonical wins", []*profilev1.Label{{Key: 3, Str: 7}, {Key: 2, Str: 6}, {Key: 1, Str: 5}}, "0123456789abcdef"},
		{"empty canonical falls back to datadog", []*profilev1.Label{{Key: 1, Str: 0}, {Key: 2, Str: 6}}, "000000000000002a"},
		{"out-of-bounds canonical falls back to datadog", []*profilev1.Label{{Key: 1, Str: 99}, {Key: 2, Str: 6}}, "000000000000002a"},
		{"datadog wins", []*profilev1.Label{{Key: 3, Str: 7}, {Key: 2, Str: 6}}, "000000000000002a"},
		{"root fallback", []*profilev1.Label{{Key: 3, Str: 7}}, "000000000000002b"},
		{"invalid datadog falls back", []*profilev1.Label{{Key: 2, Str: 8}, {Key: 3, Str: 7}}, "000000000000002b"},
		{"zero datadog falls back to root", []*profilev1.Label{{Key: 2, Str: 9}, {Key: 3, Str: 7}}, "000000000000002b"},
		{"out-of-bounds datadog falls back", []*profilev1.Label{{Key: 2, Str: 99}, {Key: 3, Str: 7}}, "000000000000002b"},
		{"invalid removed", []*profilev1.Label{{Key: 2, Str: 8}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &profilev1.Profile{StringTable: []string{"", "span_id", "span id", "local root span id", "invalid", "0123456789abcdef", "42", "43", "bad", "0"}}
			s := &profilev1.Sample{}
			for _, l := range tc.labels {
				s.Label = append(s.Label, l.CloneVT())
			}
			p.Sample = []*profilev1.Sample{s}
			normalizeSpanLabels(p)
			if tc.want == "" {
				require.Empty(t, s.Label)
				return
			}
			require.Len(t, s.Label, 1)
			require.Equal(t, "span_id", p.StringTable[s.Label[0].Key])
			require.Equal(t, tc.want, p.StringTable[s.Label[0].Str])
			groups := pprof.GroupSamplesWithoutLabels(p, pprof.SpanIDLabelName)
			require.Len(t, groups, 1)
			require.Empty(t, groups[0].Labels)
		})
	}
}

func TestNormalizeSpanLabelsMalformed(t *testing.T) {
	t.Run("nil or empty profile", func(t *testing.T) {
		normalizeSpanLabels(nil)
		normalizeSpanLabels(&profilev1.Profile{})
	})

	t.Run("label at string table index 0 is ignored", func(t *testing.T) {
		p := &profilev1.Profile{
			StringTable: []string{"span id", "42"},
			Sample:      []*profilev1.Sample{{Label: []*profilev1.Label{{Key: 0, Str: 1}}}},
		}
		normalizeSpanLabels(p)
		require.Equal(t, []*profilev1.Label{{Key: 0, Str: 1}}, p.Sample[0].Label)
	})

	t.Run("span_id at string table index 0 does not match unset key or get reused", func(t *testing.T) {
		p := &profilev1.Profile{
			StringTable: []string{"span_id", "span id", "42"},
			Sample:      []*profilev1.Sample{{Label: []*profilev1.Label{{Key: 0, Str: 2}, {Key: 1, Str: 2}}}},
		}
		normalizeSpanLabels(p)
		require.Len(t, p.Sample[0].Label, 2)
		spanLabel := p.Sample[0].Label[1]
		require.Greater(t, spanLabel.Key, int64(0))
		require.Equal(t, "span_id", p.StringTable[spanLabel.Key])
		require.Equal(t, "000000000000002a", p.StringTable[spanLabel.Str])
	})
}

func TestDatadogSpanConversion(t *testing.T) {
	for _, tc := range []struct {
		decimal, want string
	}{
		{"6395458461480555999", "58c13b960c5095df"},
		{"1000364180776637951", "0de201ec193755ff"},
		{"1000008496231691557", "0de0be6dd6433525"},
		{"1000016744952089019", "0de0c5ee644fc9bb"},
		{"1000131174141530172", "0de12e010380103c"},
		{"1000030624636200942", "0de0d28e01f3e7ee"},
		{"0", ""},
		{"1", "0000000000000001"},
		{"18446744073709551615", "ffffffffffffffff"},
		{"18446744073709551616", ""},
		{"-1", ""},
		{"", ""},
	} {
		for _, name := range []string{"span id", "local root span id"} {
			t.Run(name+"/"+tc.decimal, func(t *testing.T) {
				seriesLabels := []*typesv1.LabelPair{{Name: "service_name", Value: "app"}}
				p := &profilev1.Profile{
					StringTable: []string{"", name, tc.decimal},
					Sample: []*profilev1.Sample{{
						Value: []int64{1},
						Label: []*profilev1.Label{{Key: 1, Str: 2}},
					}},
				}
				v := new(mockVisitor)
				require.NoError(t, VisitSampleSeries(p, seriesLabels, nil, v))
				require.Equal(t, phlaremodel.Labels(seriesLabels), v.profile)
				require.Empty(t, v.series)
				if tc.want == "" {
					require.Empty(t, p.Sample[0].Label)
					require.Empty(t, pprof.ProfileSpans(p))
					return
				}
				require.Len(t, p.Sample[0].Label, 1)
				l := p.Sample[0].Label[0]
				require.Equal(t, "span_id", p.StringTable[l.Key])
				require.Equal(t, tc.want, p.StringTable[l.Str])
				decoded, err := hex.DecodeString(tc.want)
				require.NoError(t, err)
				spans := pprof.ProfileSpans(p)
				require.Equal(t, []uint64{binary.LittleEndian.Uint64(decoded)}, spans)
				var roundTrip [8]byte
				binary.LittleEndian.PutUint64(roundTrip[:], spans[0])
				require.Equal(t, tc.want, hex.EncodeToString(roundTrip[:]))
			})
		}
	}
}

func TestDatadogSpanVisitSampleSeriesBy(t *testing.T) {
	p := &profilev1.Profile{
		StringTable: []string{"", "service_name", "svc-a", "env", "prod", "span id", "42", "0"},
		Mapping:     []*profilev1.Mapping{{Id: 1}},
		Function:    []*profilev1.Function{{Id: 1}},
		Location:    []*profilev1.Location{{Id: 1, MappingId: 1, Line: []*profilev1.Line{{FunctionId: 1}}}},
		Sample: []*profilev1.Sample{
			{
				LocationId: []uint64{1},
				Value:      []int64{10},
				Label: []*profilev1.Label{
					{Key: 1, Str: 2},
					{Key: 3, Str: 4},
					{Key: 5, Str: 6},
				},
			},
			{
				LocationId: []uint64{1},
				Value:      []int64{20},
				Label: []*profilev1.Label{
					{Key: 1, Str: 2},
					{Key: 5, Str: 7}, // span id "0" is dropped, not promoted or kept
				},
			},
		},
	}

	// Simulate V2 distributor split by service_name followed by segment-writer split.
	distVisitor := new(mockVisitor)
	require.NoError(t, VisitSampleSeriesBy(p, nil, nil, distVisitor, "service_name"))
	require.Len(t, distVisitor.series, 1)
	require.Equal(t, []*typesv1.LabelPair{{Name: "service_name", Value: "svc-a"}}, distVisitor.series[0].labels)

	exported := &profilev1.Profile{}
	pprof.NewSampleExporter(p).ExportSamples(exported, distVisitor.series[0].samples)

	swVisitor := new(mockVisitor)
	require.NoError(t, VisitSampleSeries(exported, distVisitor.series[0].labels, nil, swVisitor))
	require.Len(t, swVisitor.series, 2)

	require.Equal(t, []*typesv1.LabelPair{{Name: "service_name", Value: "svc-a"}}, swVisitor.series[0].labels)
	require.Len(t, swVisitor.series[0].samples, 1)
	require.Empty(t, swVisitor.series[0].samples[0].Label)

	require.Equal(t, []*typesv1.LabelPair{
		{Name: "env", Value: "prod"},
		{Name: "service_name", Value: "svc-a"},
	}, swVisitor.series[1].labels)
	require.Len(t, swVisitor.series[1].samples, 1)
	require.Len(t, swVisitor.series[1].samples[0].Label, 1)
	spanLbl := swVisitor.series[1].samples[0].Label[0]
	require.Equal(t, "span_id", exported.StringTable[spanLbl.Key])
	require.Equal(t, "000000000000002a", exported.StringTable[spanLbl.Str])
}

func TestNormalizeSpanLabelsRepeatedIDs(t *testing.T) {
	p := &profilev1.Profile{
		StringTable: []string{"", "span id", "42", "local root span id", "span_id", "000000000000002a"},
		Sample: []*profilev1.Sample{
			{Label: []*profilev1.Label{{Key: 1, Str: 2}}},
			{Label: []*profilev1.Label{{Key: 3, Str: 2}}},
			{Label: []*profilev1.Label{{Key: 4, Str: 5}}},
		},
	}
	normalizeSpanLabels(p)
	require.Len(t, p.StringTable, 6, "reuse existing canonical values")
	for _, s := range p.Sample {
		require.Equal(t, []*profilev1.Label{{Key: 4, Str: 5}}, s.Label)
	}
	p.StringTable = p.StringTable[:4]
	p.Sample = p.Sample[:2]
	for _, s := range p.Sample {
		s.Label = []*profilev1.Label{{Key: 1, Str: 2}}
	}
	normalizeSpanLabels(p)
	require.Len(t, p.StringTable, 6, "intern newly converted values across samples")
	require.Equal(t, p.Sample[0].Label, p.Sample[1].Label)
}
