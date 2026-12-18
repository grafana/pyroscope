package blockbench

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/prometheus/model/labels"
	thanosobjstore "github.com/thanos-io/objstore"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	"github.com/grafana/pyroscope/v2/pkg/block/metadata"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/objstore/providers/filesystem"
	"github.com/grafana/pyroscope/v2/pkg/querybackend"
	"github.com/grafana/pyroscope/v2/pkg/querybackend/queryplan"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

const (
	// DefaultRequestLatency is the default simulated object-store time-to-first-byte floor.
	DefaultRequestLatency = 10 * time.Millisecond
	// DefaultStreamBandwidthBps is 500 Mbit/s expressed in bytes/sec (62,500,000 B/s).
	DefaultStreamBandwidthBps int64 = 500_000_000 / 8
)

// NetworkModel configures simulated object-store request latency (TTFB floor)
// and per-stream download bandwidth.
type NetworkModel struct {
	Latency      time.Duration `json:"latency" yaml:"latency"`
	BandwidthBps int64         `json:"bandwidth_bps" yaml:"bandwidth_bps"`
}

// ParseBandwidth parses human-readable bit or byte rates into bytes/sec.
// Supported examples: "0", "unlimited", "500Mbps", "500Mbit", "1Gbps", "62.5MBps", "62.5MB/s", "64MiB/s".
func ParseBandwidth(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || strings.EqualFold(s, "unlimited") || strings.EqualFold(s, "inf") || strings.EqualFold(s, "none") {
		return 0, nil
	}

	s = strings.ReplaceAll(s, " ", "")
	numEnd := 0
	for numEnd < len(s) && ((s[numEnd] >= '0' && s[numEnd] <= '9') || s[numEnd] == '.' || s[numEnd] == '-') {
		numEnd++
	}
	if numEnd == 0 {
		return 0, fmt.Errorf("invalid bandwidth %q", raw)
	}
	val, err := strconv.ParseFloat(s[:numEnd], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid bandwidth number in %q: %w", raw, err)
	}
	if val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("bandwidth must be non-negative, got %q", raw)
	}
	if val == 0 {
		return 0, nil
	}

	unit := strings.TrimSuffix(s[numEnd:], "/s")
	unit = strings.TrimSuffix(unit, "ps")
	unit = strings.TrimSuffix(unit, "p/s")

	var multiplier float64
	switch unit {
	case "", "B":
		multiplier = 1
	case "b", "bit", "bits":
		multiplier = 1.0 / 8.0
	case "k", "K", "kb", "Kb", "kbit", "Kbit":
		multiplier = 1e3 / 8.0
	case "m", "M", "mb", "Mb", "mbit", "Mbit":
		multiplier = 1e6 / 8.0
	case "g", "G", "gb", "Gb", "gbit", "Gbit":
		multiplier = 1e9 / 8.0
	case "kib", "Kib", "Kibit":
		multiplier = float64(1<<10) / 8.0
	case "mib", "Mib", "Mibit":
		multiplier = float64(1<<20) / 8.0
	case "gib", "Gib", "Gibit":
		multiplier = float64(1<<30) / 8.0
	case "kB", "KB":
		multiplier = 1e3
	case "MB":
		multiplier = 1e6
	case "GB":
		multiplier = 1e9
	case "KiB":
		multiplier = float64(1 << 10)
	case "MiB":
		multiplier = float64(1 << 20)
	case "GiB":
		multiplier = float64(1 << 30)
	default:
		return 0, fmt.Errorf("unsupported bandwidth unit %q in %q (examples: 500Mbps, 62.5MB/s, 64MiB/s, 0)", s[numEnd:], raw)
	}

	bps := int64(math.Round(val * multiplier))
	if bps <= 0 {
		return 0, fmt.Errorf("bandwidth %q rounds to 0 B/s", raw)
	}
	return bps, nil
}

