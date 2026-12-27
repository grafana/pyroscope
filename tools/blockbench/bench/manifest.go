package blockbench

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	queryv1 "github.com/grafana/pyroscope/api/gen/proto/go/query/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/model/attributetable"
	"github.com/grafana/pyroscope/v2/pkg/model/heatmap"
)

const (
	QueryTypeTree                 = "tree"
	QueryTypeTreeFullSymbols      = "tree-full-symbols"
	QueryTypeTimeSeries           = "timeseries"
	QueryTypeTimeSeriesIndividual = "timeseries-individual"
	QueryTypeHeatmapSpan          = "heatmap-span"

	defaultStepSeconds = 15
	defaultMaxNodes    = 1024

	timeSeriesRelativeTolerance = 1e-12
	maxDiffPreviewBytes         = 2000

	GoldenStatusSkipped  = "skipped"
	GoldenStatusVerified = "verified"
	GoldenStatusUpdated  = "updated"
)

// AllQueryTypes lists the supported canonical query types.
var AllQueryTypes = []string{
	QueryTypeTree,
	QueryTypeTreeFullSymbols,
	QueryTypeTimeSeries,
	QueryTypeTimeSeriesIndividual,
	QueryTypeHeatmapSpan,
}

func canonicalQueryType(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case QueryTypeTree:
		return QueryTypeTree, nil
	case QueryTypeTreeFullSymbols:
		return QueryTypeTreeFullSymbols, nil
	case QueryTypeTimeSeries:
		return QueryTypeTimeSeries, nil
	case QueryTypeTimeSeriesIndividual, "timeseries-indivdual":
		return QueryTypeTimeSeriesIndividual, nil
	case QueryTypeHeatmapSpan:
		return QueryTypeHeatmapSpan, nil
	default:
		return "", fmt.Errorf("unsupported query_type %q (expected one of %s)", raw, strings.Join(AllQueryTypes, ", "))
	}
}

// Manifest defines a set of benchmark/golden queries stored next to a block.bin.
type Manifest struct {
	Block   string      `yaml:"block"`
	Queries []QueryCase `yaml:"queries"`
}

// QueryCase defines one selector + query type and optionally points to a separate
// YAML file containing the expected result body.
type QueryCase struct {
	Name              string   `yaml:"name"`
	LabelSelector     string   `yaml:"label_selector"`
	QueryType         string   `yaml:"query_type"` // tree | tree-full-symbols | timeseries | timeseries-individual | heatmap-span
	Step              float64  `yaml:"step,omitempty"`
	GroupBy           []string `yaml:"group_by,omitempty"`
	Limit             int64    `yaml:"limit,omitempty"`
	MaxNodes          int64    `yaml:"max_nodes,omitempty"`
	ProfileIDSelector []string `yaml:"profile_id_selector,omitempty"`
	SpanSelector      []string `yaml:"span_selector,omitempty"`
	TraceIDSelector   []string `yaml:"trace_id_selector,omitempty"`
	StartTime         int64    `yaml:"start_time,omitempty"`
	EndTime           int64    `yaml:"end_time,omitempty"`
	ExpectedFile      string   `yaml:"expected_file,omitempty"`
}

// TimeSeriesResult is the normalized YAML representation of a timeseries or timeseries-individual response.
type TimeSeriesResult struct {
	SeriesCount int            `yaml:"series_count"`
	TotalPoints int            `yaml:"total_points"`
	Series      []SeriesRecord `yaml:"series"`
}

// SeriesRecord holds sorted labels and timestamp-ordered points for one time series.
type SeriesRecord struct {
	Labels []Label `yaml:"labels,omitempty"`
	Points []Point `yaml:"points"`
}

// Label is a name/value label pair in a golden file.
type Label struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

// Point is a timestamp/value sample (and optional exemplars) in a golden file.
type Point struct {
	Timestamp int64            `yaml:"timestamp"`
	Value     float64          `yaml:"value"`
	Exemplars []ExemplarRecord `yaml:"exemplars,omitempty"`
}

// ExemplarRecord is a deterministic YAML representation of a profile/span exemplar.
type ExemplarRecord struct {
	Timestamp int64   `yaml:"timestamp"`
	Value     int64   `yaml:"value"`
	ProfileID string  `yaml:"profile_id,omitempty"`
	SpanID    string  `yaml:"span_id,omitempty"`
	TraceID   string  `yaml:"trace_id,omitempty"`
	Labels    []Label `yaml:"labels,omitempty"`
}

// TreeResult is the normalized YAML representation of a tree query response.
type TreeResult struct {
	Total           int64    `yaml:"total"`
	CollapsedStacks []string `yaml:"collapsed_stacks"`
}

// TreeFullSymbolsResult is the normalized YAML representation of a tree-full-symbols query response.
type TreeFullSymbolsResult struct {
	Total           int64    `yaml:"total"`
	StringsCount    int      `yaml:"strings_count"`
	MappingsCount   int      `yaml:"mappings_count"`
	LocationsCount  int      `yaml:"locations_count"`
	FunctionsCount  int      `yaml:"functions_count"`
	CollapsedStacks []string `yaml:"collapsed_stacks"`
}

