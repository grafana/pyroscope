package symdb

import (
	"context"
	"strconv"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/grafana/pyroscope/v2/pkg/iter"
	"github.com/grafana/pyroscope/v2/pkg/model"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/util"
	"github.com/grafana/pyroscope/v2/pkg/util/minheap"
)

func buildTree[N model.NodeName, I model.NodeNameI[N]](
	ctx context.Context,
	symbols *Symbols,
	appender *SampleAppender,
	maxNodes int64,
	selection *SelectedStackTraces,
	lookup func(int32) N,
) (*model.Tree[N, I], error) {
	// Like the pprof PGO builder, preserve all samples regardless of node limits.
	if selection.gopgo != nil {
		maxNodes = 0
	}
	if !selection.HasValidCallSite() {
		// TODO(bryan) Maybe return an error here? buildPprof returns a blank
		// profile. So mimicking that behavior for now.
		return &model.Tree[N, I]{}, nil
	}

	// If the number of samples is large (> 128K) and the StacktraceResolver
	// implements the range iterator, we will be building the tree based on
	// the parent pointer tree of the partition (a copy of). The only exception
	// is when the number of nodes is not limited, or is close to the number of
	// nodes in the original tree: the optimization is still beneficial in terms
	// of CPU, but is very expensive in terms of memory.
	// PGO transforms stacks relative to each leaf; the parent-pointer fast path
	// does not implement those transformations.
	iterator, ok := symbols.Stacktraces.(StacktraceIDRangeIterator)
	if ok && selection.gopgo == nil && shouldCopyTree(appender, maxNodes) {
		ranges := iterator.SplitStacktraceIDRanges(appender)
		return buildTreeFromParentPointerTrees[N, I](ctx, ranges, symbols, maxNodes, selection, lookup)
	}
	// Otherwise, use the basic approach: resolve each stack trace
	// and insert them into the new tree one by one. The method
	// performs best on small sample sets.

	// Select insert method depending on type
	var treeI I

	samples := appender.Samples()
	t := treeSymbolsFromPool()
	defer t.toPool()
	t.init(symbols, samples, selection, treeI.IsLocationTree())
	// Trimming can collapse many source stacks. Without trimming, avoid the
	// extra hash table and keep the direct insertion path.
	if selection.gopgo.GetKeepLocations() > 0 {
		var stacks pgoStackAccumulator
		stacks.init(samples, selection.gopgo)
		if err := symbols.Stacktraces.ResolveStacktraceLocations(ctx, &stacks, samples.StacktraceIDs); err != nil {
			return nil, err
		}
		for _, stack := range stacks.stacks {
			t.insertStacktrace(stack.locations, stack.value)
		}
	} else if err := symbols.Stacktraces.ResolveStacktraceLocations(ctx, t, samples.StacktraceIDs); err != nil {
		return nil, err
	}
	return model.TreeFromStacktraceTree[N, I](t.tree, maxNodes, lookup), nil
}

func shouldCopyTree(appender *SampleAppender, maxNodes int64) bool {
	const copyThreshold = 128 << 10
	expensiveTruncation := maxNodes <= 0 || maxNodes > int64(appender.Len())
	return appender.Len() > copyThreshold && !expensiveTruncation
}

type treeSymbols struct {
	symbols *Symbols
	samples *schemav1.Samples
	tree    *model.StacktraceTree
	lines   []int32
	locID   []int32 // only used when addLocation is true
	cur     int

	addLocation    bool
	calleeVariants map[int32]int32

	selection        *SelectedStackTraces
	funcNamesMatcher func(funcNames []int32) bool
}

var treeSymbolsPool = sync.Pool{
	New: func() any { return new(treeSymbols) },
}

func treeSymbolsFromPool() *treeSymbols {
	return treeSymbolsPool.Get().(*treeSymbols)
}

func (r *treeSymbols) toPool() {
	r.reset()
	treeSymbolsPool.Put(r)
}

func (r *treeSymbols) reset() {
	r.symbols = nil
	r.samples = nil
	r.tree.Reset()
	r.lines = r.lines[:0]
	r.locID = r.locID[:0]
	r.calleeVariants = nil
	r.funcNamesMatcher = nil
	r.selection = nil
	r.cur = 0
}

func (r *treeSymbols) init(symbols *Symbols, samples schemav1.Samples, selection *SelectedStackTraces, addLocation bool) {
	r.symbols = symbols
	r.samples = &samples
	r.selection = selection
	r.addLocation = addLocation

	if r.tree == nil {
		// Branching factor.
		r.tree = model.NewStacktraceTree(samples.Len() * 2)
	}
	if r.selection != nil && len(r.selection.callSite) > 0 {
		r.funcNamesMatcher = r.funcNamesMatchSelection
	}
}

