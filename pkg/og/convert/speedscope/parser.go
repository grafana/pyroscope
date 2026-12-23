package speedscope

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/grafana/pyroscope/v2/pkg/og/ingestion"
	"github.com/grafana/pyroscope/v2/pkg/og/storage"
	"github.com/grafana/pyroscope/v2/pkg/og/storage/metadata"
	"github.com/grafana/pyroscope/v2/pkg/og/storage/tree"
	"golang.org/x/exp/maps"
)

// RawProfile implements ingestion.RawProfile for Speedscope format
type RawProfile struct {
	RawData []byte
}

// Parse parses a profile
func (p *RawProfile) Parse(ctx context.Context, putter storage.Putter, _ storage.MetricsExporter, md ingestion.Metadata, _ ingestion.Limits) error {
	profiles, err := parseAll(p.RawData, md)
	if err != nil {
		return err
	}

	for _, putInput := range profiles {
		err = putter.Put(ctx, putInput)
		if err != nil {
			return err
		}
	}
	return nil
}

func parseAll(rawData []byte, md ingestion.Metadata) ([]*storage.PutInput, error) {
	file := speedscopeFile{}
	err := json.Unmarshal(rawData, &file)
	if err != nil {
		return nil, err
	}
	if file.Schema != schema {
		return nil, fmt.Errorf("Unknown schema: %s", file.Schema)
	}

	results := make([]*storage.PutInput, 0, len(file.Profiles))
	// Not a pointer, we _want_ to copy on call
	input := storage.PutInput{
		OriginalStartTimeNanos: md.OriginalStartTimeNanos,
		StartTime:              md.StartTime,
		EndTime:                md.EndTime,
		SpyName:                md.SpyName,
		SampleRate:             md.SampleRate,
		LabelSet:               md.LabelSet,
	}

	file.Profiles = mergeProfiles(file.Profiles)

	for _, prof := range file.Profiles {
		putInput, err := parseOne(&prof, input, file.Shared.Frames, len(file.Profiles) > 1)
		if err != nil {
			return nil, err
		}
		results = append(results, putInput)
	}
	return results, nil
}

// mergeProfiles combines profiles with the same mergeKey.
// This prevents situations downstream where two different
// profiles are deduped during congestion for having the
// same label set and timestamp.
func mergeProfiles(profiles []profile) []profile {
	type mergeKey struct {
		name       string
		t          string
		unit       unit
		startValue float64
	}

	merged := make(map[mergeKey]profile)
	for _, prof := range profiles {
		k := mergeKey{
			name:       prof.Name,
			t:          prof.Type,
			unit:       prof.Unit,
			startValue: prof.StartValue,
		}

		if mergedProf, ok := merged[k]; ok {
			mergedProf.Samples = append(mergedProf.Samples, prof.Samples...)
			mergedProf.Events = append(mergedProf.Events, prof.Events...)
			mergedProf.Weights = append(mergedProf.Weights, prof.Weights...)
			merged[k] = mergedProf
		} else {
			merged[k] = prof
		}
	}

	m := maps.Values(merged)
	slices.SortFunc(m, func(a, b profile) int {
		return cmp.Compare(a.StartValue, b.StartValue)
	})
	return m
}

func parseOne(prof *profile, putInput storage.PutInput, frames []frame, multi bool) (*storage.PutInput, error) {
	// Fixup some metadata
	putInput.Units = prof.Unit.chooseMetadataUnit()
	putInput.AggregationType = metadata.SumAggregationType
	if multi {
		putInput.LabelSet = prof.Unit.chooseKey(putInput.LabelSet)
	}

	// This label is important to prevent all speedscope profiles
	// from the same ingestion upload being deduped during compaction.
	// Currently, all profiles are associated with the same timestamp
	// from `putInput`. Since profiles are deduped over label set + timestamp,
	// this label prevents unintended downstream deduping. See also mergeProfiles
	// which addresses the case where the profile names (and other relevant fields)
	// are the same for multiple profiles.
	putInput.LabelSet.Add("profile_name", prof.Name)

	// TODO(petethepig): We need a way to tell if it's a default or a value set by user
	//   See https://github.com/pyroscope-io/pyroscope/issues/1598
	if putInput.SampleRate == 100 {
		rate, err := prof.Unit.defaultSampleRate()
		if err != nil {
			return nil, fmt.Errorf("invalid profile unit: %w", err)
		}
		putInput.SampleRate = rate
	}

	var err error
	tr := tree.New()
	switch prof.Type {
	case profileEvented:
		err = parseEvented(tr, prof, frames)
	case profileSampled:
		err = parseSampled(tr, prof, frames)
	default:
		return nil, fmt.Errorf("Profile type %s not supported", prof.Type)
	}
	if err != nil {
		return nil, err
	}

	putInput.Val = tr
	return &putInput, nil
}

func parseEvented(tr *tree.Tree, prof *profile, frames []frame) error {
	last := prof.StartValue
	indexStack := []int{}
	nameStack := []string{}
	precisionMultiplier, err := prof.Unit.precisionMultiplier()
	if err != nil {
		return fmt.Errorf("invalid profile unit: %w", err)
	}

	for _, ev := range prof.Events {
		if ev.At < last {
			return fmt.Errorf("Events out of order, %f < %f", ev.At, last)
		}
		fid := int(ev.Frame)
		if fid < 0 || fid >= len(frames) {
			return fmt.Errorf("Invalid frame %d", fid)
		}

		if ev.Type == eventClose {
			if len(indexStack) == 0 {
				return fmt.Errorf("No stack to close at %f", ev.At)
			}
			lastIdx := len(indexStack) - 1
			if indexStack[lastIdx] != fid {
				return fmt.Errorf("Closing non-open frame %d", fid)
			}

			// Close this frame
			tr.InsertStackString(nameStack, uint64(ev.At-last)*precisionMultiplier)
			indexStack = indexStack[:lastIdx]
			nameStack = nameStack[:lastIdx]
		} else if ev.Type == eventOpen {
			// Add any time up til now
			if len(nameStack) > 0 {
				tr.InsertStackString(nameStack, uint64(ev.At-last))
			}

			// Open the frame
			indexStack = append(indexStack, fid)
			nameStack = append(nameStack, frames[fid].Name)
		} else {
			return fmt.Errorf("Unknown event type %s", ev.Type)
		}

		last = ev.At
	}

	return nil
}

func parseSampled(tr *tree.Tree, prof *profile, frames []frame) error {
	if len(prof.Samples) != len(prof.Weights) {
		return fmt.Errorf("Unequal lengths of samples and weights: %d != %d", len(prof.Samples), len(prof.Weights))
	}

	precisionMultiplier, err := prof.Unit.precisionMultiplier()
	if err != nil {
		return fmt.Errorf("invalid profile unit: %w", err)
	}
	stack := []string{}
	for i, samp := range prof.Samples {
		weight := prof.Weights[i]
		if weight < 0 {
			return fmt.Errorf("Negative weight %f", weight)
		}

		for _, frameID := range samp {
			fid := int(frameID)
			if fid < 0 || fid >= len(frames) {
				return fmt.Errorf("Invalid frame %d", fid)
			}
			stack = append(stack, frames[fid].Name)
		}
		tr.InsertStackString(stack, uint64(weight)*precisionMultiplier)

		stack = stack[:0] // clear, but retain memory
	}
	return nil
}

// Bytes returns the raw bytes of the profile
func (p *RawProfile) Bytes() ([]byte, error) {
	return p.RawData, nil
}

// ContentType returns the HTTP ContentType of the profile
func (*RawProfile) ContentType() string {
	return "application/json"
}