// HeatmapSpanResult is the normalized YAML representation of a heatmap-span query response.
type HeatmapSpanResult struct {
	SeriesCount int                   `yaml:"series_count"`
	TotalCount  int64                 `yaml:"total_count"`
	Series      []HeatmapSeriesRecord `yaml:"series"`
}

// HeatmapSeriesRecord holds sorted labels and timestamp-ordered heatmap slots for one series.
type HeatmapSeriesRecord struct {
	Labels []Label             `yaml:"labels,omitempty"`
	Slots  []HeatmapSlotRecord `yaml:"slots"`
}

// HeatmapSlotRecord holds bucketed Y-axis values, counts, and span exemplars for one time slot.
type HeatmapSlotRecord struct {
	Timestamp int64            `yaml:"timestamp"`
	YMin      []float64        `yaml:"y_min"`
	Counts    []int32          `yaml:"counts"`
	Exemplars []ExemplarRecord `yaml:"exemplars,omitempty"`
}

// LoadManifest reads and validates a YAML manifest file, returning the parsed
// manifest and the resolved block.bin path. When blockOverride is non-empty, it
// takes precedence over manifest.Block.
func LoadManifest(manifestPath, blockOverride string) (*Manifest, string, error) {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, "", fmt.Errorf("read manifest %s: %w", manifestPath, err)
	}
	var m Manifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("parse manifest %s: %w", manifestPath, err)
	}
	blockPath := blockOverride
	if blockPath == "" {
		blockPath = m.Block
	}
	if blockPath == "" {
		return nil, "", fmt.Errorf("manifest %s has empty block path", manifestPath)
	}
	if !filepath.IsAbs(blockPath) && blockOverride == "" {
		blockPath = filepath.Join(filepath.Dir(manifestPath), blockPath)
	}
	blockPath, err = filepath.Abs(blockPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve block path: %w", err)
	}
	if len(m.Queries) == 0 {
		return nil, "", fmt.Errorf("manifest %s has no queries", manifestPath)
	}
	for i := range m.Queries {
		qt, err := canonicalQueryType(m.Queries[i].QueryType)
		if err != nil {
			return nil, "", fmt.Errorf("manifest %s query %q: %w", manifestPath, m.Queries[i].Name, err)
		}
		m.Queries[i].QueryType = qt
	}
	return &m, blockPath, nil
}

// ResolveExpectedPath resolves tc.ExpectedFile relative to manifestDir unless already absolute.
func ResolveExpectedPath(manifestDir string, tc QueryCase) string {
	if tc.ExpectedFile == "" {
		return ""
	}
	if filepath.IsAbs(tc.ExpectedFile) {
		return tc.ExpectedFile
	}
	return filepath.Join(manifestDir, tc.ExpectedFile)
}

func resolveCaseTimeBounds(metaStart, metaEnd int64, tc QueryCase) (start, end int64) {
	start = tc.StartTime
	if start == 0 {
		start = metaStart
	}
	end = tc.EndTime
	if end == 0 {
		end = metaEnd + 1
	}
	return start, end
}

func resolveCaseStep(tc QueryCase) float64 {
	if tc.Step > 0 {
		return tc.Step
	}
	return defaultStepSeconds
}

// BuildInvokeRequest builds a BlockReader InvokeRequest for tc against env.
func (e *BlockEnv) BuildInvokeRequest(tc QueryCase) (*queryv1.InvokeRequest, error) {
	qt, err := canonicalQueryType(tc.QueryType)
	if err != nil {
		return nil, err
	}
	start, end := resolveCaseTimeBounds(e.Meta.MinTime, e.Meta.MaxTime, tc)
	plan, err := e.BuildPlanForSelector(tc.LabelSelector)
	if err != nil {
		return nil, err
	}

	var q *queryv1.Query
	switch qt {
	case QueryTypeTree, QueryTypeTreeFullSymbols:
		maxNodes := tc.MaxNodes
		if maxNodes == 0 {
			maxNodes = defaultMaxNodes
		}
		q = &queryv1.Query{
			QueryType: queryv1.QueryType_QUERY_TREE,
			Tree: &queryv1.TreeQuery{
				MaxNodes:          maxNodes,
				ProfileIdSelector: tc.ProfileIDSelector,
				SpanSelector:      tc.SpanSelector,
				TraceIdSelector:   tc.TraceIDSelector,
				FullSymbols:       qt == QueryTypeTreeFullSymbols,
			},
		}
	case QueryTypeTimeSeries:
		q = &queryv1.Query{
			QueryType: queryv1.QueryType_QUERY_TIME_SERIES,
			TimeSeries: &queryv1.TimeSeriesQuery{
				Step:         resolveCaseStep(tc),
				GroupBy:      tc.GroupBy,
				Limit:        tc.Limit,
				ExemplarType: typesv1.ExemplarType_EXEMPLAR_TYPE_NONE,
			},
		}
	case QueryTypeTimeSeriesIndividual:
		q = &queryv1.Query{
			QueryType: queryv1.QueryType_QUERY_TIME_SERIES_COMPACT,
			TimeSeriesCompact: &queryv1.TimeSeriesQuery{
				Step:         resolveCaseStep(tc),
				GroupBy:      tc.GroupBy,
				Limit:        tc.Limit,
				ExemplarType: typesv1.ExemplarType_EXEMPLAR_TYPE_INDIVIDUAL,
			},
		}
	case QueryTypeHeatmapSpan:
		step := resolveCaseStep(tc)
		stepMs := time.Duration(step * float64(time.Second)).Milliseconds()
		start -= stepMs
		q = &queryv1.Query{
			QueryType: queryv1.QueryType_QUERY_HEATMAP,
			Heatmap: &queryv1.HeatmapQuery{
				Step:         step,
				GroupBy:      tc.GroupBy,
				Limit:        tc.Limit,
				QueryType:    querierv1.HeatmapQueryType_HEATMAP_QUERY_TYPE_SPAN,
				ExemplarType: typesv1.ExemplarType_EXEMPLAR_TYPE_SPAN,
			},
		}
	}

	return &queryv1.InvokeRequest{
		StartTime:     start,
		EndTime:       end,
		LabelSelector: tc.LabelSelector,
		QueryPlan:     plan,
		Tenant:        e.Tenants,
		Query:         []*queryv1.Query{q},
	}, nil
}

