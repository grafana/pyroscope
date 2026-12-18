//go:build examples

package examples

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizedSpanID(t *testing.T) {
	for _, id := range []string{"0123456789abcdef", "0123456789ABCDEF", "ASNFZ4mrze8="} {
		got, err := normalizedSpanID(id)
		require.NoError(t, err)
		require.Equal(t, "0123456789abcdef", got)
	}
	for _, id := range []string{"", "abcd", "not-an-id", "AAAAAAAAAAAAAAAAAAAAAA=="} {
		_, err := normalizedSpanID(id)
		require.Error(t, err)
	}
}

func TestTraceProfileIDs(t *testing.T) {
	var tr tempoTrace
	require.NoError(t, json.Unmarshal([]byte(`{"batches":[{"scopeSpans":[{"spans":[
  {"name":"GET /","spanId":"1111111111111111"},
  {"name":"processing","spanId":"ASNFZ4mrze8="},
  {"name":"processing","spanId":"invalid"},
  {"name":"sdk span","spanId":"2222222222222222","attributes":[{"key":"pyroscope.profile.id","value":{"stringValue":"sdk-profile"}}]}
 ]}]}]}`), &tr))
	require.Equal(t, []string{"0123456789abcdef"}, traceProfileIDs(tr, true))
	require.Equal(t, []string{"sdk-profile"}, traceProfileIDs(tr, false))
}

func TestEBPFComposeProfiles(t *testing.T) {
	otel := &env{dir: "tracing/ebpf", path: "tracing/ebpf/docker-compose.yml", profile: "otel"}
	alloy := &env{dir: otel.dir, path: otel.path, profile: "alloy"}
	require.NotEqual(t, otel.projectName(), alloy.projectName())
	require.True(t, otel.isEBPF())
	for _, e := range []*env{otel, alloy} {
		args := e.newCmd(context.Background(), "up", "--detach").Args
		require.Contains(t, args, "--profile")
		require.Contains(t, args, e.profile)
		prepared := e.prepareCompose(t)
		require.Equal(t, e.profile, prepared.profile)
		require.Equal(t, e.projectName(), prepared.projectName())
	}
}
