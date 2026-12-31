---
title: "Configure object storage backend"
menuTitle: "Configure object storage"
description: "Learn how to configure Pyroscope to use different object storage backend implementations."
aliases:
  - /docs/phlare/latest/configure-server/configure-object-storage-backend/
  - ../configure-object-storage-backend/ # https://grafana.com/docs/pyroscope/latest/configure-server/configure-object-storage-backend/
---

# Configure object storage backend

Grafana Pyroscope can use different object storage services to persist blocks containing the profiles data.
In the v2 architecture, [segment writers](../../../reference-pyroscope-v2-architecture/components/segment-writer/) accumulate profiles in memory and write segments directly to object storage, without first persisting them to local disk.
In the legacy v1 architecture, ingesters first flush blocks [to disk](../configure-disk-storage/) and then upload them to object storage.
Use the `storage` configuration below to select the primary object storage backend for either architecture.

The supported backends are:

- [Amazon S3](https://aws.amazon.com/s3/) and compatible implementations like [MinIO](https://min.io/)
- [Google Cloud Storage](https://cloud.google.com/storage)
- [Azure Blob Storage](https://azure.microsoft.com/es-es/services/storage/blobs/)
- [Swift (OpenStack Object Storage)](https://wiki.openstack.org/wiki/Swift)

> Internally, Pyroscope uses [Thanos' object store client] library, so their stated limitations apply.

[Thanos' object store client]: https://github.com/thanos-io/objstore#supported-providers-clients

## Dedicated storage for asynchronous queries

The experimental asynchronous query path uses the primary `storage` bucket by default.
To store query metadata, request specifications, and results in a dedicated bucket, configure
`frontend.async_queries.storage` on every query frontend:

```yaml
frontend:
  async_queries:
    enabled: true
    storage:
      backend: s3
      s3:
        bucket_name: pyroscope-async-queries
        region: eu-west-2
        endpoint: s3.eu-west-2.amazonaws.com
```

This configuration supports the same backend settings as `storage`, with independent credentials
and an optional `prefix`. The corresponding CLI flags start with `-query-frontend.async-queries.storage.`.
When `backend` is `none` (the default), the primary bucket is used. Objects are stored under
`async-queries/` within the configured prefix. All query frontends must use the same bucket
and prefix to poll results and recover queries from another frontend.

Enable asynchronous queries with `-query-frontend.async-queries.enabled=true`.
The legacy `-query-frontend.async-queries-enabled` flag remains supported, but logs a
deprecation warning when used. If both flags are supplied, the last one takes effect.

Changing the bucket does not migrate existing asynchronous queries. Let in-flight queries
finish before switching buckets.

## Amazon S3

To use an AWS S3 or S3-compatible bucket for long term storage, you can find Pyroscope's configuration parameters [in the reference config][aws_ref]. Apart from those parameters, it is also possible to supply configuration  parameters using [the well-known environment variables][aws_enf] of the AWS SDK.

At a minimum, you will need to provide values for the `bucket_name`, `endpoint`, `access_key_id`, and `secret_access_key` keys.

[aws_ref]: ../../reference-configuration-parameters/#s3_storage_backend
[aws_enf]: https://docs.aws.amazon.com/cli/latest/userguide/cli-configure-envvars.html

### Example using an AWS Bucket

This how one would configure a bucket in the AWS region `eu-west-2`:

```yaml
storage:
  backend: s3
  s3:
    bucket_name: #REPLACE_WITH_BUCKET_NAME
    region: eu-west-2
    endpoint: s3.eu-west-2.amazonaws.com
    access_key_id: #REPLACE_WITH_ACCESS_KEY
    secret_access_key: #REPLACE_WITH_SECRET_KEY
```

### Example using a S3 compatible Bucket

This how one would configure a bucket on a locally running instance of [MinIO]:

```yaml
storage:
  backend: s3
  s3:
    bucket_name: grafana-pyroscope-data
    endpoint: localhost:9000
    insecure: true
    access_key_id: grafana-pyroscope-data
    secret_access_key: grafana-pyroscope-data
```

[MinIO]: https://min.io/docs/minio/container/index.html

### Using AWS SDK auth

Set `native_aws_auth_enabled: true` to use the [AWS SDK default credential chain](https://docs.aws.amazon.com/sdkref/latest/guide/standardized-credentials.html).

```yaml
storage:
  backend: s3
  s3:
    bucket_name: your-bucket
    region: eu-west-2
    endpoint: s3.eu-west-2.amazonaws.com
    native_aws_auth_enabled: true
```

### Using a custom STS endpoint

S3-compatible services such as MinIO can exchange a web identity token, for example a Kubernetes service account token, for temporary credentials using their own Security Token Service (STS).
Set `sts_endpoint` to the URL of that service, including the scheme:

```yaml
storage:
  backend: s3
  s3:
    bucket_name: grafana-pyroscope-data
    endpoint: minio.minio-tenant.svc.cluster.local:443
    sts_endpoint: https://sts.minio-operator.svc.cluster.local:4223/sts/minio-tenant
```

Pyroscope reads the path of the token from the `AWS_WEB_IDENTITY_TOKEN_FILE` environment variable and, if your STS requires a role, the role from `AWS_ROLE_ARN`.

The example uses the STS of the MinIO Operator, which has these additional requirements:

- The service account token must have the audience `sts.min.io`. Mount it with a [projected volume](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#launch-a-pod-using-service-account-token-projection), because the operator rejects the default token.
- A `PolicyBinding` in the namespace of the MinIO tenant must grant the Pyroscope service account access to the bucket.
- Pyroscope must trust the certificate authority that signed the certificates of the operator and the tenant. For certificates signed by the Kubernetes cluster, set the `SSL_CERT_FILE` environment variable to `/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`.

The `sts_endpoint` parameter is ignored if you configure an access key or set `native_aws_auth_enabled: true`.

## Google Cloud Storage

To use a Google Cloud Storage (GCS) bucket for long term storage, you can find Pyroscope's configuration parameters [in the reference config][gcs_ref].

[gcs_ref]: ../../reference-configuration-parameters/#gcs_storage_backend

At a minimum, you will need to provide a values for the `bucket_name` and a service account. To supply the service account there are two ways:

* Use the `GOOGLE_APPLICATION_CREDENTIALS` environment variable to locate your [application credentials](https://cloud.google.com/docs/authentication/production).
* Provide the content the service account key within the `service_account` parameter.

### Example using a Google Cloud Storage bucket

This how one would configure a GCS bucket using the `service_account` parameter:

```yaml
storage:
  backend: gcs
  gcs:
    bucket_name: grafana-pyroscope-data
    service_account: |
      {
        "type": "service_account",
        "project_id": "PROJECT_ID",
        "private_key_id": "KEY_ID",
        "private_key": "-----BEGIN PRIVATE KEY-----\nPRIVATE_KEY\n-----END PRIVATE KEY-----\n",
        "client_email": "SERVICE_ACCOUNT_EMAIL",
        "client_id": "CLIENT_ID",
        "auth_uri": "https://accounts.google.com/o/oauth2/auth",
        "token_uri": "https://accounts.google.com/o/oauth2/token",
        "auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
        "client_x509_cert_url": "https://www.googleapis.com/robot/v1/metadata/x509/SERVICE_ACCOUNT_EMAIL"
      }
```

## Azure Blob Storage

To use an Azure Blob Storage bucket for long term storage, you can find Pyroscope's configuration parameters [in the reference config][azure_ref].

[azure_ref]: ../../reference-configuration-parameters/#azure_storage_backend

If `user_assigned_id` is used, authentication is done via user-assigned managed identity.

[//TODO]: <> (Provide example with and without user-assigned managed identity)

## Swift (OpenStack Object Storage)

To use a Swift (OpenStack Object Storage) bucket for long term storage, you can find Pyroscope's configuration parameters [in the reference config][swift_ref].

[swift_ref]: ../../reference-configuration-parameters/#swift_storage_backend

>If the `name` of a user, project or tenant is used one must also specify its domain by ID or name. Various examples for OpenStack authentication can be found in the [official documentation](https://developer.openstack.org/api-ref/identity/v3/index.html?expanded=password-authentication-with-scoped-authorization-detail#password-authentication-with-unscoped-authorization).

[//TODO]: <> (Provide example)
