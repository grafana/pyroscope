---
aliases:
  - /docs/phlare/latest/operators-guide/configuring/about-tenant-ids/
  - /docs/phlare/latest/configure-server/about-tenant-ids/
description: Learn about tenant ID restrictions.
menuTitle: Tenant IDs
title: Tenant IDs
weight: 200
---

# Tenant IDs

Grafana Pyroscope is a multi-tenant system that stores and queries each tenant's profiles separately.
Within a Grafana Pyroscope cluster, the tenant ID is the unique identifier of a tenant.
Pyroscope reads the tenant ID from the `X-Scope-OrgID` HTTP header of each write and query request, for example `X-Scope-OrgID: <TENANT-ID>`.

To push profiles to Pyroscope for a specific tenant, refer to [Configure the Client](https://grafana.com/docs/pyroscope/<PYROSCOPE_VERSION>/configure-client/).

By default, multi-tenancy is disabled, the tenant ID is ignored, and all profiles are stored and retrieved with the same tenant (`anonymous`).

To enable multi-tenancy, add the `multitenancy_enabled` parameter to the Grafana Pyroscope configuration file and set it to `true`.
Alternatively, use the `-auth.multitenancy-enabled=true` command-line flag.
When multi-tenancy is enabled, Pyroscope rejects requests that don't include the `X-Scope-OrgID` header with an HTTP `401 Unauthorized` response.

Pyroscope doesn't verify that a caller is allowed to use the tenant ID it sends.
To authenticate callers and control which tenant they can use, refer to [Authentication and access control](../authentication/).

## Restrictions

Tenant IDs can't be longer than 150 bytes or characters in length and can only include the following supported characters:

- Alphanumeric characters
  - `0-9`
  - `a-z`
  - `A-Z`
- Special characters
  - Exclamation point (`!`)
  - Hyphen (`-`)
  - Underscore (`_`)
  - Single period (`.`)
  - Asterisk (`*`)
  - Single quote (`'`)
  - Open parenthesis (`(`)
  - Close parenthesis (`)`)

{{< admonition type="note" >}}
For security reasons, `.` and `..` aren't valid tenant IDs.
All other characters, including slashes and whitespace, aren't supported.
{{< /admonition >}}
