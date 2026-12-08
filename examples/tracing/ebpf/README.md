# Span profiles with eBPF

The demo sends HTTP traces to Tempo and CPU profiles to Pyroscope. A Python HTTP server spends one second doing CPU work per request, and a traffic generator keeps sending requests. Neither uses an instrumentation SDK.

| Variant | Tracing | Profiling |
| --- | --- | --- |
| OpenTelemetry (Compose) | OBI sends OTLP traces | The OpenTelemetry eBPF profiler Collector sends OTLP profiles |
| Alloy (Compose) | `beyla.ebpf` | `pyroscope.ebpf` in the same Alloy instance |
| Split Alloy (Kubernetes) | `alloy-beyla` DaemonSet | `alloy-profiler` DaemonSet |

Both agents on a node use the host PID namespace and the same host BPF filesystem. OBI/Beyla populates the pinned `otel/traces_ctx_v1` map, and the profiler reads it to associate CPU samples with span IDs. This is a privileged demo for a dedicated Linux machine or cluster; do not expose its anonymous Grafana or run it on a production node. In the standalone OpenTelemetry variant, `OTEL_SERVICE_NAME` on the workload, Tempo, and Pyroscope sets `service.name` for tracing and profiling. Pyroscope exposes it as the `service_name` query label.

## Docker Compose

Use a Linux host with eBPF profiling support, bpffs mounted at `/sys/fs/bpf`, and tracefs mounted at `/sys/kernel/tracing`. If tracefs is not mounted, run `sudo mount -t tracefs tracefs /sys/kernel/tracing`. Run **one** variant at a time:

```sh
cd examples/tracing/ebpf
docker compose --profile otel up -d
# Or: docker compose --profile alloy up -d
```

Open [Grafana Explore](http://localhost:3000/explore). Select Tempo and search for `span-workload` (TraceQL: `{ resource.service.name = "span-workload" }`). Open a recent `GET /` trace, select its `processing` child span, and follow the **Profiles for this span** link. The CPU work is attributed to that child span; querying the root span does not include its descendants. Success is a non-empty CPU flame graph for that span, not merely a trace and a separate service-level profile. Allow time for the first profiles to flush before searching.

Stop the stack with `docker compose --profile otel --profile alloy down` before switching variants.

## Kubernetes: split Alloy

Use a Linux cluster whose nodes can run privileged, host-PID pods and have bpffs and tracefs mounted at the same paths as in the Compose setup. Both DaemonSets must run on the workload's node; a BPF map on a different node cannot correlate its samples. The manifests do not depend on kind.

```sh
kubectl apply -k examples/tracing/ebpf
kubectl -n span-ebpf rollout status daemonset/alloy-beyla
kubectl -n span-ebpf rollout status daemonset/alloy-profiler
kubectl -n span-ebpf port-forward svc/grafana 3000:3000
```

Use the same Grafana check as for Compose. A ready DaemonSet alone does not prove profiling works; check `kubectl -n span-ebpf logs daemonset/alloy-profiler` for component startup errors and confirm the span has samples. Clean up with `kubectl delete -k examples/tracing/ebpf`.

## Troubleshooting

If profiling fails to start with `system analysis request was not handled`, try a dedicated Linux host or VM with a standard Linux kernel. Both profilers hit this startup error on the tested OrbStack kernel, even without kind; successful trace collection there does not imply that profiling works. End-to-end span profiles need to be verified on a compatible host.
