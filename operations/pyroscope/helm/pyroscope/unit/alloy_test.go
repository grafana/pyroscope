//go:build helm_unit

package unit

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestAlloyScrapeProfileTypes(t *testing.T) {
	helm, err := exec.LookPath("helm")
	require.NoError(t, err, "helm must be installed to run helm_unit tests")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, helm, "template", "unit", "..", "--show-only", "templates/configmap-alloy.yaml")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	require.NoError(t, err, "helm template: %s", stderr.String())

	var configMap struct {
		Data map[string]string `yaml:"data"`
	}
	require.NoError(t, yaml.Unmarshal(output, &configMap))
	config := configMap.Data["config.alloy"]

	// Maps the annotation prefix to the block name in profiling_config.
	profileTypes := map[string]string{
		"memory":             "memory",
		"cpu":                "process_cpu",
		"goroutine":          "goroutine",
		"block":              "block",
		"mutex":              "mutex",
		"fgprof":             "fgprof",
		"godeltaprof_memory": "godeltaprof_memory",
		"godeltaprof_block":  "godeltaprof_block",
		"godeltaprof_mutex":  "godeltaprof_mutex",
	}

	scrapes := regexp.MustCompile(`(?ms)^pyroscope\.scrape "pyroscope_scrape_(\w+)" \{$(.*?)^\}$`).FindAllStringSubmatch(config, -1)
	require.Len(t, scrapes, len(profileTypes))
	profiles := regexp.MustCompile(`profile\.(\w+) \{\s+enabled = (true|false)`)
	for _, scrape := range scrapes {
		name, body := scrape[1], scrape[2]
		require.Contains(t, profileTypes, name)
		require.Contains(t, config, fmt.Sprintf("__meta_kubernetes_pod_annotation_profiles_grafana_com_%s_scrape", name))

		// Each scrape job must collect its own profile type only.
		var enabled []string
		matches := profiles.FindAllStringSubmatch(body, -1)
		require.Len(t, matches, len(profileTypes))
		for _, match := range matches {
			if match[2] == "true" {
				enabled = append(enabled, match[1])
			}
		}
		require.Equal(t, []string{profileTypes[name]}, enabled)
	}
}
