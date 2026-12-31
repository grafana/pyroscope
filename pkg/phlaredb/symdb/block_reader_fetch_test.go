package symdb

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type mockFetchable struct {
	fetchFn  func() error
	released int
}

func (m *mockFetchable) fetch(context.Context) error { return m.fetchFn() }

func (m *mockFetchable) release() { m.released++ }

func Test_fetchTx_recovers_panic(t *testing.T) {
	ok := &mockFetchable{fetchFn: func() error { return nil }}
	broken := &mockFetchable{fetchFn: func() error { panic("boom") }}

	var tx fetchTx
	tx.append(ok)
	tx.append(broken)
	require.ErrorContains(t, tx.fetch(context.Background()), "boom")

	// Only the objects that have been fetched are released.
	require.Equal(t, 1, ok.released)
	require.Zero(t, broken.released)
}
