package pyroscope

import (
	"github.com/prometheus/client_golang/prometheus"
)

// SetConfigFileHash implements cfg.ConfigFileHashSetter.
func (c *Config) SetConfigFileHash(hash string) {
	c.ConfigFileHash = hash
}

// registerConfigHash exposes the hash of the config file that the process
// loaded, so that a configuration management tool can tell whether a running
// process uses the file on disk. The metric has the name pattern of
// pyroscope_runtime_config_hash, and the contract of cortex_config_hash in
// Mimir. Without a config file, the metric is not registered.
func registerConfigHash(reg prometheus.Registerer, hash string) {
	if hash == "" {
		return
	}
	configHash := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pyroscope_config_hash",
		Help: "Hash of the currently active config file.",
	}, []string{"sha256"})
	configHash.WithLabelValues(hash).Set(1)
	reg.MustRegister(configHash)
}
