#!/usr/bin/env bash
# Validate the shared Compose/Kubernetes eBPF span-demo configs without starting agents.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)/examples/tracing/ebpf"
for tool in docker kubectl kubeconform; do
  command -v "$tool" >/dev/null || { echo "Required tool missing: $tool" >&2; exit 1; }
done
for profile in otel alloy; do
  docker compose --profile "$profile" config --quiet
done
kubectl kustomize . | kubeconform -strict -summary -ignore-missing-schemas=false
docker compose --profile alloy run --rm --no-deps alloy validate /etc/span-demo
docker compose --profile otel run --rm --no-deps profiler validate \
  --config=/etc/profiler.yaml --feature-gates=service.profilesSupport
