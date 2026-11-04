package querybackend

import (
	"sort"
	"strings"
	"time"

	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/objstore"
)

const (
	resultCacheOutcomeError    = "error"
	resultCacheOutcomeHit      = "hit"
	resultCacheOutcomeMiss     = "miss"
	resultCacheOutcomeCanceled = "canceled"
	resultCacheWriteTimeout    = 30 * time.Second
)

type ResultCacheOverrides interface {
	ResultCacheGeneration(tenantID string) uint
	PartialResultCacheEnabled(tenantID string) bool
	RejectOlderThan(tenantID string) time.Duration
}

type resultCache struct {
	resultCacheBucket    objstore.Bucket
	resultCacheOverrides ResultCacheOverrides
}

func canonicalResultCacheSelector(selector string) (string, error) {
	matchers, err := phlaremodel.ParseMetricSelector(selector)
	if err != nil {
		return "", err
	}
	sort.Slice(matchers, func(i, j int) bool { return matchers[i].String() < matchers[j].String() })
	var canonical strings.Builder
	canonical.WriteByte('{')
	for i, matcher := range matchers {
		if i > 0 {
			canonical.WriteByte(',')
		}
		canonical.WriteString(matcher.String())
	}
	canonical.WriteByte('}')
	return canonical.String(), nil
}
