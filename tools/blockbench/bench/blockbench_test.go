package blockbench_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.yaml.in/yaml/v3"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/grafana/pyroscope/v2/pkg/block/metadata"
	blockbench "github.com/grafana/pyroscope/v2/tools/blockbench/bench"
)

func sampleBlockPath(t *testing.T, id string) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "pkg", "querybackend", "testdata", "samples", id, "block.bin")
	abs, err := filepath.Abs(p)
	require.NoError(t, err)
	return abs
}

func TestOpenBlockEnvRejectsNonLocalObjectPath(t *testing.T) {
	root := t.TempDir()
	var footer bytes.Buffer
	require.NoError(t, metadata.Encode(&footer, &metastorev1.BlockMeta{Id: "../../../../invalid"}))
	blockPath := filepath.Join(t.TempDir(), "block.bin")
	require.NoError(t, os.WriteFile(blockPath, footer.Bytes(), 0600))

	_, err := blockbench.OpenBlockEnv(blockPath, root, blockbench.NetworkModel{})
	require.ErrorContains(t, err, "invalid block object path")
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestOpenBlockEnvAndManifestGoldenFlow(t *testing.T) {
	t.Parallel()

	// Find a sample block that also contains span exemplars so all 5 query types
	// produce non-empty golden outputs.
	sampleIDs := []string{
		"01JKT2S01VXGG0YS6TG8QC2JWD",
		"01JKT2XEGT4VA4HHR0EC8668MM",
		"01JKT2XEGT9M0S3P8Y8Q3E7SQ2",
		"01JKT3DJRETWN25NKEFZNEP1V0",
		"01JKT426996H1XWCX1M1ZQFRJ6",
		"01JKT4333784C9PCQ6VM8VNAWC",
	}
	blockPath := sampleBlockPath(t, sampleIDs[0])
	for _, id := range sampleIDs {
		cand := sampleBlockPath(t, id)
		root := t.TempDir()
		env, err := blockbench.OpenBlockEnv(cand, root, blockbench.NetworkModel{})
		require.NoError(t, err)
		tc := blockbench.QueryCase{
			Name:          "probe_heatmap",
			LabelSelector: "{}",
			QueryType:     blockbench.QueryTypeHeatmapSpan,
			Step:          15,
		}
		req, err := env.BuildInvokeRequest(tc)
		require.NoError(t, err)
		resp, err := env.Reader.Invoke(context.Background(), req)
		require.NoError(t, env.Close())
		entries, readErr := os.ReadDir(root)
		require.NoError(t, readErr)
		require.Empty(t, entries)
		require.NoError(t, err)
		if len(resp.Reports) == 1 && len(resp.Reports[0].GetHeatmap().GetHeatmapSeries()) > 0 {
			blockPath = cand
			break
		}
	}

	dir := t.TempDir()

	manifest := blockbench.Manifest{
		Block: blockPath,
		Queries: []blockbench.QueryCase{
			{
				Name:          "all_tree",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTree,
				MaxNodes:      256,
				ExpectedFile:  "expected/all_tree.yaml",
			},
			{
				Name:          "all_tree_full_symbols",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTreeFullSymbols,
				MaxNodes:      256,
				ExpectedFile:  "expected/all_tree_full_symbols.yaml",
			},
			{
				Name:          "all_timeseries",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTimeSeries,
				Step:          60,
				GroupBy:       []string{"service_name"},
				ExpectedFile:  "expected/all_timeseries.yaml",
			},
			{
				Name:          "all_timeseries_individual",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTimeSeriesIndividual,
				Step:          60,
				GroupBy:       []string{"service_name"},
				ExpectedFile:  "expected/all_timeseries_individual.yaml",
			},
			{
				Name:          "all_heatmap_span",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeHeatmapSpan,
				Step:          15,
				GroupBy:       []string{"service_name"},
				ExpectedFile:  "expected/all_heatmap_span.yaml",
			},
		},
	}

	rawManifest, err := yaml.Marshal(manifest)
	require.NoError(t, err)
	manifestPath := filepath.Join(dir, "queries.yaml")
	require.NoError(t, os.WriteFile(manifestPath, rawManifest, 0644))

	// 1. Generate golden files (UpdateGolden=true, Iterations=0).
	updated, err := blockbench.RunManifest(context.Background(), manifestPath, "", blockbench.RunOptions{
		UpdateGolden: true,
	})
	require.NoError(t, err)
	require.Len(t, updated.Results, 5)
	for _, r := range updated.Results {
		require.Equal(t, blockbench.GoldenStatusUpdated, r.GoldenStatus)
	}
	for _, tc := range manifest.Queries {
		require.FileExists(t, filepath.Join(dir, tc.ExpectedFile))
	}

	// Confirm tree-full-symbols, timeseries-individual, and heatmap-span produced rich golden payloads.
	var fullSymGolden blockbench.TreeFullSymbolsResult
	rawFullSym, err := os.ReadFile(filepath.Join(dir, "expected", "all_tree_full_symbols.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(rawFullSym, &fullSymGolden))
	require.Greater(t, fullSymGolden.Total, int64(0))
	require.NotEmpty(t, fullSymGolden.CollapsedStacks)
	require.Greater(t, fullSymGolden.FunctionsCount, 0)

	var indivGolden blockbench.TimeSeriesResult
	rawIndiv, err := os.ReadFile(filepath.Join(dir, "expected", "all_timeseries_individual.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(rawIndiv, &indivGolden))
	require.Greater(t, indivGolden.SeriesCount, 0)
	hasExemplar := false
	for _, s := range indivGolden.Series {
		for _, pt := range s.Points {
			if len(pt.Exemplars) > 0 && pt.Exemplars[0].ProfileID != "" {
				hasExemplar = true
			}
		}
	}
	require.True(t, hasExemplar, "expected non-empty profile ID exemplar in timeseries-individual golden")

	var heatmapGolden blockbench.HeatmapSpanResult
	rawHeatmap, err := os.ReadFile(filepath.Join(dir, "expected", "all_heatmap_span.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(rawHeatmap, &heatmapGolden))
	require.Greater(t, heatmapGolden.TotalCount, int64(0))
	require.NotEmpty(t, heatmapGolden.Series)

	// 2. Verify golden files + run timed iterations with simulated latency and filter.
	verified, err := blockbench.RunManifest(context.Background(), manifestPath, "", blockbench.RunOptions{
		Latency:      time.Millisecond,
		BandwidthBps: blockbench.DefaultStreamBandwidthBps,
		Iterations:   2,
		Warmup:       1,
		VerifyGolden: true,
	})
	require.NoError(t, err)
	require.Equal(t, blockbench.DefaultStreamBandwidthBps, verified.BandwidthBps)
	require.Len(t, verified.Results, 5)
	for _, r := range verified.Results {
		require.Equal(t, blockbench.GoldenStatusVerified, r.GoldenStatus)
		require.Equal(t, 2, r.Iterations)
		require.Len(t, r.Durations, 2)
		require.Greater(t, r.RequestsPerOp, 0.0)
		require.Greater(t, r.RangeBytesOp, 0.0)
		require.Greater(t, r.ReadBytesOp, 0.0)
		require.GreaterOrEqual(t, r.Median, time.Millisecond)
	}

	// 3. Filter selects subset of cases, and "timeseries-indivdual" alias works.
	aliasManifest := blockbench.Manifest{
		Block: blockPath,
		Queries: []blockbench.QueryCase{{
			Name:          "alias_indiv",
			LabelSelector: "{}",
			QueryType:     "timeseries-indivdual",
			Step:          60,
			GroupBy:       []string{"service_name"},
			ExpectedFile:  "expected/all_timeseries_individual.yaml",
		}},
	}
	rawAlias, err := yaml.Marshal(aliasManifest)
	require.NoError(t, err)
	aliasPath := filepath.Join(dir, "alias.yaml")
	require.NoError(t, os.WriteFile(aliasPath, rawAlias, 0644))
	aliasRes, err := blockbench.RunManifest(context.Background(), aliasPath, "", blockbench.RunOptions{
		Iterations:   1,
		VerifyGolden: true,
	})
	require.NoError(t, err)
	require.Len(t, aliasRes.Results, 1)
	require.Equal(t, blockbench.QueryTypeTimeSeriesIndividual, aliasRes.Results[0].QueryType)

	filtered, err := blockbench.RunManifest(context.Background(), manifestPath, "", blockbench.RunOptions{
		Iterations:   1,
		Filter:       "^all_tree$",
		VerifyGolden: true,
	})
	require.NoError(t, err)
	require.Len(t, filtered.Results, 1)
	require.Equal(t, "all_tree", filtered.Results[0].Name)

	// 4. Corrupting expected file causes verification failure.
	badTree := blockbench.TreeResult{Total: 999999999, CollapsedStacks: []string{"bogus 1"}}
	require.NoError(t, blockbench.VerifyOrWriteGoldenYAML(filepath.Join(dir, "expected", "all_tree.yaml"), badTree, true))
	_, err = blockbench.RunManifest(context.Background(), manifestPath, "", blockbench.RunOptions{
		VerifyGolden: true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "golden mismatch")
}

func TestParseAndFormatBandwidth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input   string
		want    int64
		wantErr bool
	}{
		{input: "", want: 0},
		{input: "0", want: 0},
		{input: "unlimited", want: 0},
		{input: "none", want: 0},
		{input: "500Mbps", want: 62_500_000},
		{input: "500Mbit", want: 62_500_000},
		{input: "500Mbit/s", want: 62_500_000},
		{input: "1Gbps", want: 125_000_000},
		{input: "62.5MB/s", want: 62_500_000},
		{input: "64MiB/s", want: 64 * 1024 * 1024},
		{input: "100KiB/s", want: 100 * 1024},
		{input: "-10Mbps", wantErr: true},
		{input: "500foobars", wantErr: true},
		{input: "abc", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, err := blockbench.ParseBandwidth(tc.input)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	require.Equal(t, "unlimited", blockbench.FormatBandwidth(0))
	require.Equal(t, "500 Mbps (62.5 MB/s)", blockbench.FormatBandwidth(blockbench.DefaultStreamBandwidthBps))
}

func TestNetworkBucketPacesExactLengthRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		mem := objstore.NewInMemBucket()
		require.NoError(t, mem.Upload(ctx, "blob", bytes.NewReader(make([]byte, 100))))
		bkt := blockbench.NewNetworkBucket(mem, blockbench.NetworkModel{BandwidthBps: 200_000})
		rc, err := bkt.GetRange(ctx, "blob", 0, 100)
		require.NoError(t, err)
		defer rc.Close()

		start := time.Now()
		_, err = io.ReadFull(rc, make([]byte, 100))
		require.NoError(t, err)
		require.Equal(t, 500*time.Microsecond, time.Since(start))
	})
}

func TestNetworkBucketPacingAndCancel(t *testing.T) {
	t.Parallel()

	mem := objstore.NewInMemBucket()
	payload := bytes.Repeat([]byte("a"), 1<<20) // 1 MiB
	require.NoError(t, mem.Upload(context.Background(), "blob", bytes.NewReader(payload)))

	// 10 MB/s => 1 MiB (~1.048 MB) takes ~104.8ms, plus 10ms TTFB floor => ~114.8ms.
	bkt := blockbench.NewNetworkBucket(mem, blockbench.NetworkModel{
		Latency:      10 * time.Millisecond,
		BandwidthBps: 10_000_000,
	})

	start := time.Now()
	rc, err := bkt.GetRange(context.Background(), "blob", 0, int64(len(payload)))
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	elapsed := time.Since(start)

	require.Len(t, data, len(payload))
	require.Equal(t, int64(1), bkt.Requests())
	require.Equal(t, int64(len(payload)), bkt.RangeBytes())
	require.Equal(t, int64(len(payload)), bkt.ReadBytes())
	require.GreaterOrEqual(t, elapsed, 95*time.Millisecond)

	// Verify context cancellation interrupts stream pacing promptly.
	slowBkt := blockbench.NewNetworkBucket(mem, blockbench.NetworkModel{
		BandwidthBps: 100_000, // 100 KB/s => 1 MiB would take ~10.5s
	})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	cancelStart := time.Now()
	rc2, err := slowBkt.GetRange(ctx, "blob", 0, int64(len(payload)))
	require.NoError(t, err)
	_, err = io.ReadAll(rc2)
	_ = rc2.Close()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(cancelStart), time.Second)
}
