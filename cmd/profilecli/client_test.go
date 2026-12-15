package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alecthomas/kingpin/v2"
	"github.com/stretchr/testify/require"
)

func TestProfileCLIUserAgent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("User-Agent", r.UserAgent())
	}))
	t.Cleanup(server.Close)

	app := kingpin.New("profilecli", "")
	replay := app.Command("replay", "").Command("push", "")
	for _, tc := range []struct {
		name   string
		client *phlareClient
		want   string
	}{
		{"query", addQueryParams(app.Command("query", "")).phlareClient, "profilecli"},
		{"upload", addUploadParams(app.Command("upload", "")).phlareClient, "profilecli"},
		{"canary-exporter", addCanaryExporterParams(app.Command("canary-exporter", "")).phlareClient, "profilecli-canary"},
		{"replay push", addReplayPushParams(replay).phlareClient, "profilecli-replay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := tc.client.httpClient().Get(server.URL)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, tc.want+"/"+cliVersion, resp.Header.Get("User-Agent"))
		})
	}
}

func Test_AcceptHeader(t *testing.T) {
	tests := []struct {
		Name               string
		Header             http.Header
		ClientCapabilities []string
		Want               []string
	}{
		{
			Name:   "empty header adds capability",
			Header: http.Header{},
			ClientCapabilities: []string{
				"allow-utf8-labelnames=true",
			},
			Want: []string{"*/*;allow-utf8-labelnames=true"},
		},
		{
			Name: "existing header appends capability",
			Header: http.Header{
				"Accept": []string{"application/json"},
			},
			ClientCapabilities: []string{
				"allow-utf8-labelnames=true",
			},
			Want: []string{"application/json", "*/*;allow-utf8-labelnames=true"},
		},
		{
			Name: "multiple existing values appends capability",
			Header: http.Header{
				"Accept": []string{"application/json", "text/plain"},
			},
			ClientCapabilities: []string{
				"allow-utf8-labelnames=true",
			},
			Want: []string{"application/json", "text/plain", "*/*;allow-utf8-labelnames=true"},
		},
		{
			Name: "existing capability is not duplicated",
			Header: http.Header{
				"Accept": []string{"*/*;allow-utf8-labelnames=true"},
			},
			ClientCapabilities: []string{
				"allow-utf8-labelnames=true",
			},
			Want: []string{"*/*;allow-utf8-labelnames=true"},
		},
		{
			Name: "multiple client capabilities appends capability",
			Header: http.Header{
				"Accept": []string{"*/*;allow-utf8-labelnames=true"},
			},
			ClientCapabilities: []string{
				"allow-utf8-labelnames=true",
				"capability2=false",
			},
			Want: []string{"*/*;allow-utf8-labelnames=true", "*/*;capability2=false"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			t.Parallel()
			req, _ := http.NewRequest("GET", "example.com", nil)
			req.Header = tt.Header
			clientCapabilities := tt.ClientCapabilities

			addClientCapabilitiesHeader(req, acceptHeaderMimeType, clientCapabilities)
			require.Equal(t, tt.Want, req.Header.Values("Accept"))
		})
	}
}
