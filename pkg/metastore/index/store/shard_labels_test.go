package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
)

func labelsTestBlock(datasets ...*metastorev1.Dataset) *metastorev1.BlockMeta {
	return &metastorev1.BlockMeta{Datasets: datasets}
}

func labelsTestDataset(tenant int32, minTime, maxTime int64, labels ...int32) *metastorev1.Dataset {
	return &metastorev1.Dataset{Tenant: tenant, MinTime: minTime, MaxTime: maxTime, Labels: labels}
}

type labelSetState struct {
	tenant  int32
	pairs   []int32
	minTime int64
	maxTime int64
	present bool
}

func labelSetStates(sets []*LabelSet) []labelSetState {
	states := make([]labelSetState, 0, len(sets))
	for _, s := range sets {
		states = append(states, labelSetState{
			tenant:  s.Tenant(),
			pairs:   s.Pairs(),
			minTime: s.MinTime(),
			maxTime: s.MaxTime(),
			present: s.IsPresent(),
		})
	}
	return states
}

func TestShardLabels_AddRemove(t *testing.T) {
	l := NewShardLabels()
	l.Add(labelsTestBlock(
		labelsTestDataset(1, 10, 20, 2, 5, 6, 7, 8, 2, 5, 6, 7, 9),
		labelsTestDataset(2, 15, 25, 2, 5, 6, 7, 8),
	))
	l.Add(labelsTestBlock(
		labelsTestDataset(1, 5, 18, 2, 5, 6, 7, 8),
	))

	sets, ready := allSets(l)
	assert.False(t, ready)
	assert.Equal(t, []labelSetState{
		{tenant: 1, pairs: []int32{5, 6, 7, 8}, minTime: 5, maxTime: 20, present: true},
		{tenant: 1, pairs: []int32{5, 6, 7, 9}, minTime: 10, maxTime: 20, present: true},
		{tenant: 2, pairs: []int32{5, 6, 7, 8}, minTime: 15, maxTime: 25, present: true},
	}, labelSetStates(sets))

	l.Remove(labelsTestBlock(
		labelsTestDataset(1, 10, 20, 2, 5, 6, 7, 8, 2, 5, 6, 7, 9),
	))
	sets, _ = allSets(l)
	assert.Equal(t, []bool{true, false, true}, presence(sets))

	l.Remove(labelsTestBlock(
		labelsTestDataset(1, 5, 18, 2, 5, 6, 7, 8),
	))
	sets, _ = allSets(l)
	assert.Equal(t, []bool{false, false, true}, presence(sets))
	setCount, present, _ := l.Stats()
	assert.Equal(t, 3, setCount)
	assert.Equal(t, 1, present)

	l.MarkReady()
	_, ready = allSets(l)
	assert.True(t, ready)
}

func TestShardLabels_RemoveBeforeAdd(t *testing.T) {
	block := labelsTestBlock(labelsTestDataset(1, 10, 20, 1, 5, 6))
	l := NewShardLabels()
	l.Remove(block)
	sets, _ := allSets(l)
	assert.Equal(t, []bool{false}, presence(sets))
	_, present, _ := l.Stats()
	assert.Equal(t, 0, present)

	l.Add(block)
	sets, _ = allSets(l)
	assert.Equal(t, []bool{false}, presence(sets))

	l.Add(labelsTestBlock(labelsTestDataset(1, 30, 40, 1, 5, 6)))
	sets, _ = allSets(l)
	_, present, _ = l.Stats()
	assert.Equal(t, 1, present)
	assert.Equal(t, []labelSetState{
		{tenant: 1, pairs: []int32{5, 6}, minTime: 10, maxTime: 40, present: true},
	}, labelSetStates(sets))
}

func TestShardLabels_Snapshot(t *testing.T) {
	var l *ShardLabels
	assert.Nil(t, l.Snapshot())
	sets, ready := allSets(l)
	assert.Nil(t, sets)
	assert.False(t, ready)

	l = NewShardLabels()
	l.Add(labelsTestBlock(labelsTestDataset(1, 10, 20, 1, 5, 6)))
	l.MarkReady()
	snapshot := l.Snapshot()

	l.Add(labelsTestBlock(labelsTestDataset(1, 10, 30, 1, 5, 7)))
	l.Add(labelsTestBlock(labelsTestDataset(2, 10, 30, 1, 5, 7)))
	l.Remove(labelsTestBlock(labelsTestDataset(1, 10, 20, 1, 5, 6)))

	sets, ready = allSets(snapshot)
	require.True(t, ready)
	assert.Equal(t, []bool{false, true}, presence(sets))

	sets, _ = allSets(l)
	assert.Len(t, sets, 3)
}

func TestShard_ShallowCopyLabels(t *testing.T) {
	s := NewShard(Partition{}, "tenant", 1)
	assert.Nil(t, s.ShallowCopy().Labels)

	s.Labels = NewShardLabels()
	s.Labels.Add(labelsTestBlock(labelsTestDataset(1, 10, 20, 1, 5, 6)))
	c := s.ShallowCopy()
	s.Labels.Add(labelsTestBlock(labelsTestDataset(2, 10, 20, 1, 5, 7)))

	sets, ready := allSets(c.Labels)
	assert.False(t, ready)
	assert.Len(t, sets, 1)
}

func presence(sets []*LabelSet) []bool {
	p := make([]bool, len(sets))
	for i, s := range sets {
		p[i] = s.IsPresent()
	}
	return p
}

func allSets(l *ShardLabels) ([]*LabelSet, bool) {
	tenants, ready := l.Tenants()
	var sets []*LabelSet
	for _, t := range tenants {
		sets = append(sets, t.Sets()...)
	}
	return sets, ready
}

func TestShardLabels_GroupedByTenant(t *testing.T) {
	l := NewShardLabels()
	l.Add(labelsTestBlock(
		labelsTestDataset(1, 10, 20, 1, 5, 6),
		labelsTestDataset(2, 10, 20, 1, 5, 6),
		labelsTestDataset(1, 10, 20, 1, 5, 7),
	))
	l.Add(labelsTestBlock(labelsTestDataset(2, 10, 20, 1, 5, 8)))

	tenants, _ := l.Tenants()
	require.Len(t, tenants, 2)
	got := make(map[int32][][]int32)
	for _, ts := range tenants {
		for _, s := range ts.Sets() {
			assert.Equal(t, ts.Tenant(), s.Tenant())
			got[ts.Tenant()] = append(got[ts.Tenant()], s.Pairs())
		}
	}
	assert.Equal(t, map[int32][][]int32{
		1: {{5, 6}, {5, 7}},
		2: {{5, 6}, {5, 8}},
	}, got)
	sets, present, _ := l.Stats()
	assert.Equal(t, 4, sets)
	assert.Equal(t, 4, present)
}
