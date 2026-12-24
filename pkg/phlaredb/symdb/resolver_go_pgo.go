package symdb

import (
	"slices"
	"unsafe"

	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
)

// pgoStackAccumulator combines identical trimmed stacks before output-specific
// construction. Location slices are owned and immutable: their backing storage
// is also used by the map keys.
type pgoStackAccumulator struct {
	stacks  map[string]*pgoStack
	samples schemav1.Samples
	pgo     *typesv1.GoPGO
	cur     int
}

type pgoStack struct {
	locations []int32
	value     int64
}

func (a *pgoStackAccumulator) init(samples schemav1.Samples, pgo *typesv1.GoPGO) {
	a.samples = samples
	a.pgo = pgo
	a.cur = 0
	a.stacks = make(map[string]*pgoStack, samples.Len()/50)
}

func (a *pgoStackAccumulator) InsertStacktrace(_ uint32, locations []int32) {
	value := int64(a.samples.Values[a.cur])
	a.cur++
	locations = trimPGOStack(locations, a.pgo)
	if len(locations) == 0 {
		return
	}
	// Use the resolver's reusable buffer only for lookup; retain an owned copy
	// on a miss. Never mutate locations stored in the accumulator.
	key := int32sliceString(locations)
	stack, ok := a.stacks[key]
	if !ok {
		owned := slices.Clone(locations)
		stack = &pgoStack{locations: owned}
		a.stacks[int32sliceString(owned)] = stack
	}
	stack.value += value
}

func int32sliceString(locations []int32) string {
	return unsafe.String((*byte)(unsafe.Pointer(unsafe.SliceData(locations))), len(locations)*4)
}

// trimPGOStack keeps leaf locations, not individual inline frames.
func trimPGOStack[T any](locations []T, pgo *typesv1.GoPGO) []T {
	if n := int(pgo.GetKeepLocations()); n > 0 && len(locations) > n {
		return locations[:n]
	}
	return locations
}

// pgoCalleeLines creates an independent leaf variant, preserving caller lines.
// The setter accommodates both protobuf and in-memory symbol representations.
func pgoCalleeLines[T any](lines []T, clearFirst func(*T)) []T {
	lines = slices.Clone(lines)
	if len(lines) > 0 {
		clearFirst(&lines[0])
	}
	return lines
}
