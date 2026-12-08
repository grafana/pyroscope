---
description: Secure Grafana Pyroscope by authenticating requests at a reverse proxy, with nginx examples for single-tenant and multi-tenant deployments and for operator endpoints.
keywords:
  - authentication
  - multi-tenancy
  - reverse proxy
  - security
  - nginx
menuTitle: Authentication
title: Authentication and access control
weight: 250
---

# Authentication and access control

Grafana Pyroscope relies on a reverse proxy or API gateway to authenticate requests.
It doesn't include built-in user accounts, API keys, or a login system for its UI or HTTP APIs.
To secure a deployment, put Pyroscope behind a proxy that authenticates requests, and expose only the proxy.

When multi-tenancy is enabled, Pyroscope reads the tenant from the `X-Scope-OrgID` HTTP header and rejects requests that don't include it.
Pyroscope doesn't check whether the caller is allowed to use that tenant, so your proxy must authenticate the caller and set the header.
To enable multi-tenancy and learn about tenant ID restrictions, refer to [Tenant IDs](../about-tenant-ids/).

## How the proxy fits in

Grafana Alloy, language SDKs, and Grafana send requests to the proxy instead of directly to Pyroscope:

{{< mermaid >}}
flowchart LR
  clients["Grafana Alloy, SDKs, and Grafana"] --> proxy["`Reverse proxy
  (authentication, TLS)`"] --> pyroscope["Pyroscope"]
{{< /mermaid >}}

The proxy:

- Authenticates each request, for example with HTTP basic authentication, bearer tokens, or single sign-on.
- Terminates TLS so that credentials aren't sent in plain text.
- Sets the `X-Scope-OrgID` header based on who authenticated when multi-tenancy is enabled, replacing any value the client sent.

## Example configurations

The examples on this page forward requests to a single Pyroscope address, which matches Pyroscope running in single-node mode.
In microservices mode, route each path to the component that serves it, for example write requests to the distributor and read requests to the query frontend.
For the paths and the components that serve them, refer to the [Helm chart ingress template](https://github.com/grafana/pyroscope/blob/main/operations/pyroscope/helm/pyroscope/templates/ingress.yaml).
For more information about single-node and microservices modes, refer to [Pyroscope v2 deployment modes](../../reference-pyroscope-v2-architecture/deployment-modes/).

### Single-tenant example with nginx basic authentication

Use this setup when everyone shares one tenant, with multi-tenancy disabled, and you only need to keep unauthenticated users out.

To use this example, you need the following:

- nginx and a TLS certificate for the host name of the proxy.
- The `htpasswd` tool, which the Apache `httpd-tools` and `apache2-utils` packages provide.

After you set up the proxy, it rejects requests that don't include a valid user name and password, so you must also configure each client.
For instructions, refer to [Configure clients to authenticate](#configure-clients-to-authenticate).

```nginx
# /etc/nginx/conf.d/pyroscope.conf
upstream pyroscope {
    server <PYROSCOPE_ADDRESS>;
}

server {
    listen 443 ssl;
    server_name <PROXY_HOST_NAME>;

    ssl_certificate     <TLS_CERTIFICATE_PATH>;
    ssl_certificate_key <TLS_KEY_PATH>;

    auth_basic           "Pyroscope";
    auth_basic_user_file <PASSWORD_FILE_PATH>;

    client_max_body_size 32m;

    location / {
        proxy_pass         http://pyroscope;
        proxy_http_version 1.1;
        proxy_set_header   Host              $host;
        proxy_set_header   X-Real-IP         $remote_addr;
        proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto $scheme;
    }
}
```

Replace the following:

- _`<PYROSCOPE_ADDRESS>`_: the host name and port of your Pyroscope server, for example `pyroscope:4040`.
- _`<PROXY_HOST_NAME>`_: the host name that clients use to reach the proxy.
- _`<TLS_CERTIFICATE_PATH>`_ and _`<TLS_KEY_PATH>`_: the paths to your TLS certificate and private key.
- _`<PASSWORD_FILE_PATH>`_: the path to the password file that you create in the next step.

Set `client_max_body_size` large enough for the largest profiles your clients send. nginx accepts 1 MB by default.

Create the password file with `htpasswd`.
The command prompts for the user's password:

```bash
htpasswd -c <PASSWORD_FILE_PATH> <USER_NAME>
```

Replace _`<USER_NAME>`_ with a user name for a client, for example `alloy`.
To add more users, run the command without `-c`. The `-c` option creates the file and replaces it if it's already there.

#### Configure clients to authenticate

The single-tenant example and the [multi-tenant example](#multi-tenant-example-with-nginx) both require this step, because the proxy rejects requests that don't include valid credentials.
Configure each client with the proxy URL and a user from the password file.
In the multi-tenant example, use the credentials of a user mapped to the tenant of the client.

To send profiles from Grafana Alloy, add a `basic_auth` block to the `pyroscope.write` endpoint:

```alloy
pyroscope.write "default" {
  endpoint {
    url = "https://<PROXY_HOST_NAME>"
    basic_auth {
      username = "<USER_NAME>"
      password = sys.env("PYROSCOPE_PASSWORD")
    }
  }
}
```

Replace _`<PROXY_HOST_NAME>`_ with the host name of the proxy and _`<USER_NAME>`_ with a user from the password file.
Alloy reads the password from the `PYROSCOPE_PASSWORD` environment variable.

Language SDKs also accept basic authentication credentials.
For example, the Java agent reads the `PYROSCOPE_BASIC_AUTH_USER` and `PYROSCOPE_BASIC_AUTH_PASSWORD` environment variables.
For the settings in each language, refer to [Language SDKs](../../configure-client/language-sdks/).

To query profiles from Grafana, set the Pyroscope data source URL to the proxy address, select **Basic authentication**, and enter the **User** and **Password** of a user from the password file.
For more information, refer to [Configure the Grafana Pyroscope data source](https://grafana.com/docs/grafana/<GRAFANA_VERSION>/datasources/pyroscope/configure/).

### Multi-tenant example with nginx

In this setup, the proxy maps each authenticated user to a tenant and sets the `X-Scope-OrgID` header, so clients can't choose their own tenant.

To use this example, you need the following:

- The same tools as the [single-tenant example](#single-tenant-example-with-nginx-basic-authentication), and a password file created the same way.
- A user in the password file for each tenant.
- Multi-tenancy enabled in Pyroscope, as shown in the next step.

After you set up the proxy, you must also configure each client to send the credentials of a user mapped to its tenant.
For instructions, refer to [Configure clients to authenticate](#configure-clients-to-authenticate).

Enable multi-tenancy in the Pyroscope configuration file:

```yaml
multitenancy_enabled: true
```

Configure nginx to map users to tenants and forward only the APIs that clients use:

```nginx
upstream pyroscope {
    server <PYROSCOPE_ADDRESS>;
}

# Map each basic authentication user to a tenant ID.
map $remote_user $pyroscope_tenant {
    default       "";
    "<USER_NAME>" "<TENANT_ID>";
}

server {
    listen 443 ssl;
    server_name <PROXY_HOST_NAME>;

    ssl_certificate     <TLS_CERTIFICATE_PATH>;
    ssl_certificate_key <TLS_KEY_PATH>;

    auth_basic           "Pyroscope";
    auth_basic_user_file <PASSWORD_FILE_PATH>;

    client_max_body_size 32m;

    proxy_http_version 1.1;
    proxy_set_header   Host $host;
    # Replace any tenant header sent by the client.
    # For users that aren't mapped, nginx sends no header, so Pyroscope rejects the request.
    proxy_set_header   X-Scope-OrgID $pyroscope_tenant;

    # Connect APIs used by Grafana Alloy, SDKs, and Grafana.
    location ~ ^/(push|querier|settings|adhocprofiles|vcs)\.v1\. {
        proxy_pass http://pyroscope;
    }

    # HTTP ingestion and query APIs.
    location ~ ^/(ingest|pyroscope/ingest|pyroscope/render|pyroscope/render-diff|pyroscope/label-values)$ {
        proxy_pass http://pyroscope;
    }

    # OpenTelemetry profiles ingestion.
    location ~ ^/(v1development/profiles|opentelemetry\.proto\.collector\.profiles\.v1development\.ProfilesService/Export)$ {
        proxy_pass http://pyroscope;
    }

    location / {
        return 404;
    }
}
```

Replace the placeholders the same way as in the single-tenant example.
In the `map` block, add a line for each user, and replace _`<USER_NAME>`_ with the user name and _`<TENANT_ID>`_ with the tenant that user can access.
Pyroscope rejects users who aren't in the `map` block with `401 Unauthorized`.
For those users, nginx sends no `X-Scope-OrgID` header, and Pyroscope requires the header when you enable multi-tenancy.

Keep the `proxy_set_header X-Scope-OrgID` line, which replaces any tenant that the client sends.
The configuration returns `404 Not Found` for paths that clients don't use, including `/admin` and the Pyroscope web UI.

Clients don't need to set a tenant ID, because the proxy sets it:

- Give each agent or application the credentials of a user mapped to its tenant.
- In Grafana, create one Pyroscope data source for each tenant, and give each data source the credentials of a user mapped to that tenant.

### Single sign-on

You can add single sign-on in Grafana or in front of Pyroscope itself.

If people view profiles only in Grafana, Grafana handles their sign-in.
This approach requires the following:

- Single sign-on, such as OAuth 2.0, configured in Grafana.
- An authenticating proxy in front of Pyroscope, such as one of the nginx examples.

In that case, only the Grafana data source needs credentials for the proxy.
To send the token of each user instead of shared credentials, select **Forward OAuth identity** in the data source.
This option requires Grafana users to sign in with OAuth 2.0, and the proxy to validate OpenID Connect (OIDC) tokens from the same identity provider.

To add single sign-on in front of Pyroscope itself, use an authenticating proxy such as [OAuth2 Proxy](https://oauth2-proxy.github.io/oauth2-proxy/) that signs users in and forwards requests to Pyroscope.
This approach requires the following:

- An OIDC identity provider.
- With multi-tenancy enabled, a claim in the token of each user, such as a group, that identifies the tenant.

Configure the proxy to set `X-Scope-OrgID` from that claim and to replace any value the client sent.
The exact configuration depends on your proxy.

Grafana Alloy and language SDKs can't sign in through a browser.
To send profiles through a single sign-on proxy, configure the proxy to accept tokens that clients can send, or give clients a separate route through one of the nginx examples.
Alloy can send a bearer token, or request one with the OAuth 2.0 client credentials flow.
For more information, refer to [pyroscope.write](https://grafana.com/docs/alloy/<ALLOY_VERSION>/reference/components/pyroscope/pyroscope.write/).

### Restrict access to operational endpoints

Pyroscope serves operational endpoints for operators, such as the pages under `/admin` and the object storage block browser under `/ops/object-store/tenants/`.
These endpoints don't check `X-Scope-OrgID`, because operators use them to inspect how Pyroscope stores data for every tenant when they troubleshoot.
Anyone who can reach these endpoints can view the blocks, profiles, and symbols of every tenant, so give access only to operators.

This example requires the following:

- Pyroscope started with `-admin-server.mode=exclusive`. In this mode, Pyroscope serves operational endpoints only on a separate port, `4042` by default, which you can change with `-admin-server.http-listen-port`.
- `-admin-server.http-listen-address` set to an address that the proxy can reach. The separate port listens on `localhost` by default. Keep the port on a private network.
- nginx and a TLS certificate for a separate host name for operators.
- A password file that contains only operators. Create it with `htpasswd`, the same way as in the single-tenant example.

In this mode, Pyroscope also serves `/metrics` and `/ready` only on the separate port.
Before you enable it, point readiness probes and Prometheus scrape jobs at that port.

The following nginx configuration exposes this port on its own host name to a separate list of operator users, and limits which tenants each operator can inspect:

```nginx
upstream pyroscope_admin {
    server <PYROSCOPE_ADMIN_ADDRESS>;
}

# Tenants that each operator can inspect in the block browser.
map "$remote_user:$uri" $pyroscope_admin_path_blocked {
    default 0;
    "~^<ALL_TENANTS_OPERATOR>:" 0;
    "~^<TENANT_OPERATOR>:/(ops/object-store/tenants|store-gateway/tenant)/<TENANT_ID>(/|$)" 0;
    "~^[^:]*:/(ops/object-store/tenants|store-gateway/tenant)/[^/]+" 1;
}

# Tenants that each operator can send in the X-Scope-OrgID header.
map "$remote_user:$http_x_scope_orgid" $pyroscope_admin_header_blocked {
    default 1;
    "~^[^:]*:$" 0;
    "~^<ALL_TENANTS_OPERATOR>:" 0;
    "<TENANT_OPERATOR>:<TENANT_ID>" 0;
}

# Send a request to Pyroscope only if neither map block blocks it.
map "$pyroscope_admin_path_blocked$pyroscope_admin_header_blocked" $pyroscope_admin_backend {
    "00"    pyroscope_admin;
    default 127.0.0.1:8403;
}

# Reject blocked requests.
server {
    listen 127.0.0.1:8403;
    return 403;
}

server {
    listen 443 ssl;
    server_name <OPERATOR_HOST_NAME>;

    ssl_certificate     <TLS_CERTIFICATE_PATH>;
    ssl_certificate_key <TLS_KEY_PATH>;

    auth_basic           "Pyroscope operators";
    auth_basic_user_file <OPERATOR_PASSWORD_FILE_PATH>;

    location / {
        proxy_pass         http://$pyroscope_admin_backend;
        proxy_http_version 1.1;
        proxy_set_header   Host $host;
    }
}
```

Replace the following:

- _`<PYROSCOPE_ADMIN_ADDRESS>`_: the host name of your Pyroscope server and the separate port, for example `pyroscope:4042`.
- _`<OPERATOR_HOST_NAME>`_: the host name that operators use to reach the proxy.
- _`<TLS_CERTIFICATE_PATH>`_ and _`<TLS_KEY_PATH>`_: the paths to your TLS certificate and private key.
- _`<OPERATOR_PASSWORD_FILE_PATH>`_: the path to a password file that contains only operators.
- _`<ALL_TENANTS_OPERATOR>`_: an operator who can inspect every tenant.
- _`<TENANT_OPERATOR>`_ and _`<TENANT_ID>`_: an operator who can inspect only one tenant, and that tenant.

The first `map` block checks the tenant in block browser URLs, because a browser doesn't send a tenant header when it opens those pages.
The second `map` block checks the `X-Scope-OrgID` header.
The third `map` block sends blocked requests to a local server that returns `403 Forbidden`.
nginx picks that server only after it checks the password, so a blocked request without valid credentials still gets `401 Unauthorized`, and the response doesn't reveal which user names exist.
If port `8403` is in use, change it in the third `map` block and in the `listen` directive.

To add an operator, add a rule to each of the first two `map` blocks.
In the first block, put the rule before the last rule, because nginx uses the first regular expression that matches.
If a tenant ID contains `.`, write it as `\.`.

The tenant checks don't cover other operational pages, for example the list of tenant names, ring status, and the runtime configuration.
Give operator credentials only to people you trust with that information.

## Security checklist

Use this checklist to reduce who can reach Pyroscope and what they can access:

- Expose only the proxy. Keep the Pyroscope HTTP, gRPC, and memberlist ports on a private network, and block direct access with network policies or security groups. By default, these ports are `4040`, `9095`, and `7946`.
- Forward only the paths that clients use, as in the multi-tenant example. Clients don't need operational endpoints such as `/admin`, `/ops/`, `/metrics`, and `/debug/pprof/`.
- Set `-admin-server.mode=exclusive` so that Pyroscope serves operational endpoints only on a separate port, give only operators access to that port, and point readiness probes at it. For more information, refer to [Restrict access to operational endpoints](#restrict-access-to-operational-endpoints).
- Terminate TLS at the proxy. Don't send basic authentication credentials over plain HTTP outside a trusted network.
- Prefer short-lived tokens, such as OIDC tokens, over long-lived shared passwords.
- With multi-tenancy enabled, always set `X-Scope-OrgID` at the proxy. Never forward a value that the client supplied.
- Give each credential access to only the tenants it needs, for example with a mapping for each user or a separate proxy for each tenant.
- Keep object storage credentials on the Pyroscope servers only. Agents and SDKs don't need them.
