package cfg

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
)

type testCfg struct {
	v int
}

func (cfg *testCfg) RegisterFlags(f *flag.FlagSet) {
	cfg.v++
}

func (cfg *testCfg) Clone() flagext.Registerer {
	return func(cfg testCfg) flagext.Registerer {
		return &cfg
	}(*cfg)
}

func TestYAMLFlagDoesNotMutate(t *testing.T) {
	cfg := &testCfg{}
	err := YAMLFlag(nil, "something")(cfg)
	require.Nil(t, err)
	require.Equal(t, 0, cfg.v)

	cfg.RegisterFlags(nil)
	require.Equal(t, 1, cfg.v)
}

type hashedCfg struct {
	Server struct {
		Port int `yaml:"port"`
	} `yaml:"server"`
	hash string
}

func (c *hashedCfg) RegisterFlags(*flag.FlagSet) {}

func (c *hashedCfg) Clone() flagext.Registerer {
	cp := *c
	return &cp
}

func (c *hashedCfg) SetConfigFileHash(hash string) { c.hash = hash }

func TestYAMLSetsTheHashOfTheConfigFile(t *testing.T) {
	content := "server:\n  port: ${PORT}\n"
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	t.Setenv("PORT", "4040")

	c := &hashedCfg{}
	require.NoError(t, YAML(path, true)(c))

	require.Equal(t, 4040, c.Server.Port)
	sum := sha256.Sum256([]byte(content))
	require.Equal(t, hex.EncodeToString(sum[:]), c.hash, "the hash is the one of the file on disk, before the expansion")
}
