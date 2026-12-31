package querier

import (
	"context"
	"testing"

	"github.com/grafana/dskit/ring"
	"github.com/stretchr/testify/require"

	ingestv1 "github.com/grafana/pyroscope/api/gen/proto/go/ingester/v1"
)

func Test_forGivenPlan_recovers_panic(t *testing.T) {
	_, err := forGivenPlan(
		context.Background(),
		map[string]*blockPlanEntry{"replica-a": {BlockHints: &ingestv1.BlockHints{}}},
		func(addr string) (string, error) { return addr, nil },
		ring.ReplicationSet{Instances: []ring.InstanceDesc{{Addr: "replica-a"}}},
		func(context.Context, string, *ingestv1.Hints) (string, error) { panic("boom") },
	)
	require.ErrorContains(t, err, "boom")
}
