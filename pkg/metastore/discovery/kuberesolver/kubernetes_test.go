package kuberesolver

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
)

const staleTokenAge = 2 * tokenRefreshPeriod

func newTokenFileClient(t *testing.T, logger log.Logger, cachedToken string, cacheAge time.Duration) *k8sClient {
	t.Helper()
	return &k8sClient{
		host:        "https://kubernetes.default.svc",
		httpClient:  http.DefaultClient,
		logger:      logger,
		tokenFile:   filepath.Join(t.TempDir(), "token"),
		token:       cachedToken,
		tokenReadAt: time.Now().Add(-cacheAge),
	}
}

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
}

func bearerToken(t *testing.T, c *k8sClient) string {
	t.Helper()
	req, err := c.GetRequest("/api/v1/namespaces/default/endpoints/foo")
	require.NoError(t, err)
	return req.Header.Get("Authorization")
}

func TestK8sClient_TokenRefresh(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		cacheAge  time.Duration
		fileToken string
		noFile    bool
		want      string
		wantWarn  bool
	}{
		{name: "fresh token is not re-read", cacheAge: 0, fileToken: "token-b", want: "Bearer token-a"},
		{name: "stale token is re-read", cacheAge: staleTokenAge, fileToken: "token-b", want: "Bearer token-b"},
		{name: "re-read token is trimmed", cacheAge: staleTokenAge, fileToken: "token-b\n", want: "Bearer token-b"},
		{name: "missing file keeps cached token", cacheAge: staleTokenAge, noFile: true, want: "Bearer token-a", wantWarn: true},
		{name: "empty file keeps cached token", cacheAge: staleTokenAge, fileToken: " \n", want: "Bearer token-a", wantWarn: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			c := newTokenFileClient(t, log.NewLogfmtLogger(&logs), "token-a", tt.cacheAge)
			if !tt.noFile {
				writeToken(t, c.tokenFile, tt.fileToken)
			}
			require.Equal(t, tt.want, bearerToken(t, c))
			require.Equal(t, tt.wantWarn, strings.Contains(logs.String(), "failed to refresh service account token"))
		})
	}
}

func TestK8sClient_FailedRefreshRetriesAfterPeriod(t *testing.T) {
	t.Parallel()

	c := newTokenFileClient(t, log.NewNopLogger(), "token-a", staleTokenAge)
	require.Equal(t, "Bearer token-a", bearerToken(t, c))

	writeToken(t, c.tokenFile, "token-b")
	require.Equal(t, "Bearer token-a", bearerToken(t, c))

	c.tokenReadAt = time.Now().Add(-staleTokenAge)
	require.Equal(t, "Bearer token-b", bearerToken(t, c))
}

func TestK8sClient_InsecureClientSendsNoToken(t *testing.T) {
	t.Parallel()

	c := NewInsecureK8sClient("https://localhost").(*k8sClient)
	require.Empty(t, bearerToken(t, c))
}
