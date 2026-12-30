---
title: "Link traces and profiles with eBPF"
menuTitle: "eBPF span profiles"
description: "Correlate eBPF CPU profiles with application spans using OpenTelemetry or Grafana Alloy."
weight: 105
---

# Link traces and profiles with eBPF

On Linux, you can correlate CPU samples with traces without adding an instrumentation SDK to the application. OpenTelemetry eBPF Instrumentation (OBI) or Grafana Beyla generates spans and writes the active trace and span IDs to a pinned BPF map. The eBPF profiler reads that map when sampling CPU usage. The tracing agent sends spans to Tempo, and the profiler sends linked samples to Pyroscope.

## Choose a deployment

The [eBPF span profiles example](https://github.com/grafana/pyroscope/tree/main/examples/tracing/ebpf) provides three deployments:

| Deployment | Tracing | Profiling |
| --- | --- | --- |
| A: OpenTelemetry with Docker Compose | Standalone OBI | OpenTelemetry eBPF profiler Collector exporting OTLP profiles |
| B: Grafana Alloy with Docker Compose | `beyla.ebpf` | `pyroscope.ebpf` in the same Alloy instance |
| C: Grafana Alloy on Kubernetes | An Alloy DaemonSet running `beyla.ebpf` | A separate Alloy DaemonSet running `pyroscope.ebpf` |

Use a Linux host or VM that supports eBPF profiling. The tracing agent and profiler must see the same process IDs and have access to the same BPF filesystem on the node where the workload runs. The examples mount bpffs at `/sys/fs/bpf` and expose tracefs at `/sys/kernel/tracing` to the profiler. The Kubernetes example runs both agents with `hostPID: true`. On hosts with nested PID namespaces, host-PID mode might not join the kernel's initial PID namespace; use a dedicated Linux VM if the profiler fails to start with `system analysis request was not handled`.

## Enable correlation

- **OpenTelemetry:** Set `OTEL_EBPF_BPF_POPULATE_TRACE_CONTEXT=true` on OBI. In the Collector's `profiling` receiver, set `obi_process_ctx: true` and `bpf_fs_root: /sys/fs/bpf`.
- **Grafana Alloy:** Set `populate_trace_context = true` in the `beyla.ebpf` component's `ebpf` block. In `pyroscope.ebpf`, set `obi_process_context_enabled = true` and use the same BPF filesystem root as Beyla. If the components run in separate DaemonSets, mount the same node-local BPF filesystem into both pods.

In Alloy v1.22.0, `obi_process_context_enabled` already defaults to `true` and `bpf_fs_root` defaults to `"/sys/fs/bpf/"`; the example sets them explicitly to show the correlation contract. The Collector's `obi_process_ctx` defaults to `false`, so you must enable it.

The demo's Alloy relabel rules match processes node-wide by executable name, including Python 3.13 processes in unrelated pods when using host-PID mode. Use dedicated demo nodes. For production, restrict targets with Kubernetes discovery and workload labels.

Use matching service names in both signals. In the standalone OpenTelemetry example, `OTEL_SERVICE_NAME` on each application sets `service.name`. In the Alloy example, the profiler sets `service_name` through discovery relabeling. Configure the Tempo data source to match the trace's `service.name` resource attribute to the profile's `service_name` label.

## Verify the link in Grafana

In Grafana Explore, select the Tempo data source and search for `{ resource.service.name = "span-workload" }`. Open a recent `GET /` trace and select its **`processing`** child span. Follow the span's profile link and verify that the flame graph contains CPU samples for that span.

The profiler attributes samples to the span active at sampling time. In the example, the `processing` child span accounts for the CPU work; querying only the root span ID doesn't include samples from child spans. To query samples across the entire request, filter by trace ID using the Pyroscope v2 query backend.