// FormatBandwidth formats bytes/sec as a human-readable bit/byte rate string.
func FormatBandwidth(bps int64) string {
	if bps <= 0 {
		return "unlimited"
	}
	bits := bps * 8
	switch {
	case bits%1_000_000_000 == 0:
		return fmt.Sprintf("%d Gbps (%.1f MB/s)", bits/1_000_000_000, float64(bps)/1e6)
	case bits%1_000_000 == 0:
		return fmt.Sprintf("%d Mbps (%.1f MB/s)", bits/1_000_000, float64(bps)/1e6)
	default:
		return fmt.Sprintf("%.1f Mbps (%.1f MB/s)", float64(bits)/1e6, float64(bps)/1e6)
	}
}

// LatencyBucket wraps a thanosobjstore.Bucket, counting remote-style requests
// and bytes while optionally simulating a TTFB latency floor and per-stream bandwidth.
type LatencyBucket struct {
	thanosobjstore.Bucket
	latency      time.Duration
	bandwidthBps int64
	requests     atomic.Int64
	rangeBytes   atomic.Int64
	readBytes    atomic.Int64
}

// NewNetworkBucket constructs a LatencyBucket with a TTFB latency floor and per-stream bandwidth cap.
func NewNetworkBucket(bucket thanosobjstore.Bucket, netModel NetworkModel) *LatencyBucket {
	return &LatencyBucket{
		Bucket:       bucket,
		latency:      netModel.Latency,
		bandwidthBps: netModel.BandwidthBps,
	}
}

// ResetCounters zeroes request, requested-range-byte, and read-byte counters.
func (b *LatencyBucket) ResetCounters() {
	b.requests.Store(0)
	b.rangeBytes.Store(0)
	b.readBytes.Store(0)
}

// Requests returns the number of object-storage requests recorded since ResetCounters.
func (b *LatencyBucket) Requests() int64 {
	return b.requests.Load()
}

// RangeBytes returns the total bytes requested via GetRange since ResetCounters.
func (b *LatencyBucket) RangeBytes() int64 {
	return b.rangeBytes.Load()
}

// ReadBytes returns the total payload bytes actually read from Get/GetRange streams since ResetCounters.
func (b *LatencyBucket) ReadBytes() int64 {
	return b.readBytes.Load()
}

func (b *LatencyBucket) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *LatencyBucket) wrapReader(ctx context.Context, rc io.ReadCloser) io.ReadCloser {
	return &pacedReadCloser{
		ReadCloser:   rc,
		ctx:          ctx,
		bandwidthBps: b.bandwidthBps,
		start:        time.Now(),
		readCounter:  &b.readBytes,
	}
}

func (b *LatencyBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	b.requests.Add(1)
	if err := b.wait(ctx, b.latency); err != nil {
		return nil, err
	}
	b.rangeBytes.Add(length)
	rc, err := b.Bucket.GetRange(ctx, name, off, length)
	if err != nil {
		return nil, err
	}
	return b.wrapReader(ctx, rc), nil
}

func (b *LatencyBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	b.requests.Add(1)
	if err := b.wait(ctx, b.latency); err != nil {
		return nil, err
	}
	rc, err := b.Bucket.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return b.wrapReader(ctx, rc), nil
}

func (b *LatencyBucket) Attributes(ctx context.Context, name string) (thanosobjstore.ObjectAttributes, error) {
	b.requests.Add(1)
	if err := b.wait(ctx, b.latency); err != nil {
		return thanosobjstore.ObjectAttributes{}, err
	}
	return b.Bucket.Attributes(ctx, name)
}

type pacedReadCloser struct {
	io.ReadCloser
	ctx          context.Context
	bandwidthBps int64
	start        time.Time
	bytesRead    int64
	readCounter  *atomic.Int64
}

