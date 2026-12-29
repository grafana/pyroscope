package main

import (
	"cmp"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/alecthomas/kingpin/v2"
	"github.com/prometheus/common/version"

	querydiagnostics "github.com/grafana/pyroscope/v2/pkg/frontend/readpath/queryfrontend/diagnostics"
)

const (
	envPrefix = "PROFILECLI_"

	protocolTypeConnect = "connect"
	protocolTypeGRPC    = "grpc"
	protocolTypeGRPCWeb = "grpc-web"

	acceptHeaderMimeType = "*/*"
)

var acceptHeaderClientCapabilities = []string{
	"allow-utf8-labelnames=true",
}

var (
	cliVersion       = cmp.Or(version.Version, "unknown")
	defaultUserAgent = "profilecli/" + cliVersion
)

func addClientCapabilitiesHeader(r *http.Request, mime string, clientCapabilities []string) {
	missingClientCapabilities := make([]string, 0, len(clientCapabilities))
	for _, capability := range clientCapabilities {
		found := false
		// Check if any header value already contains this capability
		for _, value := range r.Header.Values("Accept") {
			if strings.Contains(value, capability) {
				found = true
				break
			}
		}

		if !found {
			missingClientCapabilities = append(missingClientCapabilities, capability)
		}
	}

	if len(missingClientCapabilities) > 0 {
		acceptHeader := mime
		acceptHeader += ";" + strings.Join(missingClientCapabilities, ";")
		r.Header.Add("Accept", acceptHeader)
	}
}

type phlareClient struct {
	TenantID           string
	URL                string
	BearerToken        string
	CollectDiagnostics bool
	CompactedOnly      bool
	BasicAuth          struct {
		Username string
		Password string
	}
	defaultTransport http.RoundTripper
	client           *http.Client
	protocol         string
	userAgent        string
}

type authRoundTripper struct {
	client *phlareClient
	next   http.RoundTripper
}

func (a *authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ua := defaultUserAgent
	capabilities := acceptHeaderClientCapabilities
	if c := a.client; c != nil {
		ua = cmp.Or(c.userAgent, ua)
		if c.TenantID != "" {
			req.Header.Set("X-Scope-OrgID", c.TenantID)
		}
		if c.BasicAuth.Username != "" || c.BasicAuth.Password != "" {
			req.SetBasicAuth(c.BasicAuth.Username, c.BasicAuth.Password)
		} else if c.BearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+c.BearerToken)
		}
		if c.CollectDiagnostics {
			req.Header.Set(querydiagnostics.RequestHeader, "true")
		}
		if c.CompactedOnly {
			capabilities = append([]string{"compacted-only=true"}, capabilities...)
		}
	}

	addClientCapabilitiesHeader(req, acceptHeaderMimeType, capabilities)
	req.Header.Set("User-Agent", ua)
	return a.next.RoundTrip(req)
}

func (c *phlareClient) httpClient() *http.Client {
	if c.client == nil {
		if c.defaultTransport == nil {
			c.defaultTransport = http.DefaultTransport
		}
		c.client = &http.Client{Transport: &authRoundTripper{
			client: c,
			next:   c.defaultTransport,
		}}
	}
	return c.client
}

func (c *phlareClient) protocolOption() connect.ClientOption {
	switch c.protocol {
	case protocolTypeGRPC:
		return connect.WithGRPC()
	case protocolTypeGRPCWeb:
		return connect.WithGRPCWeb()
	case protocolTypeConnect:
		return connect.WithClientOptions()
	default:
		return connect.WithClientOptions()
	}
}

type commander interface {
	Flag(name, help string) *kingpin.FlagClause
	Arg(name, help string) *kingpin.ArgClause
}

func addPhlareClient(cmd commander) *phlareClient {
	client := &phlareClient{}

	cmd.Flag("url", "URL of the Pyroscope Endpoint. (Examples: https://profiles-prod-001.grafana.net for a Grafana Cloud endpoint, https://grafana.example.net/api/datasources/proxy/uid/<uid> when using the Grafana data source proxy)").Default("http://localhost:4040").Envar(envPrefix + "URL").StringVar(&client.URL)
	cmd.Flag("tenant-id", "The tenant ID to be used for the X-Scope-OrgID header.").Default("").Envar(envPrefix + "TENANT_ID").StringVar(&client.TenantID)
	cmd.Flag("token", "The bearer token to be used for communication with the server. Particularly useful when connecting to Grafana data source URLs (bearer token should be a Grafana Service Account token of the form 'glsa_[...]') or Grafana Cloud (tokens of the form 'glc_[...]')").Default("").Envar(envPrefix + "TOKEN").StringVar(&client.BearerToken)
	cmd.Flag("username", "The username to be used for basic auth.").Default("").Envar(envPrefix + "USERNAME").StringVar(&client.BasicAuth.Username)
	cmd.Flag("password", "The password to be used for basic auth.").Default("").Envar(envPrefix + "PASSWORD").StringVar(&client.BasicAuth.Password)
	cmd.Flag("protocol", "The protocol to be used for communicating with the server.").Default(protocolTypeConnect).EnumVar(&client.protocol,
		protocolTypeConnect, protocolTypeGRPC, protocolTypeGRPCWeb)
	cmd.Flag("collect-diagnostics", "Request query diagnostics collection. The server will return a diagnostics ID in a response header.").Default("false").Envar(envPrefix + "COLLECT_DIAGNOSTICS").BoolVar(&client.CollectDiagnostics)
	return client
}