func (r *treeSymbols) InsertStacktrace(_ uint32, locations []int32) {
	value := int64(r.samples.Values[r.cur])
	r.cur++
	if r.selection.gopgo != nil && len(locations) == 0 {
		return
	}
	r.insertStacktrace(locations, value)
}

func (r *treeSymbols) insertStacktrace(locations []int32, value int64) {
	needLines := !r.addLocation || r.funcNamesMatcher != nil // lines needed lines should be insered or we have a funNamesMatcher
	needLocs := r.addLocation                                // locs needed when requested

	if needLines {
		r.lines = r.lines[:0]
	}
	if needLocs {
		r.locID = r.locID[:0]
	}

	for i := 0; i < len(locations); i++ {
		if needLines {
			r.lines = addFunctionNames(r.lines, locations[i], r.symbols)
		}
		if needLocs {
			id := locations[i]
			if i == 0 && r.selection.gopgo.GetAggregateCallees() {
				id = r.pgoCallee(id)
			}
			r.locID = addLocationID(r.locID, id, r.symbols)
		}
	}
	if r.funcNamesMatcher == nil || r.funcNamesMatcher(r.lines) {
		if needLocs {
			r.tree.Insert(r.locID, value)
		} else {
			r.tree.Insert(r.lines, value)
		}
	}
}

// pgoCallee creates leaf-only variants; SymbolMerger canonicalizes them before tree merging.
func (r *treeSymbols) pgoCallee(id int32) int32 {
	if variant, ok := r.calleeVariants[id]; ok {
		return variant
	}
	loc := r.symbols.Locations[id]
	if len(loc.Line) == 0 {
		return id
	}
	if r.calleeVariants == nil {
		r.calleeVariants = make(map[int32]int32)
	}
	loc.Line = pgoCalleeLines(loc.Line, func(line *schemav1.InMemoryLine) { line.Line = 0 })
	variant := int32(len(r.symbols.Locations))
	loc.Id = uint64(variant)
	r.symbols.Locations = append(r.symbols.Locations, loc)
	r.calleeVariants[id] = variant
	return variant
}

// funcNamesMatchSelection checks if the funcNames match the selection.
// Note funcNames is a slice of function name references and is reversed. The first item is the last function in the stack trace.
func (r *treeSymbols) funcNamesMatchSelection(funcNames []int32) bool {
	if len(funcNames) < int(r.selection.depth) {
		return false
	}

	for i := 0; i < int(r.selection.depth); i++ {
		if r.symbols.Strings[funcNames[len(funcNames)-1-i]] != r.selection.callSite[i] {
			return false
		}
	}
	return true
}

