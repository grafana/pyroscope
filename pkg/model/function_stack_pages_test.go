package model

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
)

func deepPartitions(rng *rand.Rand) [][]testStack {
	alphabet := []string{"main", "a", "b", "c", "d", ""}
	partitions := make([][]testStack, 1+rng.Intn(3))
	for p := range partitions {
		for range 1 + rng.Intn(60) {
			names := make([]string, rng.Intn(15))
			for i := range names {
				names[i] = alphabet[rng.Intn(len(alphabet))]
			}
			partitions[p] = append(partitions[p], testStack{names: names, value: 1 + rng.Int63n(100)})
		}
	}
	return partitions
}

func stackPrefixes(partitions [][]testStack) [][]string {
	seen := map[string]bool{}
	paths := [][]string{{"missing"}, {"main", "a", "b", "c", "missing"}}
	for _, stacks := range partitions {
		for _, s := range stacks {
			for i := 0; i <= len(s.names); i++ {
				k := fmt.Sprintf("%q", s.names[:i])
				if !seen[k] {
					seen[k] = true
					paths = append(paths, slices.Clone(s.names[:i]))
				}
			}
		}
	}
	return paths
}

func decodePages(t *testing.T, pages *FunctionStackPages) []*FunctionStackPageIndex {
	t.Helper()
	out := make([]*FunctionStackPageIndex, len(pages.Pages))
	for i, p := range pages.Pages {
		b, err := proto.Marshal(p)
		require.NoError(t, err)
		var decoded queryv1.FunctionStackPage
		require.NoError(t, proto.Unmarshal(b, &decoded))
		out[i], err = NewFunctionStackPageIndex(&decoded, len(pages.Pages))
		require.NoError(t, err)
	}
	return out
}

func pageDirectory(t *testing.T, pages *FunctionStackPages) map[uint64]uint32 {
	t.Helper()
	dir := make(map[uint64]uint32, len(pages.PathHash))
	for i, h := range pages.PathHash {
		_, dup := dir[h]
		require.False(t, dup)
		dir[h] = uint32(i)
	}
	return dir
}

func maxRelativeDepth(p *queryv1.FunctionStackPage) int {
	var remaining []uint32
	deepest := 0
	for _, children := range p.NodeChildren {
		for len(remaining) > 0 && remaining[len(remaining)-1] == 0 {
			remaining = remaining[:len(remaining)-1]
		}
		if len(remaining) > 0 {
			remaining[len(remaining)-1]--
		}
		deepest = max(deepest, len(remaining))
		remaining = append(remaining, children)
	}
	return deepest
}

func TestFunctionStackPagesMatchProjections(t *testing.T) {
	for seed := int64(0); seed < 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		partitions := deepPartitions(rng)
		x := roundTrip(t, stackTreeFromPartitions(partitions))
		for _, maxNodes := range []int{0, 1, 3, 8, 1 << 20} {
			pages := x.Pages(maxNodes)
			if maxNodes == 1<<20 {
				require.Len(t, pages.Pages, 1)
			}
			for _, p := range pages.Pages {
				if len(p.NodeName) > maxNodes+1 {
					require.LessOrEqual(t, maxRelativeDepth(p), FunctionStackPageDepth, "seed %d max %d", seed, maxNodes)
				}
			}
			decoded := decodePages(t, pages)
			dir := pageDirectory(t, pages)
			for _, path := range stackPrefixes(partitions) {
				start, consumed := FunctionStackPageFor(path, dir)
				for depth := 0; depth <= 9; depth++ {
					o := &typesv1.FunctionTreeOptions{
						Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES,
						Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
						MaxDepth:  proto.Int32(int32(depth)),
					}
					loads := 0
					got, err := FunctionStackPagesTree(path, consumed, decoded[start], o, func(ids []uint32) ([]*FunctionStackPageIndex, error) {
						loads += len(ids)
						out := make([]*FunctionStackPageIndex, len(ids))
						for i, id := range ids {
							out[i] = decoded[id]
						}
						return out, nil
					})
					require.NoError(t, err)
					want := x.FunctionTree(path, o)
					require.True(t, want.EqualVT(got), "seed %d max %d depth %d path %q\nwant %v\ngot  %v", seed, maxNodes, depth, path, want, got)
					if len(path)%FunctionStackPageDepth == 0 && depth <= FunctionStackPageDepth {
						require.Zero(t, loads, "seed %d max %d depth %d path %q", seed, maxNodes, depth, path)
					}
				}
			}
		}
	}
}

func TestFunctionStackPagesEmptyTree(t *testing.T) {
	x := roundTrip(t, NewFunctionStackTree())
	pages := x.Pages(8)
	require.Len(t, pages.Pages, 1)
	require.Equal(t, FunctionStackPathHash(nil), pages.PathHash[0])
	decoded := decodePages(t, pages)
	o := &typesv1.FunctionTreeOptions{
		Direction: typesv1.FunctionTreeDirection_FUNCTION_TREE_DIRECTION_CALLEES,
		Selection: typesv1.FunctionTreeSelection_FUNCTION_TREE_SELECTION_ROOT_PATH,
		MaxDepth:  proto.Int32(4),
	}
	got, err := FunctionStackPagesTree(nil, 0, decoded[0], o, nil)
	require.NoError(t, err)
	require.True(t, x.FunctionTree(nil, o).EqualVT(got))
}

func TestFunctionStackPageMalformed(t *testing.T) {
	valid := func() *queryv1.FunctionStackPage {
		return &queryv1.FunctionStackPage{
			Names:        []string{"", "a", "b"},
			NodeName:     []uint32{0, 1, 2},
			NodeChildren: []uint32{2, 0, 0},
			NodeSelf:     []uint64{0, 1, 0},
			NodeTotal:    []uint64{5, 1, 4},
			CutNode:      []uint32{2},
			CutPage:      []uint32{1},
		}
	}
	_, err := NewFunctionStackPageIndex(valid(), 2)
	require.NoError(t, err)
	for name, corrupt := range map[string]func(p *queryv1.FunctionStackPage){
		"no nodes": func(p *queryv1.FunctionStackPage) {
			p.NodeName, p.NodeChildren, p.NodeSelf, p.NodeTotal = nil, nil, nil, nil
		},
		"reserved name":        func(p *queryv1.FunctionStackPage) { p.Names[0] = "x" },
		"name out of range":    func(p *queryv1.FunctionStackPage) { p.NodeName[1] = 3 },
		"root name on a child": func(p *queryv1.FunctionStackPage) { p.NodeName[1] = 0 },
		"too many children":    func(p *queryv1.FunctionStackPage) { p.NodeChildren[0] = 3 },
		"too few children":     func(p *queryv1.FunctionStackPage) { p.NodeChildren[0] = 1 },
		"self above total":     func(p *queryv1.FunctionStackPage) { p.NodeSelf[1] = 2 },
		"cut root":             func(p *queryv1.FunctionStackPage) { p.CutNode[0] = 0 },
		"cut node children":    func(p *queryv1.FunctionStackPage) { p.CutNode[0] = 0; p.NodeChildren[0] = 2 },
		"cut page range":       func(p *queryv1.FunctionStackPage) { p.CutPage[0] = 2 },
		"cut lengths":          func(p *queryv1.FunctionStackPage) { p.CutPage = nil },
	} {
		p := valid()
		corrupt(p)
		_, err := NewFunctionStackPageIndex(p, 2)
		require.ErrorIs(t, err, ErrMalformedFunctionStackTree, name)
	}
}
