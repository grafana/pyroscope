//go:build unix

package symdb

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func Test_decodeU32Groups_end_of_page(t *testing.T) {
	pageSize := os.Getpagesize()
	b, err := unix.Mmap(-1, 0, 2*pageSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, unix.Munmap(b))
	}()
	require.NoError(t, unix.Mprotect(b[pageSize:], unix.PROT_NONE))

	src := b[pageSize-5 : pageSize]
	copy(src, []byte{0, 1, 2, 3, 4})
	dst := make([]uint32, 4)
	i, j, rm := decodeU32Groups(dst, src)
	assert.Equal(t, 4, i)
	assert.Equal(t, 5, j)
	assert.Equal(t, 0, rm)
	assert.Equal(t, []uint32{1, 2, 3, 4}, dst)
}
