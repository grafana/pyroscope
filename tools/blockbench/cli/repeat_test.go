package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBenchmarkSamplesAndRuns(t *testing.T) {
	var out bytes.Buffer
	p := parseBlockBenchArgs(t, "--block", testSampleBlock(t), "--query-type=tree", "--count=3", "--benchruns=2", "--warmup=0", "--latency=0s", "--bandwidth=0")
	require.NoError(t, runBlockBench(withOutput(context.Background(), &out), p))
	var lines []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "BenchmarkBlock/") {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 3)
	for _, line := range lines {
		require.Contains(t, line, "\t2\t")
	}
}
