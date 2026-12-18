package symdb

import (
	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
)

type pprofGoPGO struct {
	pgoStackAccumulator
	profile googlev1.Profile
	symbols *Symbols
	pgo     *typesv1.GoPGO
	lut     []uint32
}

func (r *pprofGoPGO) init(symbols *Symbols, samples schemav1.Samples) {
	r.symbols = symbols
	r.pgoStackAccumulator.init(samples, r.pgo)
}

func (r *pprofGoPGO) buildPprof() *googlev1.Profile {
	createSampleTypeStub(&r.profile)
	r.appendSamples()
	if r.symbols != nil {
		copyLocations(&r.profile, r.symbols, r.lut)
		copyFunctions(&r.profile, r.symbols, r.lut)
		copyMappings(&r.profile, r.symbols, r.lut)
		copyStrings(&r.profile, r.symbols, r.lut)
	}
	if r.pgo.AggregateCallees {
		// Actual aggregation occurs at pprof.Merge call after
		// the profile is built. All unreferenced objects are
		// to be removed from the profile, and samples with
		// matching stack traces are to be merged.
		r.clearCalleeLineNumber()
	}
	return &r.profile
}

func (r *pprofGoPGO) appendSamples() {
	r.profile.Sample = make([]*googlev1.Sample, len(r.stacks))
	var i int
	for _, stack := range r.stacks {
		sample := &googlev1.Sample{
			LocationId: make([]uint64, len(stack.locations)),
			Value:      []int64{stack.value},
		}
		for j, id := range stack.locations {
			sample.LocationId[j] = uint64(id)
		}
		r.profile.Sample[i] = sample
		i++
	}
}

func (r *pprofGoPGO) clearCalleeLineNumber() {
	variants := make(map[uint64]uint64)
	for _, s := range r.profile.Sample {
		id := s.LocationId[0]
		if variant, ok := variants[id]; ok {
			s.LocationId[0] = variant
			continue
		}
		loc := r.profile.Location[id-1]
		if len(loc.Line) > 0 {
			variant := &googlev1.Location{
				Id:        uint64(len(r.profile.Location) + 1),
				MappingId: loc.MappingId,
				Address:   loc.Address,
				Line: pgoCalleeLines(loc.Line, func(line **googlev1.Line) {
					clone := (*line).CloneVT()
					clone.Line = 0
					*line = clone
				}),
				IsFolded: loc.IsFolded,
			}
			r.profile.Location = append(r.profile.Location, variant)
			variants[id] = variant.Id
			s.LocationId[0] = variant.Id
		}
	}
}
