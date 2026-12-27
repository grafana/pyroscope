package cli

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	blockbench "github.com/grafana/pyroscope/v2/tools/blockbench/bench"
)

func TestBlockBenchBenchmarkOutput(t *testing.T) {
	var out bytes.Buffer
	err := renderBlockBenchSuite(&out, &blockbench.SuiteResult{
		BlockID: "example", Results: []blockbench.CaseResult{{
			Name: "cpu tree", QueryType: "tree", Iterations: 3,
			Mean: 1234 * time.Nanosecond, AllocBytesOp: 512, AllocsPerOp: 4,
			RequestsPerOp: 2, RangeBytesOp: 4096, ReadBytesOp: 4096,
		}},
	}, blockBenchOutputBench)
	require.NoError(t, err)
	require.Contains(t, out.String(), "BenchmarkBlock/cpu_tree/tree-")
	require.Contains(t, out.String(), "\t3\t1234 ns/op\t512 B/op\t4 allocs/op\t2.00 requests/op")
	require.Contains(t, out.String(), "PASS\n")
}
