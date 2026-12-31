package refctr

import (
	"io"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_Counter(t *testing.T) {
	const (
		workers = 100
		cycles  = 1000
	)

	var r Counter
	var wg sync.WaitGroup
	var inits int64

	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < cycles; j++ {
				err := r.Inc(func() error {
					if j%4 == 0 {
						return io.EOF
					}
					inits++
					return nil
				})
				if err != nil {
					continue
				}
				// Let others touch r while
				// it is initialized.
				if j%workers == 0 {
					runtime.Gosched()
				}
				r.Dec(func() {
					inits--
				})
			}
		}()
	}

	wg.Wait()
	require.Zero(t, inits)
}

func Test_Counter_InitPanic(t *testing.T) {
	for name, inc := range map[string]func(*Counter, func() error) error{
		"Inc":    (*Counter).Inc,
		"IncErr": (*Counter).IncErr,
	} {
		t.Run(name, func(t *testing.T) {
			var r Counter
			require.Panics(t, func() { _ = inc(&r, func() error { panic("boom") }) })

			// The resource has not been initialized:
			// the next call must make another attempt.
			var inits, releases int
			require.NoError(t, inc(&r, func() error { inits++; return nil }))
			require.Equal(t, 1, inits)
			r.Dec(func() { releases++ })
			require.Equal(t, 1, releases)
		})
	}
}
