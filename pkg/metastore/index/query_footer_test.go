package index

import (
	"testing"

	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/stretchr/testify/require"
)

func TestQueryPreservesExactSectionMetadata(t *testing.T) {
	for _, toc := range [][]uint64{{0, 1000, 2000}, {0, 1000, 2000, 3000, 456, 123}} {
		original := &metastorev1.Dataset{TableOfContents: toc}
		data, err := original.MarshalVT()
		require.NoError(t, err)
		var decoded metastorev1.Dataset
		require.NoError(t, decoded.UnmarshalVT(data))
		cloned := cloneDatasetMetadataForQuery(&decoded)
		require.Equal(t, original.TableOfContents, cloned.TableOfContents)
	}
}
