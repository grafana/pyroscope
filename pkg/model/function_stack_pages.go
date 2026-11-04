package model

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"

	"github.com/cespare/xxhash/v2"

	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
)

const FunctionStackPageDepth = 4

type FunctionStackPages struct {
	Pages    []*queryv1.FunctionStackPage
	PathHash []uint64
}

func (x *FunctionStackIndex) Pages(maxNodes int) *FunctionStackPages {
	n := uint32(len(x.name))
	grid := make([]int32, n)
	var node []uint32
	var parent, window []int32
	ancestors := make([]uint32, 0, 64)
	for i := uint32(0); i < n; i++ {
		for len(ancestors) > 0 && i >= x.end[ancestors[len(ancestors)-1]] {
			ancestors = ancestors[:len(ancestors)-1]
		}
		d := len(ancestors)
		if d > 0 {
			window[grid[ancestors[(d-1)/FunctionStackPageDepth*FunctionStackPageDepth]]]++
		}
		grid[i] = -1
		if d%FunctionStackPageDepth == 0 && i+1 < x.end[i] {
			p := int32(-1)
			if d > 0 {
				p = grid[ancestors[d-FunctionStackPageDepth]]
			}
			grid[i] = int32(len(node))
			node = append(node, i)
			parent = append(parent, p)
			window = append(window, 0)
		}
		ancestors = append(ancestors, i)
	}

	g := len(node)
	first := make([]int32, g)
	next := make([]int32, g)
	for k := range first {
		first[k], next[k] = -1, -1
	}
	for k := g - 1; k > 0; k-- {
		next[k], first[parent[k]] = first[parent[k]], int32(k)
	}
	residual := make([]int, g)
	cut := make([]bool, g)
	var kids []int32
	for k := g - 1; k >= 0; k-- {
		sum := int(window[k])
		kids = kids[:0]
		for c := first[k]; c >= 0; c = next[c] {
			sum += residual[c]
			kids = append(kids, c)
		}
		if sum > maxNodes {
			slices.SortFunc(kids, func(a, b int32) int {
				return cmp.Or(cmp.Compare(residual[b], residual[a]), cmp.Compare(a, b))
			})
			for _, c := range kids {
				if sum <= maxNodes {
					break
				}
				cut[c] = true
				sum -= residual[c]
			}
		}
		residual[k] = sum
	}

	pageOf := make([]uint32, g)
	roots := []uint32{0}
	for k := 1; k < g; k++ {
		if cut[k] {
			pageOf[k] = uint32(len(roots))
			roots = append(roots, node[k])
		}
	}
	paths := make([][]uint32, len(roots))
	out := &FunctionStackPages{
		Pages:    make([]*queryv1.FunctionStackPage, len(roots)),
		PathHash: make([]uint64, len(roots)),
	}
	type frame struct {
		node  uint32
		depth int
	}
	var stack []frame
	var pathNames []string
	for p, r := range roots {
		path := paths[p]
		pathNames = pathNames[:0]
		for _, id := range path {
			pathNames = append(pathNames, x.names[id])
		}
		out.PathHash[p] = FunctionStackPathHash(pathNames)
		base := len(path)
		page := &queryv1.FunctionStackPage{Names: []string{""}}
		local := map[uint32]uint32{0: 0}
		stack = append(stack[:0], frame{node: r})
		for len(stack) > 0 {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			i := f.node
			if f.depth > 0 {
				path = append(path[:base+f.depth-1], x.name[i])
			}
			id, ok := local[x.name[i]]
			if !ok {
				id = uint32(len(page.Names))
				local[x.name[i]] = id
				page.Names = append(page.Names, x.names[x.name[i]])
			}
			var children uint32
			if f.depth%FunctionStackPageDepth != 0 || f.depth == 0 || grid[i] < 0 || !cut[grid[i]] {
				mark := len(stack)
				for c := i + 1; c < x.end[i]; c = x.end[c] {
					stack = append(stack, frame{node: c, depth: f.depth + 1})
					children++
				}
				slices.Reverse(stack[mark:])
			} else {
				child := pageOf[grid[i]]
				page.CutNode = append(page.CutNode, uint32(len(page.NodeName)))
				page.CutPage = append(page.CutPage, child)
				paths[child] = slices.Clone(path[:base+f.depth])
			}
			page.NodeName = append(page.NodeName, id)
			page.NodeChildren = append(page.NodeChildren, children)
			page.NodeSelf = append(page.NodeSelf, uint64(x.self[i]))
			page.NodeTotal = append(page.NodeTotal, uint64(x.total[i]))
		}
		out.Pages[p] = page
		paths[p] = nil
	}
	return out
}

func FunctionStackPathHash(path []string) uint64 {
	h := xxhash.New()
	for _, name := range path {
		writeFunctionStackPathName(h, name)
	}
	return h.Sum64()
}

func writeFunctionStackPathName(h *xxhash.Digest, name string) {
	var size [binary.MaxVarintLen64]byte
	_, _ = h.Write(size[:binary.PutUvarint(size[:], uint64(len(name)))])
	_, _ = h.WriteString(name)
}

