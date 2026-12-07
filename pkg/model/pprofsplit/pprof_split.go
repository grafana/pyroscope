package pprofsplit

import (
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"unsafe"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/model/relabel"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

type SampleSeriesVisitor interface {
	// VisitProfile is called when no sample labels are present in
	// the profile, or if all the sample labels are identical.
	// Provided labels are the series labels processed with relabeling rules.
	VisitProfile(phlaremodel.Labels)
	VisitSampleSeries(phlaremodel.Labels, []*profilev1.Sample)
	// ValidateLabels is called to validate the labels before
	// they are passed to the visitor. Returns the potentially modified
	// labels slice (e.g., after sanitization) and any validation error.
	ValidateLabels(phlaremodel.Labels) (phlaremodel.Labels, error)
	Discarded(profiles, bytes int)
}

func VisitSampleSeries(
	profile *profilev1.Profile,
	labels []*typesv1.LabelPair,
	rules []*relabel.Config,
	visitor SampleSeriesVisitor,
) error {
	var profilesDiscarded, bytesDiscarded int
	defer func() {
		visitor.Discarded(profilesDiscarded, bytesDiscarded)
	}()

	pprof.RenameLabel(profile, pprof.ProfileIDLabelName, pprof.SpanIDLabelName)
	normalizeSpanLabels(profile)
	normalizeTraceLabels(profile)
	groups := pprof.GroupSamplesWithoutLabels(profile, pprof.TraceIDLabelName, pprof.SpanIDLabelName)
	builder := phlaremodel.NewLabelsBuilder(nil)

	if len(groups) == 0 || (len(groups) == 1 && len(groups[0].Labels) == 0) {
		// No sample labels in the profile.
		// Relabel the series labels.
		builder.Reset(labels)
		if len(rules) > 0 {
			keep := relabel.ProcessBuilder(builder, rules...)
			if !keep {
				// We drop the profile.
				profilesDiscarded++
				bytesDiscarded += profile.SizeVT()
				return nil
			}
		}
		if len(profile.Sample) > 0 {
			labels = builder.Labels()
			var err error
			labels, err = visitor.ValidateLabels(labels)
			if err != nil {
				return err
			}
			visitor.VisitProfile(labels)
		}
		return nil
	}

	// iterate through groups relabel them and find relevant overlapping label sets.
	groupsKept := newGroupsWithFingerprints()
	for _, group := range groups {
		builder.Reset(labels)
		addSampleLabelsToLabelsBuilder(builder, profile, group.Labels)
		if len(rules) > 0 {
			keep := relabel.ProcessBuilder(builder, rules...)
			if !keep {
				bytesDiscarded += sampleSize(group.Samples)
				continue
			}
		}
		// add the group to the list.
		groupsKept.add(profile.StringTable, builder.Labels(), group)
	}

	if len(groupsKept.m) == 0 {
		// no groups kept, count the whole profile as dropped
		profilesDiscarded++
		return nil
	}

	for _, idx := range groupsKept.order {
		for _, group := range groupsKept.m[idx] {
			if len(group.sampleGroup.Samples) > 0 {
				var err error
				group.labels, err = visitor.ValidateLabels(group.labels)
				if err != nil {
					return err
				}
				visitor.VisitSampleSeries(group.labels, group.sampleGroup.Samples)
			}
		}
	}

	return nil
}

// normalizeSpanLabels keeps span IDs at the sample level. Datadog labels use
// decimal uint64 values, whereas span_id uses a zero-padded 16-digit hex string.
func normalizeSpanLabels(p *profilev1.Profile) {
	if p == nil || len(p.Sample) == 0 {
		return
	}
	spanKey := pprof.LabelID(p, pprof.SpanIDLabelName)
	ddKey := pprof.LabelID(p, "span id")
	rootKey := pprof.LabelID(p, "local root span id")
	if ddKey <= 0 && rootKey <= 0 {
		return
	}
	values := make(map[string]int64, len(p.StringTable))
	for i, value := range p.StringTable {
		if i > 0 {
			values[value] = int64(i)
		}
	}
	var raw [8]byte
	var hexBuf [16]byte
	for _, s := range p.Sample {
		if s == nil {
			continue
		}
		var canonical, dd, root *profilev1.Label
		labels := s.Label[:0]
		for _, l := range s.Label {
			if l == nil {
				continue
			}
			switch {
			case ddKey > 0 && l.Key == ddKey:
				dd = l
			case rootKey > 0 && l.Key == rootKey:
				root = l
			case spanKey > 0 && l.Key == spanKey:
				if l.Str > 0 && int(l.Str) < len(p.StringTable) && p.StringTable[l.Str] != "" {
					canonical = l
					labels = append(labels, l)
				}
			default:
				labels = append(labels, l)
			}
		}
		// GroupSamplesWithoutLabels restores hidden labels from slice capacity;
		// do not leave removed Datadog labels there to be resurrected.
		clear(s.Label[len(labels):])
		s.Label = labels
		if canonical != nil {
			continue
		}
		for _, l := range []*profilev1.Label{dd, root} {
			if l == nil || l.Str <= 0 || int(l.Str) >= len(p.StringTable) {
				continue
			}
			id, err := strconv.ParseUint(p.StringTable[l.Str], 10, 64)
			if err != nil || id == 0 {
				continue
			}
			if spanKey <= 0 {
				spanKey = int64(len(p.StringTable))
				p.StringTable = append(p.StringTable, pprof.SpanIDLabelName)
			}
			binary.BigEndian.PutUint64(raw[:], id)
			hex.Encode(hexBuf[:], raw[:])
			value, ok := values[string(hexBuf[:])]
			if !ok {
				hexID := string(hexBuf[:])
				value = int64(len(p.StringTable))
				p.StringTable = append(p.StringTable, hexID)
				values[hexID] = value
			}
			s.Label = append(s.Label, &profilev1.Label{Key: spanKey, Str: value})
			break
		}
	}
}

// normalizeTraceLabels renames Datadog's already hex-encoded trace ID.
func normalizeTraceLabels(p *profilev1.Profile) {
	ddKey := pprof.LabelID(p, "trace id")
	if ddKey <= 0 {
		return
	}
	traceKey := pprof.LabelID(p, pprof.TraceIDLabelName)
	if traceKey <= 0 {
		traceKey = int64(len(p.StringTable))
		p.StringTable = append(p.StringTable, pprof.TraceIDLabelName)
	}
	for _, s := range p.Sample {
		if s == nil {
			continue
		}
		hasTrace := slices.ContainsFunc(s.Label, func(l *profilev1.Label) bool {
			return l != nil && l.Key == traceKey
		})
		s.Label = slices.DeleteFunc(s.Label, func(l *profilev1.Label) bool {
			if l == nil || l.Key != ddKey {
				return false
			}
			if hasTrace {
				return true
			}
			l.Key = traceKey
			hasTrace = true
			return false
		})
	}
}

// addSampleLabelsToLabelsBuilder: adds sample label that don't exists yet on the profile builder. So the existing labels take precedence.
func addSampleLabelsToLabelsBuilder(b *phlaremodel.LabelsBuilder, p *profilev1.Profile, pl []*profilev1.Label) {
	var name string
	for _, l := range pl {
		name = p.StringTable[l.Key]
		if l.Str <= 0 {
			// skip if label value is not a string
			continue
		}
		if b.Get(name) != "" {
			// do nothing if label name already exists
			continue
		}
		b.Set(name, p.StringTable[l.Str])
	}
}

type sampleKey struct {
	stacktrace string
	// String table indices, kept so samples are not merged across traces/spans.
	traceIDIdx int64
	spanIDIdx  int64
}

func sampleKeyFromSample(stringTable []string, s *profilev1.Sample) sampleKey {
	var k sampleKey
	for _, l := range s.Label {
		switch stringTable[int(l.Key)] {
		case pprof.TraceIDLabelName:
			k.traceIDIdx = l.Str
		case pprof.SpanIDLabelName:
			k.spanIDIdx = l.Str
		}
	}
	if len(s.LocationId) > 0 {
		k.stacktrace = unsafe.String(
			(*byte)(unsafe.Pointer(&s.LocationId[0])),
			len(s.LocationId)*8,
		)
	}
	return k
}

type lazyGroup struct {
	sampleGroup pprof.SampleGroup
	// The map is only initialized when the group is being modified. Key is the
	// string representation (unsafe) of the sample stack trace and its potential
	// span ID.
	sampleMap map[sampleKey]*profilev1.Sample
	labels    phlaremodel.Labels
}

func (g *lazyGroup) addSampleGroup(stringTable []string, sg pprof.SampleGroup) {
	if len(g.sampleGroup.Samples) == 0 {
		g.sampleGroup.Labels = sg.Labels
		g.sampleGroup.Samples = append(g.sampleGroup.Samples, sg.Samples...)
		return
	}

	// If the group is already initialized, we need to merge the samples.
	if g.sampleMap == nil {
		g.sampleMap = make(map[sampleKey]*profilev1.Sample)
		for _, s := range g.sampleGroup.Samples {
			g.sampleMap[sampleKeyFromSample(stringTable, s)] = s
		}
	}

	for _, s := range sg.Samples {
		k := sampleKeyFromSample(stringTable, s)
		if _, ok := g.sampleMap[k]; !ok {
			g.sampleGroup.Samples = append(g.sampleGroup.Samples, s)
			g.sampleMap[k] = s
		} else {
			// merge the samples
			for idx := range s.Value {
				g.sampleMap[k].Value[idx] += s.Value[idx]
			}
		}
	}
}

type groupsWithFingerprints struct {
	m     map[uint64][]*lazyGroup
	order []uint64
}

func newGroupsWithFingerprints() *groupsWithFingerprints {
	return &groupsWithFingerprints{
		m: make(map[uint64][]*lazyGroup),
	}
}

func (g *groupsWithFingerprints) add(stringTable []string, lbls phlaremodel.Labels, group pprof.SampleGroup) {
	fp := lbls.Hash()
	idxs, ok := g.m[fp]
	if ok {
		// fingerprint matches, check if the labels are the same
		for _, idx := range idxs {
			if phlaremodel.CompareLabelPairs(idx.labels, lbls) == 0 {
				// append samples to the group
				idx.addSampleGroup(stringTable, group)
				return
			}
		}
	} else {
		g.order = append(g.order, fp)
	}

	// add the labels to the list
	g.m[fp] = append(g.m[fp], &lazyGroup{
		sampleGroup: pprof.SampleGroup{
			Labels: group.Labels,
			// defensive copy, we don't want to modify the original slice
			Samples: append([]*profilev1.Sample(nil), group.Samples...),
		},
		labels: lbls,
	})
}

// sampleSize returns the size of a samples in bytes.
func sampleSize(samples []*profilev1.Sample) int {
	var size int
	for _, s := range samples {
		size += s.SizeVT()
	}
	return size
}