// VerifyOrUpdateCaseResponse validates resp for tc against expectedPath (or writes expectedPath when update is true).
func VerifyOrUpdateCaseResponse(env *BlockEnv, tc QueryCase, resp *queryv1.InvokeResponse, expectedPath string, update bool) error {
	qt, err := canonicalQueryType(tc.QueryType)
	if err != nil {
		return err
	}
	if resp == nil || len(resp.Reports) != 1 {
		return fmt.Errorf("expected 1 report in response, got %d", lenReports(resp))
	}
	if expectedPath == "" {
		return errors.New("expected_file is empty")
	}

	switch qt {
	case QueryTypeTree:
		actual, err := NormalizeTreeReport(resp.Reports[0].GetTree())
		if err != nil {
			return err
		}
		return VerifyOrWriteGoldenYAML(expectedPath, actual, update)
	case QueryTypeTreeFullSymbols:
		actual, err := NormalizeTreeFullSymbolsReport(resp.Reports[0].GetTree())
		if err != nil {
			return err
		}
		return VerifyOrWriteGoldenYAML(expectedPath, actual, update)
	case QueryTypeTimeSeries:
		actual := NormalizeTimeSeries(resp.Reports[0].GetTimeSeries().GetTimeSeries())
		return VerifyOrWriteTimeSeriesYAML(expectedPath, actual, update)
	case QueryTypeTimeSeriesIndividual:
		actual := NormalizeTimeSeriesCompact(resp.Reports[0].GetTimeSeriesCompact())
		return VerifyOrWriteTimeSeriesYAML(expectedPath, actual, update)
	case QueryTypeHeatmapSpan:
		start, end := resolveCaseTimeBounds(env.Meta.MinTime, env.Meta.MaxTime, tc)
		stepMs := time.Duration(resolveCaseStep(tc) * float64(time.Second)).Milliseconds()
		actual := NormalizeHeatmapSpan(resp.Reports[0].GetHeatmap(), start, end, stepMs, tc.Limit)
		return VerifyOrWriteGoldenYAML(expectedPath, actual, update)
	default:
		return fmt.Errorf("unsupported query_type %q", tc.QueryType)
	}
}

func lenReports(resp *queryv1.InvokeResponse) int {
	if resp == nil {
		return 0
	}
	return len(resp.Reports)
}

// RunOptions configures benchmark and golden execution for RunCases / RunManifest.
type RunOptions struct {
	Latency      time.Duration
	BandwidthBps int64
	Iterations   int
	Warmup       int
	Filter       string
	VerifyGolden bool
	UpdateGolden bool
	TempRoot     string
}

// CaseResult captures timing, object-store I/O, allocation, and golden status for one QueryCase.
type CaseResult struct {
	Name          string          `json:"name" yaml:"name"`
	QueryType     string          `json:"query_type" yaml:"query_type"`
	LabelSelector string          `json:"label_selector" yaml:"label_selector"`
	Iterations    int             `json:"iterations" yaml:"iterations"`
	Durations     []time.Duration `json:"durations" yaml:"durations"`
	Min           time.Duration   `json:"min" yaml:"min"`
	Median        time.Duration   `json:"median" yaml:"median"`
	Mean          time.Duration   `json:"mean" yaml:"mean"`
	Max           time.Duration   `json:"max" yaml:"max"`
	RequestsPerOp float64         `json:"requests_per_op" yaml:"requests_per_op"`
	RangeBytesOp  float64         `json:"range_bytes_per_op" yaml:"range_bytes_per_op"`
	ReadBytesOp   float64         `json:"read_bytes_per_op" yaml:"read_bytes_per_op"`
	AllocBytesOp  float64         `json:"alloc_bytes_per_op" yaml:"alloc_bytes_per_op"`
	AllocsPerOp   float64         `json:"allocs_per_op" yaml:"allocs_per_op"`
	GoldenStatus  string          `json:"golden_status" yaml:"golden_status"`
}

