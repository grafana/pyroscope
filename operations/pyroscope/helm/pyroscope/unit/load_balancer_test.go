//go:build helm_unit

package unit

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestServiceLoadBalancerIP(t *testing.T) {
	helm, err := exec.LookPath("helm")
	require.NoError(t, err, "helm must be installed to run helm_unit tests")

	for _, tt := range []struct {
		name string
		args []string
		// want maps the name of each Service with a load balancer IP to that IP.
		want map[string]string
	}{
		{
			name: "unset by default",
			args: []string{"--set", "pyroscope.service.type=LoadBalancer"},
		},
		{
			name: "ignored for other service types",
			args: []string{"--set", "pyroscope.service.loadBalancerIP=192.0.2.10"},
		},
		{
			name: "single binary",
			args: []string{
				"--set", "pyroscope.service.type=LoadBalancer",
				"--set", "pyroscope.service.loadBalancerIP=192.0.2.10",
			},
			want: map[string]string{"unit-pyroscope": "192.0.2.10"},
		},
		{
			name: "IPv6",
			args: []string{
				"--set", "pyroscope.service.type=LoadBalancer",
				"--set", "pyroscope.service.loadBalancerIP=2001:db8::",
			},
			want: map[string]string{"unit-pyroscope": "2001:db8::"},
		},
		{
			name: "single microservices component",
			args: []string{
				"--set", "architecture.microservices.enabled=true",
				"--set", "pyroscope.components.query-frontend.service.type=LoadBalancer",
				"--set", "pyroscope.components.query-frontend.service.loadBalancerIP=192.0.2.10",
			},
			want: map[string]string{"unit-pyroscope-query-frontend": "192.0.2.10"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := append([]string{"template", "unit", "..", "--show-only", "templates/services.yaml"}, tt.args...)
			cmd := exec.CommandContext(ctx, helm, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			require.NoError(t, err, "helm template: %s", stderr.String())

			got := map[string]string{}
			decoder := yaml.NewDecoder(bytes.NewReader(output))
			for {
				var doc struct {
					Kind     string `yaml:"kind"`
					Metadata struct {
						Name string `yaml:"name"`
					} `yaml:"metadata"`
					Spec struct {
						LoadBalancerIP string `yaml:"loadBalancerIP"`
					} `yaml:"spec"`
				}
				err := decoder.Decode(&doc)
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				if doc.Kind != "Service" || doc.Spec.LoadBalancerIP == "" {
					continue
				}
				require.False(t, strings.HasSuffix(doc.Metadata.Name, "-headless"))
				got[doc.Metadata.Name] = doc.Spec.LoadBalancerIP
			}
			if tt.want == nil {
				require.Empty(t, got)
				return
			}
			require.Equal(t, tt.want, got)
		})
	}
}
