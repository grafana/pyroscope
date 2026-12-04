package cli

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunWithoutArgumentsShowsExamples(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, Run(withOutput(context.Background(), &buf), nil))
	require.Contains(t, buf.String(), "Examples")
	require.Contains(t, buf.String(), "go run ./tools/blockbench/")
	require.Contains(t, buf.String(), "--help")
}