// SuiteResult aggregates metadata and per-case results for a block benchmark run.
type SuiteResult struct {
	ManifestPath string        `json:"manifest_path,omitempty" yaml:"manifest_path,omitempty"`
	BlockPath    string        `json:"block_path" yaml:"block_path"`
	BlockID      string        `json:"block_id" yaml:"block_id"`
	BlockBytes   uint64        `json:"block_bytes" yaml:"block_bytes"`
	Datasets     int           `json:"datasets" yaml:"datasets"`
	Tenants      []string      `json:"tenants" yaml:"tenants"`
	Latency      time.Duration `json:"latency" yaml:"latency"`
	BandwidthBps int64         `json:"bandwidth_bps" yaml:"bandwidth_bps"`
	Results      []CaseResult  `json:"results" yaml:"results"`
}

// RunManifest loads manifestPath (with optional blockOverride) and runs matching cases.
func RunManifest(ctx context.Context, manifestPath, blockOverride string, opts RunOptions) (*SuiteResult, error) {
	manifest, blockPath, err := LoadManifest(manifestPath, blockOverride)
	if err != nil {
		return nil, err
	}
	env, err := OpenBlockEnv(blockPath, opts.TempRoot, NetworkModel{
		Latency:      opts.Latency,
		BandwidthBps: opts.BandwidthBps,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = env.Close() }()

	suite, err := RunCases(ctx, env, filepath.Dir(manifestPath), manifest.Queries, opts)
	if err != nil {
		return nil, err
	}
	suite.ManifestPath = manifestPath
	return suite, nil
}

// RunCases executes queries against env, collecting benchmark metrics and optionally
// verifying or updating golden YAML files resolved relative to manifestDir.
func RunCases(ctx context.Context, env *BlockEnv, manifestDir string, queries []QueryCase, opts RunOptions) (*SuiteResult, error) {
	if opts.Iterations < 0 {
		return nil, fmt.Errorf("iterations must be >= 0, got %d", opts.Iterations)
	}
	if opts.Warmup < 0 {
		return nil, fmt.Errorf("warmup must be >= 0, got %d", opts.Warmup)
	}
	if opts.VerifyGolden && opts.UpdateGolden {
		return nil, errors.New("verify and update golden cannot both be enabled")
	}

	var filterRE *regexp.Regexp
	if opts.Filter != "" {
		var err error
		filterRE, err = regexp.Compile(opts.Filter)
		if err != nil {
			return nil, fmt.Errorf("compile filter regex %q: %w", opts.Filter, err)
		}
	}

	suite := &SuiteResult{
		BlockPath:    env.BlockPath,
		BlockID:      env.Meta.Id,
		BlockBytes:   env.Meta.Size,
		Datasets:     len(env.Meta.Datasets),
		Tenants:      slices.Clone(env.Tenants),
		Latency:      env.Network.Latency,
		BandwidthBps: env.Network.BandwidthBps,
	}

	for _, tc := range queries {
		if filterRE != nil && !filterRE.MatchString(tc.Name) {
			continue
		}
		res, err := RunSingleCase(ctx, env, manifestDir, tc, opts)
		if err != nil {
			return nil, fmt.Errorf("case %s: %w", tc.Name, err)
		}
		suite.Results = append(suite.Results, res)
	}

	if len(suite.Results) == 0 {
		return nil, fmt.Errorf("no queries matched filter %q", opts.Filter)
	}
	return suite, nil
}

// RunSingleCase runs warmup, optional golden verification/update, and timed iterations for tc.
func RunSingleCase(ctx context.Context, env *BlockEnv, manifestDir string, tc QueryCase, opts RunOptions) (CaseResult, error) {
	if opts.Iterations < 0 || opts.Warmup < 0 {
		return CaseResult{}, errors.New("iterations and warmup must be non-negative")
	}
	if opts.VerifyGolden && opts.UpdateGolden {
		return CaseResult{}, errors.New("verify and update golden cannot both be enabled")
	}
	qt, err := canonicalQueryType(tc.QueryType)
	if err != nil {
		return CaseResult{}, err
	}
	tc.QueryType = qt

	req, err := env.BuildInvokeRequest(tc)
	if err != nil {
		return CaseResult{}, err
	}

	goldenStatus := GoldenStatusSkipped
	expectedPath := ResolveExpectedPath(manifestDir, tc)
	needGoldenCall := (opts.VerifyGolden || opts.UpdateGolden) && expectedPath != ""

	var lastWarmupResp *queryv1.InvokeResponse
	warmupRuns := opts.Warmup
	if needGoldenCall && warmupRuns == 0 && opts.Iterations == 0 {
		warmupRuns = 1
	}

	for range warmupRuns {
		resp, invokeErr := env.Reader.Invoke(ctx, req)
		if invokeErr != nil {
			return CaseResult{}, invokeErr
		}
		if len(resp.Reports) == 0 {
			return CaseResult{}, errors.New("empty reports")
		}
		lastWarmupResp = resp
	}

	if needGoldenCall && lastWarmupResp != nil {
		if err := VerifyOrUpdateCaseResponse(env, tc, lastWarmupResp, expectedPath, opts.UpdateGolden); err != nil {
			return CaseResult{}, err
		}
		if opts.UpdateGolden {
			goldenStatus = GoldenStatusUpdated
		} else {
			goldenStatus = GoldenStatusVerified
		}
	}

	res := CaseResult{
		Name:          tc.Name,
		QueryType:     tc.QueryType,
		LabelSelector: tc.LabelSelector,
		Iterations:    opts.Iterations,
		GoldenStatus:  goldenStatus,
	}
	if opts.Iterations == 0 {
		return res, nil
	}

	durations := make([]time.Duration, opts.Iterations)
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	env.Storage.ResetCounters()

	var firstIterResp *queryv1.InvokeResponse
	for i := range opts.Iterations {
		start := time.Now()
		resp, invokeErr := env.Reader.Invoke(ctx, req)
		durations[i] = time.Since(start)
		if invokeErr != nil {
			return CaseResult{}, invokeErr
		}
		if len(resp.Reports) == 0 {
			return CaseResult{}, errors.New("empty reports")
		}
		if i == 0 {
			firstIterResp = resp
		}
	}

	totalReqs := env.Storage.Requests()
	totalRangeBytes := env.Storage.RangeBytes()
	totalReadBytes := env.Storage.ReadBytes()
	runtime.ReadMemStats(&afterMem)

	if needGoldenCall && goldenStatus == GoldenStatusSkipped && firstIterResp != nil {
		if err := VerifyOrUpdateCaseResponse(env, tc, firstIterResp, expectedPath, opts.UpdateGolden); err != nil {
			return CaseResult{}, err
		}
		if opts.UpdateGolden {
			res.GoldenStatus = GoldenStatusUpdated
		} else {
			res.GoldenStatus = GoldenStatusVerified
		}
	}

	n := float64(opts.Iterations)
	res.Durations = durations
	res.Min, res.Median, res.Mean, res.Max = summarizeDurations(durations)
	res.RequestsPerOp = float64(totalReqs) / n
	res.RangeBytesOp = float64(totalRangeBytes) / n
	res.ReadBytesOp = float64(totalReadBytes) / n
	if afterMem.TotalAlloc >= beforeMem.TotalAlloc {
		res.AllocBytesOp = float64(afterMem.TotalAlloc-beforeMem.TotalAlloc) / n
	}
	if afterMem.Mallocs >= beforeMem.Mallocs {
		res.AllocsPerOp = float64(afterMem.Mallocs-beforeMem.Mallocs) / n
	}
	return res, nil
}

func summarizeDurations(durations []time.Duration) (minD, medianD, meanD, maxD time.Duration) {
	if len(durations) == 0 {
		return 0, 0, 0, 0
	}
	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		medianD = sorted[mid]
	} else {
		medianD = (sorted[mid-1] + sorted[mid]) / 2
	}
	return sorted[0], medianD, time.Duration(int64(sum) / int64(len(sorted))), sorted[len(sorted)-1]
}

