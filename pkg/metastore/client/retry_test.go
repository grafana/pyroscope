package metastoreclient

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/pyroscope/v2/pkg/metastore/raftnode/raftnodepb"
	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockdiscovery"
)

func TestRetryLeaderSelection(t *testing.T) {
	const failedID = "metastore-10"
	const otherID = "metastore-1"
	hint, err := status.New(codes.Unavailable, "not leader").WithDetails(&raftnodepb.RaftNode{Id: "metastore-2:9099"})
	require.NoError(t, err)
	unavailable := status.Error(codes.Unavailable, "unavailable")

	for _, tc := range []struct {
		name    string
		err     error
		single  bool
		changed bool
	}{
		{name: "avoid failed server", err: unavailable},
		{name: "only server", err: unavailable, single: true},
		{name: "late failure", err: unavailable, changed: true},
		{name: "late hint with overlapping IDs", err: hint.Err(), changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := mockdiscovery.NewMockDiscovery(t)
			d.On("Rediscover").Return()
			failed, other := &client{}, &client{}
			other.srv.Raft.ID = otherID + ":9099"
			failed.srv.Raft.ID = failedID + ":9099"
			c := &Client{logger: log.NewNopLogger(), discovery: d, servers: map[raft.ServerID]*client{failedID: failed}}
			want := failed
			if !tc.single {
				c.servers[otherID] = other
				want = other
			}
			if tc.changed {
				c.servers["metastore-2"] = &client{}
				c.servers["metastore-2"].srv.Raft.ID = "metastore-2:9099"
			}
			c.leader = failedID
			attempts := 0
			_, err := invoke(t.Context(), c, func(_ context.Context, it instance) (*struct{}, error) {
				attempts++
				if attempts == 1 {
					require.Same(t, failed, it)
					if tc.changed {
						// Another RPC learned the leader while this request was in flight.
						c.leader = otherID
					}
					return nil, tc.err
				}
				require.Equal(t, want.srv.Raft.ID, it.(*client).srv.Raft.ID)
				return &struct{}{}, nil
			})
			require.NoError(t, err)
			require.Equal(t, 2, attempts)
			if tc.changed && tc.err == unavailable {
				// Random fallback can pick the learned leader by chance.
				for range 32 {
					require.Same(t, other, c.selectInstance(failed))
				}
			}
		})
	}
}

func TestInvalidArgumentKeepsLeader(t *testing.T) {
	c := &Client{
		logger:  log.NewNopLogger(),
		leader:  "a",
		servers: map[raft.ServerID]*client{"a": {}, "b": {}},
	}
	invalid := status.Error(codes.InvalidArgument, "invalid request")
	_, err := invoke(t.Context(), c, func(context.Context, instance) (*struct{}, error) {
		return nil, invalid
	})
	require.ErrorIs(t, err, invalid)
	require.Equal(t, raft.ServerID("a"), c.leader)
}

func TestRetryCallerContext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"cancel", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := mockdiscovery.NewMockDiscovery(t)
				d.On("Rediscover").Maybe().Return()
				c := &Client{
					logger:    log.NewNopLogger(),
					discovery: d,
					leader:    "a",
					servers:   map[raft.ServerID]*client{"a": {}, "b": {}, "c": {}},
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				attempts := 0
				_, err := invoke(ctx, c, func(ctx context.Context, _ instance) (*struct{}, error) {
					attempts++
					if tc.wantErr == context.Canceled {
						cancel()
					}
					<-ctx.Done()
					return nil, status.FromContextError(ctx.Err()).Err()
				})
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, 1, attempts)
				d.AssertNumberOfCalls(t, "Rediscover", 0)
				require.Equal(t, raft.ServerID("a"), c.leader)
			})
		})
	}
}

func TestRetryCancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := mockdiscovery.NewMockDiscovery(t)
		d.On("Rediscover").Maybe().Return()
		c := &Client{
			logger:    log.NewNopLogger(),
			discovery: d,
			leader:    "a",
			servers:   map[raft.ServerID]*client{"a": {}},
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := invoke(ctx, c, func(context.Context, instance) (*struct{}, error) {
			// The first backoff lasts at least 10ms.
			time.AfterFunc(time.Millisecond, cancel)
			return nil, status.Error(codes.Unavailable, "unavailable")
		})
		require.ErrorIs(t, err, context.Canceled)
		d.AssertNumberOfCalls(t, "Rediscover", 0)
	})
}

func TestRetryClientDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{
			logger:    log.NewNopLogger(),
			discovery: mockdiscovery.NewMockDiscovery(t),
			leader:    "a",
			servers:   map[raft.ServerID]*client{"a": {}, "b": {}},
		}
		_, err := invoke(t.Context(), c, func(ctx context.Context, _ instance) (*struct{}, error) {
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, t.Context().Err())
		require.Equal(t, raft.ServerID("b"), c.leader)
	})
}
