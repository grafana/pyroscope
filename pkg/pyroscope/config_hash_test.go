package pyroscope

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestRegisterConfigHash(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	registerConfigHash(reg, "0a1b2c")

	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP pyroscope_config_hash Hash of the currently active config file.
# TYPE pyroscope_config_hash gauge
pyroscope_config_hash{sha256="0a1b2c"} 1
`), "pyroscope_config_hash"))
}

func TestRegisterConfigHash_WithoutConfigFile(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	registerConfigHash(reg, "")

	count, err := testutil.GatherAndCount(reg, "pyroscope_config_hash")
	require.NoError(t, err)
	require.Equal(t, 0, count)
}

func TestConfigSetConfigFileHash(t *testing.T) {
	var c Config
	c.SetConfigFileHash("0a1b2c")
	require.Equal(t, "0a1b2c", c.ConfigFileHash)
}