func normalizeLabels(pairs []*typesv1.LabelPair) []Label {
	if len(pairs) == 0 {
		return nil
	}
	lbls := make([]Label, 0, len(pairs))
	for _, lp := range pairs {
		lbls = append(lbls, Label{Name: lp.Name, Value: lp.Value})
	}
	slices.SortFunc(lbls, func(a, b Label) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return lbls
}

func normalizeExemplars(exemplars []*typesv1.Exemplar) []ExemplarRecord {
	if len(exemplars) == 0 {
		return nil
	}
	out := make([]ExemplarRecord, 0, len(exemplars))
	for _, ex := range exemplars {
		if ex == nil {
			continue
		}
		out = append(out, ExemplarRecord{
			Timestamp: ex.Timestamp,
			Value:     ex.Value,
			ProfileID: ex.ProfileId,
			SpanID:    ex.SpanId,
			TraceID:   ex.TraceId,
			Labels:    normalizeLabels(ex.Labels),
		})
	}
	slices.SortFunc(out, func(a, b ExemplarRecord) int {
		if c := cmp.Compare(a.Timestamp, b.Timestamp); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ProfileID, b.ProfileID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SpanID, b.SpanID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.TraceID, b.TraceID); c != 0 {
			return c
		}
		return cmp.Compare(formatLabels(a.Labels), formatLabels(b.Labels))
	})
	return out
}