func buildTreeFromParentPointerTrees[N model.NodeName, I model.NodeNameI[N]](
	ctx context.Context,
	ranges iter.Iterator[*StacktraceIDRange],
	symbols *Symbols,
	maxNodes int64,
	selection *SelectedStackTraces,
	lookup func(int32) N,
) (*model.Tree[N, I], error) {
	m := model.NewTreeMerger[N, I]()
	g, _ := errgroup.WithContext(ctx)
	for ranges.Next() {
		sr := ranges.At()
		g.Go(util.RecoverPanic(func() error {
			m.MergeTree(buildTreeForStacktraceIDRange[N, I](sr, symbols, maxNodes, selection, lookup))
			return nil
		}))
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return m.Tree(), nil
}

type nodeResult int64

const (
	nodeResultUnknown nodeResult = iota
	nodeResultMatch
	nodeResultDescendant
	nodeResultAncestor
	nodeResultNoMatch
)

func markNAncestors(idx int, nodes []Node, result nodeResult, depth int) {
	count := 0
	for idx != sentinel {
		if depth > 0 && count >= depth {
			break
		}
		if nodes[idx].Value != int64(nodeResultUnknown) {
			break
		}
		nodes[idx].Value = int64(result)
		idx = int(nodes[idx].Parent)
		count++
	}
}

type selectedNodeMarker struct {
	symbols   *Symbols
	selection *SelectedStackTraces
	nodes     []Node

	leaf         int // node we started with
	current      int // current node index
	depth        int // current stack depth
	selectionIdx int // references which callsite is need to be matched next
}

// markAncestors marks the ancestors of the leaf node we started with with the given result
// will only mark the ancestors that are not already marked
func (m *selectedNodeMarker) markAncestors(result nodeResult) {
	markNAncestors(m.leaf, m.nodes, result, -1)
}

// markMatch marks the match node and its ancestors and descendants
func (m *selectedNodeMarker) markMatch() {
	// get to the match node
	matchNode := m.leaf
	for i := 0; i < m.depth-int(m.selection.depth); i++ {
		matchNode = int(m.nodes[matchNode].Parent)
	}
	// first mark the match node's ancestors
	markNAncestors(matchNode, m.nodes, nodeResultAncestor, -1)
	// mark the match node as a match
	m.nodes[matchNode].Value = int64(nodeResultMatch)
	// mark the match node's descendants
	markNAncestors(matchNode, m.nodes, nodeResultDescendant, -1)
}

func (m *selectedNodeMarker) reset(idx int) {
	m.leaf = idx
	m.current = idx
	m.depth = 0
	m.selectionIdx = m.firstSelection()
}

func (m *selectedNodeMarker) firstSelection() int {
	return int(m.selection.depth) - 1
}

// nodeMatch checks if the current node matches the selection and update m.selectionIdx to reflect the next selection to match
// If it is -1 the full stack has been matched
func (m *selectedNodeMarker) matchNode() {
	for _, l := range m.symbols.Locations[m.nodes[m.current].Location].Line {
		if m.selectionIdx < 0 {
			m.selectionIdx = m.firstSelection()
			return
		}
		if m.selection.callSite[m.selectionIdx] != m.selection.funcNames[l.FunctionId] {
			m.selectionIdx = m.firstSelection()
			return
		}
		m.selectionIdx--
	}
}

// markStack marks the stack from the left node to the root node
func (m *selectedNodeMarker) markStack(leaf int) {
	m.reset(leaf)
	for {
		// if node result is known, we can mark nodes right away
		currentResult := nodeResult(m.nodes[m.current].Value)
		if currentResult != nodeResultUnknown {
			switch currentResult {
			case nodeResultDescendant, nodeResultMatch:
				m.markAncestors(nodeResultDescendant)
			case nodeResultAncestor, nodeResultNoMatch:
				m.markAncestors(nodeResultNoMatch)
			default:
				panic("unhandled node result: " + strconv.Itoa(int(currentResult)))
			}
			return
		}

		// check if the functionNames on this node, match the selector
		m.matchNode()

		// if the next node is the root or we are on the root node already break
		if next := m.nodes[m.current].Parent; next == sentinel || m.nodes[next].Parent == sentinel {
			if m.selectionIdx == -1 {
				// we found the match
				m.markMatch()
				return
			}

			// mark everything that is deepeer than the selection as no match
			if m.depth > int(m.selection.depth) {
				markNAncestors(m.leaf, m.nodes, nodeResultNoMatch, m.depth-int(m.selection.depth))
			}
			return
		}

		m.current = int(m.nodes[m.current].Parent)
		m.depth++
	}
}

// markSelectedNodes marks the nodes that are matched by the StacktraceSelector
// When processing the nodes from the parent pointer tree, it will temporarily use the values field to keep track of the state of each node.
// After the nodes are processed, the values field set to 0 and the truncation mark is used to mark the nodes that are not matched.
func markSelectedNodes(
	symbols *Symbols,
	selection *SelectedStackTraces,
	nodes []Node,
) []Node {
	m := &selectedNodeMarker{
		symbols:   symbols,
		selection: selection,
		nodes:     nodes,
	}

	// iterate over all nodes and check if they or their descendants match the selection
	for idx := range m.nodes {
		m.markStack(idx)
	}

	// iterate once again over all nodes and mark the nodes that are not matched as truncated
	for idx := range m.nodes {
		if nodes[idx].Value != int64(nodeResultDescendant) && nodes[idx].Value != int64(nodeResultMatch) {
			// mark them as truncated
			nodes[idx].Location |= truncationMark
		}
		// reset the value
		nodes[idx].Value = 0
	}

	return m.nodes
}

func buildTreeForStacktraceIDRange[N model.NodeName, I model.NodeNameI[N]](
	stacktraces *StacktraceIDRange,
	symbols *Symbols,
	maxNodes int64,
	selection *SelectedStackTraces,
	lookup func(int32) N,
) *model.Tree[N, I] {
	// Get the parent pointer tree for the range. The tree is
	// not specific to the samples we've collected and includes
	// all the stack traces.
	nodes := stacktraces.Nodes()
	// Filter stacktrace filter
	if selection != nil && len(selection.callSite) > 0 {
		nodes = markSelectedNodes(symbols, selection, nodes)
	}

	// SetNodeValues sets values to the nodes that match the
	// samples we've collected; those are not always leaves:
	// a node may have its own value (self) and children.
	stacktraces.SetNodeValues(nodes)
	// Propagate the values to the parent nodes. This is required
	// to identify the nodes that should be removed from the tree.
	// For each node, the value should be a sum of all the child
	// nodes (total).
	propagateNodeValues(nodes)
	// Next step is truncation: we need to mark leaf nodes of the
	// stack traces we want to keep, and ensure that their values
	// reflect their own weight (total for truncated leaves, self
	// for the true leaves).
	// We preserve more nodes than requested to preserve more
	// locations with inlined functions. The multiplier is
	// chosen empirically; it should be roughly equal to the
	// ratio of nodes in the location tree to the nodes in the
	// function tree (after truncation).
	markNodesForTruncation(nodes, maxNodes*4)
	// We now build an intermediate tree from the marked stack
	// traces. The reason is that the intermediate tree is
	// substantially bigger than the final one. The intermediate
	// tree is optimized for inserts and lookups, while the output
	// tree is optimized for merge operations.
	t := model.NewStacktraceTree(int(maxNodes))

	// Select insert method depending on type
	var treeI I
	if treeI.IsLocationTree() {
		insertStacktraces(t, nodes, symbols, addLocationID)
	} else {
		insertStacktraces(t, nodes, symbols, addFunctionNames)
	}

	// Finally, we convert the stack trace tree into the function
	// tree, dropping insignificant functions, and symbolizing the
	// nodes (function names).
	return model.TreeFromStacktraceTree[N, I](t, maxNodes, lookup)
}

func propagateNodeValues(nodes []Node) {
	for i := len(nodes) - 1; i >= 1; i-- {
		if p := nodes[i].Parent; p > 0 {
			nodes[p].Value += nodes[i].Value
		}
	}
}

func markNodesForTruncation(nodes []Node, maxNodes int64) {
	m := minValue(nodes, maxNodes)
	for i := 1; i < len(nodes); i++ {
		p := nodes[i].Parent
		v := nodes[i].Value
		// Remove previous truncation mark, potential set by the stacktrace filter
		nodes[i].Location &= ^truncationMark
		if v < m {
			nodes[i].Location |= truncationMark
			// Preserve values of truncated locations. The weight
			// of the truncated chain is accounted in the parent.
			if p >= 0 && nodes[p].Location&truncationMark != 0 {
				continue
			}
		}
		// Subtract the value of the location from the parent:
		// by doing so we ensure that the transient nodes have zero
		// weight, and then will be ignored by the tree builder.
		if p >= 0 {
			nodes[p].Value -= v
		}
	}
}

func insertStacktraces(t *model.StacktraceTree, nodes []Node, symbols *Symbols, addLocationF addLocationFunc) {
	l := int32(len(nodes))
	s := make([]int32, 0, 64)
	for i := int32(1); i < l; i++ {
		p := nodes[i].Parent
		v := nodes[i].Value
		if v > 0 && nodes[p].Location&truncationMark == 0 {
			s = resolveStack(s, nodes, i, addLocationF, symbols)
			t.Insert(s, v)
		}
	}
}

type addLocationFunc func([]int32, int32, *Symbols) []int32

func addFunctionNames(dst []int32, locID int32, symbols *Symbols) []int32 {
	loc := symbols.Locations[locID]
	for l := 0; l < len(loc.Line); l++ {
		dst = append(dst, int32(symbols.Functions[loc.Line[l].FunctionId].Name))
	}
	return dst
}

func addLocationID(dst []int32, locID int32, symbols *Symbols) []int32 {
	dst = append(dst, locID)
	return dst
}

func resolveStack(dst []int32, nodes []Node, i int32, addLocationF addLocationFunc, symbols *Symbols) []int32 {
	dst = dst[:0]
	for i > 0 {
		j := nodes[i].Location
		if j&truncationMark > 0 {
			dst = append(dst, sentinel)
		} else {
			dst = addLocationF(dst, j, symbols)
		}
		i = nodes[i].Parent
	}
	return dst
}

func minValue(nodes []Node, maxNodes int64) int64 {
	if maxNodes < 1 || maxNodes >= int64(len(nodes)) {
		return 0
	}
	h := make([]int64, 0, maxNodes)
	for i := range nodes {
		v := nodes[i].Value
		if len(h) >= int(maxNodes) {
			if v > h[0] {
				h = minheap.Pop(h)
			} else {
				continue
			}
		}
		h = minheap.Push(h, v)
	}
	if len(h) < int(maxNodes) {
		return 0
	}
	return h[0]
}
