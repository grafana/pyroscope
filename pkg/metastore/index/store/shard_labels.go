package store

import (
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/grafana/pyroscope/v2/pkg/block/metadata"
)

type ShardLabels struct {
	mu       sync.RWMutex
	tenants  []*TenantLabelSets
	byTenant map[int32]*TenantLabelSets
	dict     map[string]*LabelSet
	size     int
	present  int
	ready    bool
	frozen   bool
	buf      []int32
}

type TenantLabelSets struct {
	tenant int32
	sets   atomic.Pointer[[]*LabelSet]
}

type LabelSet struct {
	key     string
	minTime atomic.Int64
	maxTime atomic.Int64
	count   atomic.Int64
	bounded bool
}

func NewShardLabels() *ShardLabels {
	return &ShardLabels{
		byTenant: make(map[int32]*TenantLabelSets),
		dict:     make(map[string]*LabelSet),
	}
}

func (l *ShardLabels) Add(md *metastorev1.BlockMeta) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ds := range md.Datasets {
		pairs := metadata.LabelPairs(ds.Labels)
		for pairs.Next() {
			s := l.getOrCreate(ds.Tenant, pairs.At())
			switch {
			case !s.bounded:
				s.minTime.Store(ds.MinTime)
				s.maxTime.Store(ds.MaxTime)
				s.bounded = true
			default:
				if ds.MinTime < s.minTime.Load() {
					s.minTime.Store(ds.MinTime)
				}
				if ds.MaxTime > s.maxTime.Load() {
					s.maxTime.Store(ds.MaxTime)
				}
			}
			if s.count.Add(1) == 1 {
				l.present++
			}
		}
	}
}

func (l *ShardLabels) Remove(md *metastorev1.BlockMeta) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ds := range md.Datasets {
		pairs := metadata.LabelPairs(ds.Labels)
		for pairs.Next() {
			if l.getOrCreate(ds.Tenant, pairs.At()).count.Add(-1) == 0 {
				l.present--
			}
		}
	}
}

func (l *ShardLabels) getOrCreate(tenant int32, pairs []int32) *LabelSet {
	l.buf = append(l.buf[:0], tenant)
	l.buf = append(l.buf, pairs...)
	k := int32string(l.buf)
	if s, ok := l.dict[k]; ok {
		return s
	}
	s := &LabelSet{key: strings.Clone(k)}
	l.dict[s.key] = s
	l.size++
	t, ok := l.byTenant[tenant]
	if !ok {
		t = &TenantLabelSets{tenant: tenant}
		t.sets.Store(new([]*LabelSet))
		l.byTenant[tenant] = t
		l.tenants = append(l.tenants, t)
	}
	sets := append(*t.sets.Load(), s)
	t.sets.Store(&sets)
	return s
}

func (l *ShardLabels) MarkReady() {
	l.mu.Lock()
	l.ready = true
	l.mu.Unlock()
}

func (l *ShardLabels) Tenants() ([]*TenantLabelSets, bool) {
	if l == nil {
		return nil, false
	}
	if l.frozen {
		return l.tenants, l.ready
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.tenants, l.ready
}

func (l *ShardLabels) Stats() (sets, present int, ready bool) {
	if l == nil {
		return 0, 0, false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.size, l.present, l.ready
}

func (l *ShardLabels) Snapshot() *ShardLabels {
	if l == nil {
		return nil
	}
	tenants, ready := l.Tenants()
	return &ShardLabels{tenants: tenants, ready: ready, frozen: true}
}

func (t *TenantLabelSets) Tenant() int32     { return t.tenant }
func (t *TenantLabelSets) Sets() []*LabelSet { return *t.sets.Load() }

func (s *LabelSet) Tenant() int32   { return int32s(s.key)[0] }
func (s *LabelSet) Pairs() []int32  { return int32s(s.key)[1:] }
func (s *LabelSet) MinTime() int64  { return s.minTime.Load() }
func (s *LabelSet) MaxTime() int64  { return s.maxTime.Load() }
func (s *LabelSet) IsPresent() bool { return s.count.Load() > 0 }

func int32string(data []int32) string {
	if len(data) == 0 {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Pointer(&data[0])), len(data)*4)
}

func int32s(s string) []int32 {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice((*int32)(unsafe.Pointer(unsafe.StringData(s))), len(s)/4)
}