// NormalizeTimeSeries deterministically sorts labels, points, exemplars, and series for YAML comparison.
func NormalizeTimeSeries(series []*typesv1.Series) TimeSeriesResult {
	out := TimeSeriesResult{
		SeriesCount: len(series),
		Series:      make([]SeriesRecord, 0, len(series)),
	}
	for _, s := range series {
		lbls := normalizeLabels(s.Labels)
		pts := make([]Point, 0, len(s.Points))
		for _, p := range s.Points {
			pts = append(pts, Point{
				Timestamp: p.Timestamp,
				Value:     p.Value,
				Exemplars: normalizeExemplars(p.Exemplars),
			})
		}
		slices.SortFunc(pts, func(a, b Point) int {
			return cmp.Compare(a.Timestamp, b.Timestamp)
		})
		out.TotalPoints += len(pts)
		out.Series = append(out.Series, SeriesRecord{
			Labels: lbls,
			Points: pts,
		})
	}
	slices.SortFunc(out.Series, func(a, b SeriesRecord) int {
		return cmp.Compare(formatLabels(a.Labels), formatLabels(b.Labels))
	})
	return out
}

// NormalizeTimeSeriesCompact expands a compact TimeSeriesCompactReport via its AttributeTable
// and normalizes the resulting series and individual exemplars.
func NormalizeTimeSeriesCompact(report *queryv1.TimeSeriesCompactReport) TimeSeriesResult {
	if report == nil || len(report.TimeSeries) == 0 {
		return TimeSeriesResult{Series: []SeriesRecord{}}
	}
	table := report.AttributeTable
	if table == nil {
		table = &queryv1.AttributeTable{}
	}
	expanded := make([]*typesv1.Series, len(report.TimeSeries))
	for i, s := range report.TimeSeries {
		pts := make([]*typesv1.Point, len(s.Points))
		for j, p := range s.Points {
			pt := &typesv1.Point{
				Timestamp: p.Timestamp,
				Value:     p.Value,
			}
			if len(p.Exemplars) > 0 {
				pt.Exemplars = attributetable.ResolveExemplars(p.Exemplars, table)
			}
			pts[j] = pt
		}
		expanded[i] = &typesv1.Series{
			Labels: attributetable.ResolveLabelPairs(s.AttributeRefs, table),
			Points: pts,
		}
	}
	return NormalizeTimeSeries(expanded)
}

func formatLabels(lbls []Label) string {
	var sb strings.Builder
	for i, l := range lbls {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(l.Name)
		sb.WriteByte('=')
		sb.WriteString(l.Value)
	}
	return sb.String()
}

// NormalizeTreeReport decodes a serialized TreeReport into its total and sorted collapsed stacks.
func NormalizeTreeReport(report *queryv1.TreeReport) (TreeResult, error) {
	if report == nil || len(report.Tree) == 0 {
		return TreeResult{}, nil
	}
	tr, err := phlaremodel.UnmarshalTree[phlaremodel.FunctionName, phlaremodel.FunctionNameI](report.Tree)
	if err != nil {
		return TreeResult{}, fmt.Errorf("unmarshal tree: %w", err)
	}

	var buf bytes.Buffer
	tr.WriteCollapsed(&buf)
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return TreeResult{
		Total:           tr.Total(),
		CollapsedStacks: lines,
	}, nil
}

