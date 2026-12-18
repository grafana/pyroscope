package readpath

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQueryTreePGORolloutFlag(t *testing.T) {
	var cfg Config
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlags(flags)
	require.False(t, cfg.QueryTreePGOEnabled, "old backends must remain safe by default")
	require.NoError(t, flags.Parse([]string{"-querier.query-tree-pgo-enabled=true"}))
	require.True(t, cfg.QueryTreePGOEnabled)
	require.False(t, cfg.QueryTreeEnabled, "the PGO gate must not enable the main tree flag")
}
