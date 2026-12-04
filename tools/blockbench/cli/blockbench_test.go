package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/alecthomas/kingpin/v2"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	blockbench "github.com/grafana/pyroscope/v2/tools/blockbench/bench"
)

func testSampleBlock(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "pkg", "querybackend", "testdata", "samples", "01JKT2S01VXGG0YS6TG8QC2JWD", "block.bin")
	abs, err := filepath.Abs(p)
	require.NoError(t, err)
	return abs
}

func parseBlockBenchArgs(t *testing.T, args ...string) *blockBenchParams {
	t.Helper()
	app := kingpin.New("profilecli", "test")
	cmd := app.Command("blockbench", "test")
	p := addBlockBenchParams(cmd)
	_, err := app.Parse(append([]string{"blockbench"}, args...))
	require.NoError(t, err)
	return p
}

func TestBlockBenchCLI_ManifestUpdateVerifyAndOutputs(t *testing.T) {
	t.Parallel()

	blockPath := testSampleBlock(t)
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "queries.yaml")

	manifest := blockbench.Manifest{
		Block: blockPath,
		Queries: []blockbench.QueryCase{
			{
				Name:          "sample_tree",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTree,
				MaxNodes:      128,
				ExpectedFile:  "expected/sample_tree.yaml",
			},
			{
				Name:          "sample_tree_full_symbols",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTreeFullSymbols,
				MaxNodes:      128,
				ExpectedFile:  "expected/sample_tree_full_symbols.yaml",
			},
			{
				Name:          "sample_series",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTimeSeries,
				Step:          60,
				GroupBy:       []string{"service_name"},
				ExpectedFile:  "expected/sample_series.yaml",
			},
			{
				Name:          "sample_series_individual",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeTimeSeriesIndividual,
				Step:          60,
				GroupBy:       []string{"service_name"},
				ExpectedFile:  "expected/sample_series_individual.yaml",
			},
			{
				Name:          "sample_heatmap_span",
				LabelSelector: "{}",
				QueryType:     blockbench.QueryTypeHeatmapSpan,
				Step:          15,
				GroupBy:       []string{"service_name"},
				ExpectedFile:  "expected/sample_heatmap_span.yaml",
			},
		},
	}
	raw, err := yaml.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath, raw, 0644))

	// Update golden files via CLI.
	var updateOut bytes.Buffer
	updateCtx := withOutput(context.Background(), &updateOut)
	updateParams := parseBlockBenchArgs(t, manifestPath, "--update-golden", "--benchruns=0", "--latency=0s", "--bandwidth=0")
	require.NoError(t, runBlockBench(updateCtx, updateParams))
	require.Contains(t, updateOut.String(), "updated")

	// Verify + JSON output via CLI.
	var jsonOut bytes.Buffer
	jsonCtx := withOutput(context.Background(), &jsonOut)
	verifyParams := parseBlockBenchArgs(t, manifestPath, "--count=1", "--warmup=0", "--latency=0s", "--bandwidth=0", "-o", "json")
	require.NoError(t, runBlockBench(jsonCtx, verifyParams))

	var suite blockbench.SuiteResult
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &suite))
	require.Len(t, suite.Results, 5)
	for _, r := range suite.Results {
		require.Equal(t, blockbench.GoldenStatusVerified, r.GoldenStatus)
		require.Equal(t, 1, r.Iterations)
	}

	// Ad-hoc --block mode without a manifest for each query type.
	for _, qt := range blockbench.AllQueryTypes {
		var tableOut bytes.Buffer
		tableCtx := withOutput(context.Background(), &tableOut)
		adhocParams := parseBlockBenchArgs(t, "--block", blockPath, "--query", "{}", "--query-type", qt, "--count=1", "--warmup=0", "--latency=0s", "--bandwidth=0", "--output=table")
		require.NoError(t, runBlockBench(tableCtx, adhocParams))
		require.Contains(t, tableOut.String(), "Block:")
		require.Contains(t, tableOut.String(), qt)
	}
}