// NormalizeTreeFullSymbolsReport decodes a full-symbols TreeReport, validates symbol
// references, and resolves LocationRefName stacks into deterministic collapsed stacks.
func NormalizeTreeFullSymbolsReport(report *queryv1.TreeReport) (TreeFullSymbolsResult, error) {
	if report == nil || len(report.Tree) == 0 {
		return TreeFullSymbolsResult{}, nil
	}
	sym := report.Symbols
	if sym == nil {
		return TreeFullSymbolsResult{}, errors.New("tree-full-symbols response missing symbols")
	}

	tr, err := phlaremodel.UnmarshalTree[phlaremodel.LocationRefName, phlaremodel.LocationRefNameI](report.Tree)
	if err != nil {
		return TreeFullSymbolsResult{}, fmt.Errorf("unmarshal location-ref tree: %w", err)
	}

	lookupStr := func(idx int64) (string, error) {
		if idx < 0 || int(idx) >= len(sym.Strings) {
			return "", fmt.Errorf("string index %d out of bounds (len=%d)", idx, len(sym.Strings))
		}
		return sym.Strings[idx], nil
	}

	var (
		lines    []string
		visitErr error
	)
	tr.IterateStacks(func(_ phlaremodel.LocationRefName, self int64, stack []phlaremodel.LocationRefName) {
		if visitErr != nil || self <= 0 {
			return
		}
		// stack is leaf-to-root; reverse to root-to-leaf like Tree.WriteCollapsed.
		var frames []string
		for idx := len(stack) - 1; idx >= 0; idx-- {
			locID := stack[idx]
			if locID == 0 {
				if idx == len(stack)-1 {
					continue
				}
				visitErr = fmt.Errorf("unexpected sentinel location 0 at stack index %d", idx)
				return
			}
			if locID == phlaremodel.OtherLocationRef {
				frames = append(frames, "other")
				continue
			}
			if int(locID) < 0 || int(locID) >= len(sym.Locations) {
				visitErr = fmt.Errorf("location ID %d out of bounds (len=%d)", locID, len(sym.Locations))
				return
			}
			loc := sym.Locations[int(locID)]
			if loc.MappingId > 0 && int(loc.MappingId) >= len(sym.Mappings) {
				visitErr = fmt.Errorf("mapping ID %d out of bounds (len=%d)", loc.MappingId, len(sym.Mappings))
				return
			}
			if len(loc.Line) == 0 {
				frames = append(frames, "0x"+strconv.FormatUint(loc.Address, 16))
				continue
			}
			// Walk inline chain outer-to-inner (reverse of leaf-first pprof Location.Line).
			for l := len(loc.Line) - 1; l >= 0; l-- {
				line := loc.Line[l]
				if int(line.FunctionId) >= len(sym.Functions) {
					visitErr = fmt.Errorf("function ID %d out of bounds (len=%d)", line.FunctionId, len(sym.Functions))
					return
				}
				fn := sym.Functions[int(line.FunctionId)]
				fnName, sErr := lookupStr(fn.Name)
				if sErr != nil {
					visitErr = sErr
					return
				}
				fileName, sErr := lookupStr(fn.Filename)
				if sErr != nil {
					visitErr = sErr
					return
				}
				switch {
				case fileName != "" && line.Line > 0:
					frames = append(frames, fmt.Sprintf("%s (%s:%d)", fnName, fileName, line.Line))
				case fileName != "":
					frames = append(frames, fmt.Sprintf("%s (%s)", fnName, fileName))
				default:
					frames = append(frames, fnName)
				}
			}
		}
		lines = append(lines, fmt.Sprintf("%s %d", strings.Join(frames, ";"), self))
	})
	if visitErr != nil {
		return TreeFullSymbolsResult{}, visitErr
	}

	// Merge identical resolved collapsed stacks (e.g. distinct PCs on the same source line)
	// and sort deterministically.
	if len(lines) > 0 {
		merged := make(map[string]int64, len(lines))
		for _, entry := range lines {
			sep := strings.LastIndexByte(entry, ' ')
			val, _ := strconv.ParseInt(entry[sep+1:], 10, 64)
			merged[entry[:sep]] += val
		}
		lines = lines[:0]
		for stack, val := range merged {
			lines = append(lines, fmt.Sprintf("%s %d", stack, val))
		}
		slices.Sort(lines)
	}

	return TreeFullSymbolsResult{
		Total:           tr.Total(),
		StringsCount:    max(0, len(sym.Strings)-1),
		MappingsCount:   max(0, len(sym.Mappings)-1),
		LocationsCount:  max(0, len(sym.Locations)-1),
		FunctionsCount:  max(0, len(sym.Functions)-1),
		CollapsedStacks: lines,
	}, nil
}

// NormalizeHeatmapSpan buckets a HeatmapReport via heatmap.RangeHeatmap (matching QueryFrontend)
// and deterministically sorts series, slots, and span exemplars.
func NormalizeHeatmapSpan(report *queryv1.HeatmapReport, start, end, stepMs, limit int64) HeatmapSpanResult {
	if report == nil {
		return HeatmapSpanResult{Series: []HeatmapSeriesRecord{}}
	}
	bucketed := heatmap.RangeHeatmap(
		[]*queryv1.HeatmapReport{report},
		start,
		end,
		stepMs,
		typesv1.ExemplarType_EXEMPLAR_TYPE_SPAN,
	)
	if limit > 0 {
		bucketed = heatmap.TopSeries(bucketed, int(limit))
	}

	out := HeatmapSpanResult{
		SeriesCount: len(bucketed),
		Series:      make([]HeatmapSeriesRecord, 0, len(bucketed)),
	}
	for _, s := range bucketed {
		lbls := normalizeLabels(s.Labels)
		slots := make([]HeatmapSlotRecord, 0, len(s.Slots))
		for _, sl := range s.Slots {
			for _, c := range sl.Counts {
				out.TotalCount += int64(c)
			}
			slots = append(slots, HeatmapSlotRecord{
				Timestamp: sl.Timestamp,
				YMin:      slices.Clone(sl.YMin),
				Counts:    slices.Clone(sl.Counts),
				Exemplars: normalizeExemplars(sl.Exemplars),
			})
		}
		slices.SortFunc(slots, func(a, b HeatmapSlotRecord) int {
			return cmp.Compare(a.Timestamp, b.Timestamp)
		})
		out.Series = append(out.Series, HeatmapSeriesRecord{
			Labels: lbls,
			Slots:  slots,
		})
	}
	slices.SortFunc(out.Series, func(a, b HeatmapSeriesRecord) int {
		return cmp.Compare(formatLabels(a.Labels), formatLabels(b.Labels))
	})
	return out
}