func FunctionStackPageFor(callSite []string, pages map[uint64]uint32) (uint32, int) {
	h := xxhash.New()
	page, consumed := uint32(0), 0
	for i, name := range callSite {
		writeFunctionStackPathName(h, name)
		if (i+1)%FunctionStackPageDepth != 0 {
			continue
		}
		if p, ok := pages[h.Sum64()]; ok {
			page, consumed = p, i+1
		}
	}
	return page, consumed
}

type FunctionStackPageIndex struct {
	names []string
	name  []uint32
	self  []int64
	total []int64
	end   []uint32
	cut   map[uint32]uint32
}

func NewFunctionStackPageIndex(src *queryv1.FunctionStackPage, pages int) (*FunctionStackPageIndex, error) {
	n := len(src.NodeName)
	if n == 0 || len(src.NodeChildren) != n || len(src.NodeSelf) != n || len(src.NodeTotal) != n ||
		len(src.Names) == 0 || src.Names[0] != "" || len(src.CutNode) != len(src.CutPage) {
		return nil, ErrMalformedFunctionStackTree
	}
	x := &FunctionStackPageIndex{
		names: src.Names,
		name:  src.NodeName,
		self:  make([]int64, n),
		total: make([]int64, n),
		end:   make([]uint32, n),
		cut:   make(map[uint32]uint32, len(src.CutNode)),
	}
	for i, node := range src.CutNode {
		if node == 0 || int(node) >= n || src.NodeChildren[node] != 0 || int(src.CutPage[i]) >= pages {
			return nil, ErrMalformedFunctionStackTree
		}
		x.cut[node] = src.CutPage[i]
	}
	type frame struct{ node, remaining uint32 }
	stack := make([]frame, 0, 64)
	for i := 0; i < n; i++ {
		if src.NodeSelf[i] > math.MaxInt64 || src.NodeTotal[i] > math.MaxInt64 || src.NodeSelf[i] > src.NodeTotal[i] {
			return nil, ErrMalformedFunctionStackTree
		}
		x.self[i] = int64(src.NodeSelf[i])
		x.total[i] = int64(src.NodeTotal[i])
		if int(src.NodeName[i]) >= len(src.Names) {
			return nil, ErrMalformedFunctionStackTree
		}
		if i > 0 {
			if len(stack) == 0 || src.NodeName[i] == 0 {
				return nil, ErrMalformedFunctionStackTree
			}
			stack[len(stack)-1].remaining--
		}
		stack = append(stack, frame{node: uint32(i), remaining: src.NodeChildren[i]})
		for len(stack) > 0 && stack[len(stack)-1].remaining == 0 {
			x.end[stack[len(stack)-1].node] = uint32(i + 1)
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) != 0 || x.end[0] != uint32(n) {
		return nil, ErrMalformedFunctionStackTree
	}
	return x, nil
}

func (x *FunctionStackPageIndex) child(node uint32, name string) (uint32, bool) {
	for c := node + 1; c < x.end[node]; c = x.end[c] {
		if x.names[x.name[c]] == name {
			return c, true
		}
	}
	return 0, false
}

func FunctionStackPagesTree(
	callSite []string,
	consumed int,
	start *FunctionStackPageIndex,
	o *typesv1.FunctionTreeOptions,
	load func(pages []uint32) ([]*FunctionStackPageIndex, error),
) (*typesv1.FunctionTree, error) {
	depth := depthOrDefault(o)
	pg, node := start, uint32(0)
	for _, name := range callSite[consumed:] {
		if p, ok := pg.cut[node]; ok {
			loaded, err := load([]uint32{p})
			if err != nil {
				return nil, err
			}
			pg, node = loaded[0], 0
		}
		c, ok := pg.child(node, name)
		if !ok {
			return &typesv1.FunctionTree{Callees: &typesv1.CallTree{}}, nil
		}
		node = c
	}
	root := &callTreeNode[string]{total: pg.total[node], self: pg.self[node]}
	if len(callSite) > 0 {
		root.name = callSite[len(callSite)-1]
	}
	type ref struct {
		page  *FunctionStackPageIndex
		node  uint32
		out   *callTreeNode[string]
		depth int
	}
	frontier := []ref{{page: pg, node: node, out: root, depth: depth}}
	for len(frontier) > 0 {
		var next, pending []ref
		for _, r := range frontier {
			if _, ok := r.page.cut[r.node]; ok {
				r.out.hasChildren = true
				if r.depth > 0 {
					pending = append(pending, r)
				}
				continue
			}
			if r.node+1 < r.page.end[r.node] {
				r.out.hasChildren = true
			}
			if r.depth == 0 {
				continue
			}
			for c := r.node + 1; c < r.page.end[r.node]; c = r.page.end[c] {
				child := r.out.child(r.page.names[r.page.name[c]])
				child.total += r.page.total[c]
				child.self += r.page.self[c]
				next = append(next, ref{page: r.page, node: c, out: child, depth: r.depth - 1})
			}
		}
		if len(pending) > 0 {
			ids := make([]uint32, len(pending))
			for i, r := range pending {
				ids[i] = r.page.cut[r.node]
			}
			loaded, err := load(ids)
			if err != nil {
				return nil, err
			}
			for i, r := range pending {
				next = append(next, ref{page: loaded[i], out: r.out, depth: r.depth})
			}
		}
		frontier = next
	}
	return &typesv1.FunctionTree{Callees: &typesv1.CallTree{Root: root.tree(func(s string) string { return s })}}, nil
}
