package blockbench_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	blockbench "github.com/grafana/pyroscope/v2/tools/blockbench/bench"
)

// Checked-in samples run without network simulation or external production data.
func TestSampleManifests(t *testing.T) {
	manifests, err := filepath.Glob(filepath.Join("..", "..", "..", "pkg", "querybackend", "testdata", "samples", "*", "queries.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, manifest := range manifests {
		t.Run(filepath.Base(filepath.Dir(manifest)), func(t *testing.T) {
			result, err := blockbench.RunManifest(context.Background(), manifest, "", blockbench.RunOptions{VerifyGolden: true})
			require.NoError(t, err)
			require.Len(t, result.Results, len(blockbench.AllQueryTypes))
			for _, r := range result.Results {
				require.Equal(t, blockbench.GoldenStatusVerified, r.GoldenStatus)
			}
		})
	}
}