// VerifyOrWriteTimeSeriesYAML compares actual against path (allowing tiny float64
// non-associativity differences from parallel dataset summation while checking timestamps,
// labels, and exemplars strictly) or writes path when update is true.
func VerifyOrWriteTimeSeriesYAML(path string, actual TimeSeriesResult, update bool) error {
	if update {
		return VerifyOrWriteGoldenYAML(path, actual, true)
	}
	rawExpected, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read golden file %s: %w", path, err)
	}
	var expected TimeSeriesResult
	if err := yaml.Unmarshal(rawExpected, &expected); err != nil {
		return fmt.Errorf("parse golden file %s: %w", path, err)
	}

	if expected.SeriesCount != actual.SeriesCount {
		return fmt.Errorf("%s: series_count mismatch: expected %d, got %d", path, expected.SeriesCount, actual.SeriesCount)
	}
	if expected.TotalPoints != actual.TotalPoints {
		return fmt.Errorf("%s: total_points mismatch: expected %d, got %d", path, expected.TotalPoints, actual.TotalPoints)
	}
	if len(expected.Series) != len(actual.Series) {
		return fmt.Errorf("%s: series length mismatch: expected %d, got %d", path, len(expected.Series), len(actual.Series))
	}
	for i := range expected.Series {
		if !slices.Equal(expected.Series[i].Labels, actual.Series[i].Labels) {
			return fmt.Errorf("%s: series[%d] labels mismatch: expected %v, got %v", path, i, expected.Series[i].Labels, actual.Series[i].Labels)
		}
		if len(expected.Series[i].Points) != len(actual.Series[i].Points) {
			return fmt.Errorf("%s: series[%d] points length mismatch: expected %d, got %d", path, i, len(expected.Series[i].Points), len(actual.Series[i].Points))
		}
		for j := range expected.Series[i].Points {
			ep := expected.Series[i].Points[j]
			ap := actual.Series[i].Points[j]
			if ep.Timestamp != ap.Timestamp {
				return fmt.Errorf("%s: series[%d].points[%d] timestamp mismatch: expected %d, got %d", path, i, j, ep.Timestamp, ap.Timestamp)
			}
			if !equalExemplars(ep.Exemplars, ap.Exemplars) {
				return fmt.Errorf("%s: series[%d].points[%d] exemplars mismatch: expected %+v, got %+v", path, i, j, ep.Exemplars, ap.Exemplars)
			}
			if ep.Value == 0 {
				if ap.Value != 0 {
					return fmt.Errorf("%s: series[%d].points[%d] value mismatch: expected 0, got %g", path, i, j, ap.Value)
				}
				continue
			}
			relDiff := math.Abs(ep.Value-ap.Value) / math.Max(math.Abs(ep.Value), math.Abs(ap.Value))
			if relDiff > timeSeriesRelativeTolerance {
				return fmt.Errorf("%s: series[%d].points[%d] value mismatch: expected %g, got %g (relDiff=%g)", path, i, j, ep.Value, ap.Value, relDiff)
			}
		}
	}
	return nil
}

func equalExemplars(a, b []ExemplarRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Timestamp != b[i].Timestamp ||
			a[i].Value != b[i].Value ||
			a[i].ProfileID != b[i].ProfileID ||
			a[i].SpanID != b[i].SpanID ||
			a[i].TraceID != b[i].TraceID ||
			!slices.Equal(a[i].Labels, b[i].Labels) {
			return false
		}
	}
	return true
}

// VerifyOrWriteGoldenYAML marshals actual to YAML and either writes it to path (when update is true)
// or verifies byte-for-byte equality after round-tripping expected YAML from path.
func VerifyOrWriteGoldenYAML[T any](path string, actual T, update bool) error {
	actualBytes, err := encodeGoldenYAML(actual)
	if err != nil {
		return fmt.Errorf("encode actual YAML: %w", err)
	}

	if update {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return fmt.Errorf("mkdir golden dir: %w", err)
		}
		if err := os.WriteFile(path, actualBytes, 0644); err != nil {
			return fmt.Errorf("write golden file %s: %w", path, err)
		}
		return nil
	}

	rawExpected, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read golden file %s: %w", path, err)
	}
	var expected T
	if err := yaml.Unmarshal(rawExpected, &expected); err != nil {
		return fmt.Errorf("parse golden file %s: %w", path, err)
	}
	expectedBytes, err := encodeGoldenYAML(expected)
	if err != nil {
		return fmt.Errorf("encode expected YAML: %w", err)
	}

	if !bytes.Equal(expectedBytes, actualBytes) {
		return fmt.Errorf(
			"golden mismatch for %s:\n--- expected (%d bytes) ---\n%s\n--- actual (%d bytes) ---\n%s",
			path,
			len(expectedBytes), truncateForDiff(string(expectedBytes), maxDiffPreviewBytes),
			len(actualBytes), truncateForDiff(string(actualBytes), maxDiffPreviewBytes),
		)
	}
	return nil
}

func encodeGoldenYAML[T any](v T) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func truncateForDiff(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "\n... (truncated)"
}