func (r *pacedReadCloser) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.bytesRead += int64(n)
		r.readCounter.Add(int64(n))
		if r.bandwidthBps > 0 {
			expected := time.Duration(float64(r.bytesRead) * float64(time.Second) / float64(r.bandwidthBps))
			ahead := expected - time.Since(r.start)
			// Pay the transfer delay before returning bytes: callers may read
			// exactly the requested range and close without reading EOF.
			if ahead > 0 {
				timer := time.NewTimer(ahead)
				select {
				case <-r.ctx.Done():
					timer.Stop()
					return n, r.ctx.Err()
				case <-timer.C:
				}
			}
		}
	}
	return n, err
}

// BlockEnv holds a BlockReader wired to a local block.bin file via a symlinked
// filesystem bucket and a LatencyBucket.
type BlockEnv struct {
	BlockPath string
	Meta      *metastorev1.BlockMeta
	Tenants   []string
	Network   NetworkModel
	Storage   *LatencyBucket
	Reader    *querybackend.BlockReader
	closeFn   func() error
}

// OpenBlockEnv opens blockPath, decodes its footer metadata, symlinks it into
// a private temporary directory inside tempRoot (or the system temp directory
// when empty) under its canonical object path, and returns a BlockEnv configured
// with netModel's TTFB floor and per-stream bandwidth cap.
func OpenBlockEnv(blockPath, tempRoot string, netModel NetworkModel) (*BlockEnv, error) {
	if netModel.Latency < 0 {
		return nil, fmt.Errorf("negative latency %s", netModel.Latency)
	}
	if netModel.BandwidthBps < 0 {
		return nil, fmt.Errorf("negative bandwidth %d B/s", netModel.BandwidthBps)
	}
	absPath, err := filepath.Abs(blockPath)
	if err != nil {
		return nil, fmt.Errorf("resolve block path: %w", err)
	}
	md, err := ReadBlockFooter(absPath)
	if err != nil {
		return nil, err
	}

	objectPath := block.ObjectPath(md)
	if !filepath.IsLocal(objectPath) {
		return nil, fmt.Errorf("invalid block object path %q", objectPath)
	}
	tempDir, err := os.MkdirTemp(tempRoot, "pyroscope-blockbench-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	cleanupTemp := func() error { return os.RemoveAll(tempDir) }

	object := filepath.Join(tempDir, objectPath)
	if err := os.MkdirAll(filepath.Dir(object), 0755); err != nil {
		_ = cleanupTemp()
		return nil, fmt.Errorf("mkdir object dir: %w", err)
	}
	if err := os.Symlink(absPath, object); err != nil {
		_ = cleanupTemp()
		return nil, fmt.Errorf("symlink block object: %w", err)
	}

	bucket, err := filesystem.NewBucket(tempDir)
	if err != nil {
		_ = cleanupTemp()
		return nil, fmt.Errorf("open filesystem bucket: %w", err)
	}

	storage := NewNetworkBucket(bucket, netModel)
	reader := querybackend.NewBlockReader(
		log.NewNopLogger(),
		&objstore.ReaderAtBucket{Bucket: storage},
		nil,
		validation.MockDefaultOverrides(),
	)

	var tenants []string
	for _, ds := range md.Datasets {
		tenants = append(tenants, md.StringTable[ds.Tenant])
	}
	slices.Sort(tenants)
	tenants = slices.Compact(tenants)

	return &BlockEnv{
		BlockPath: absPath,
		Meta:      md,
		Tenants:   tenants,
		Network:   netModel,
		Storage:   storage,
		Reader:    reader,
		closeFn: func() error {
			return errors.Join(bucket.Close(), cleanupTemp())
		},
	}, nil
}

// Close releases the underlying filesystem bucket and any owned temp directory.
func (e *BlockEnv) Close() error {
	if e != nil && e.closeFn != nil {
		return e.closeFn()
	}
	return nil
}

// BuildPlanForSelector builds a QueryPlan mirroring QueryFrontend + Metastore routing:
//   - If labelSelector has strict service_name="...", only matching Format0 datasets are included.
//   - Otherwise, if the block has Format1 (dataset_tsdb_index) pseudo-datasets, only Format1 datasets are included.
//   - Otherwise, all Format0 datasets are included.
func (e *BlockEnv) BuildPlanForSelector(labelSelector string) (*queryv1.QueryPlan, error) {
	return BuildPlanForSelector(e.Meta, labelSelector)
}

// ReadBlockFooter reads and decodes the trailing BlockMeta footer from a local block.bin file.
func ReadBlockFooter(blockPath string) (*metastorev1.BlockMeta, error) {
	f, err := os.Open(blockPath)
	if err != nil {
		return nil, fmt.Errorf("open block %s: %w", blockPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat block %s: %w", blockPath, err)
	}
	if info.Size() < 8 {
		return nil, fmt.Errorf("block file %s too small (%d bytes)", blockPath, info.Size())
	}
	var trailer [8]byte
	if _, err := f.ReadAt(trailer[:], info.Size()-int64(len(trailer))); err != nil {
		return nil, fmt.Errorf("read block trailer: %w", err)
	}
	size := int64(binary.BigEndian.Uint32(trailer[:4])) + int64(len(trailer))
	if size > info.Size() {
		return nil, fmt.Errorf("invalid footer size %d > file size %d", size, info.Size())
	}
	footer := make([]byte, size)
	if _, err := f.ReadAt(footer, info.Size()-size); err != nil {
		return nil, fmt.Errorf("read block footer: %w", err)
	}

	var md metastorev1.BlockMeta
	if err := metadata.Decode(footer, &md); err != nil {
		return nil, fmt.Errorf("decode block footer: %w", err)
	}
	md.Size = uint64(info.Size())
	return &md, nil
}

// BuildPlanForSelector constructs a QueryPlan for fullMeta and labelSelector using
// realistic metastore dataset pruning.
func BuildPlanForSelector(fullMeta *metastorev1.BlockMeta, labelSelector string) (*queryv1.QueryPlan, error) {
	matchers, err := phlaremodel.ParseMetricSelector(labelSelector)
	if err != nil {
		return nil, fmt.Errorf("parse label selector %q: %w", labelSelector, err)
	}

	var svcEqual []*labels.Matcher
	for _, m := range matchers {
		if m.Name == phlaremodel.LabelNameServiceName && m.Type == labels.MatchEqual {
			svcEqual = append(svcEqual, m)
		}
	}

	var hasFormat1 bool
	for _, ds := range fullMeta.Datasets {
		if block.DatasetFormat(ds.Format) == block.DatasetFormat1 {
			hasFormat1 = true
			break
		}
	}

	cloned := fullMeta.CloneVT()
	var filtered []*metastorev1.Dataset
	switch {
	case len(svcEqual) > 0:
		lm := metadata.NewLabelMatcher(cloned.StringTable, svcEqual)
		for _, ds := range cloned.Datasets {
			if block.DatasetFormat(ds.Format) == block.DatasetFormat0 && lm.Matches(ds.Labels) {
				filtered = append(filtered, ds)
			}
		}
	case hasFormat1:
		for _, ds := range cloned.Datasets {
			if block.DatasetFormat(ds.Format) == block.DatasetFormat1 {
				filtered = append(filtered, ds)
			}
		}
	default:
		filtered = cloned.Datasets
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("no datasets matched selector %s", labelSelector)
	}
	cloned.Datasets = filtered
	meta := []*metastorev1.BlockMeta{cloned}
	SanitizeMetadata(meta)
	return queryplan.Build(meta, 10, 10), nil
}

// SanitizeMetadata ensures blocks containing Format1 pseudo-datasets do not also
// carry Format0 datasets in the same plan entry.
func SanitizeMetadata(meta []*metastorev1.BlockMeta) {
	for _, m := range meta {
		for _, d := range m.Datasets {
			if block.DatasetFormat(d.Format) == block.DatasetFormat1 {
				m.Datasets = slices.DeleteFunc(m.Datasets, func(x *metastorev1.Dataset) bool {
					return x.Format == 0
				})
				break
			}
		}
	}
}
