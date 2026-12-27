# Local block query benchmarks

Run the standalone command in `tools/blockbench`. No remote storage credentials are required: blocks are local files.

```sh
go build -o /tmp/blockbench ./tools/blockbench
/tmp/blockbench ../blocks/BLOCK_ID/queries.yaml --count=3
```

Supported `query_type` values:

- `tree`
- `tree-full-symbols`
- `timeseries`
- `timeseries-individual` (individual profile exemplars)
- `heatmap-span` (span heatmap with exemplars)

The default network simulation applies a **10 ms request delay** and **500 Mbit/s per-stream bandwidth**. Concurrent streams have independent bandwidth budgets; this is not a shared NIC cap. Bytes are paced as they are read and cancellation interrupts waits. Disable both for local CPU measurements:

```sh
/tmp/blockbench queries.yaml --latency=0s --bandwidth=0
```

## Manifest and golden results

Paths in manifests are relative to the manifest directory. Time bounds default to the block's full time range; explicit bounds use Unix milliseconds. `step` is in seconds.

```yaml
block: block.bin
queries:
  - name: service_cpu
    label_selector: '{service_name="example",__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds"}'
    query_type: timeseries-individual
    step: 15
    group_by: [pod]
    expected_file: expected/service_cpu.yaml
```

Verification is enabled by default for cases with `expected_file`. Generate golden files using a trusted reference build, not the implementation under test:

```sh
/tmp/blockbench queries.yaml --update-golden --benchruns=0 --latency=0s --bandwidth=0
/tmp/blockbench queries.yaml --count=3 --filter='service_cpu' -o json
```

Tree results compare normalized stacks exactly. Time series compare labels, timestamps, and exemplars exactly, allowing `1e-12` relative error for floating-point point values. These are normalized result bodies, not raw protobuf wire responses.

Ad-hoc queries do not require manifests:

```sh
/tmp/blockbench --block=block.bin --query='{service_name="example"}' \
  --query-type=tree-full-symbols --count=3 --cpuprofile=/tmp/blockbench.cpu
```

Default output uses Go benchmark format, suitable for `benchstat`: `ns/op` reports mean elapsed time, with `B/op`, `allocs/op`, and request/read metrics. Output also supports `--output=table`, `json`, and `yaml`. Allocation metrics are process-wide Go allocation deltas; profiles include setup and warmup as well as timed queries.

## Examples using checked-in blocks

All commands below run from the repository root. Each sample directory contains
`queries.yaml` and `expected/*.yaml` for all five query types. Some blocks have no
spans; their heatmap golden intentionally records an empty result. These snapshots
were generated with the current implementation and guard against future changes;
they are not an independent proof that the implementation is correct.

```sh
go build -o /tmp/blockbench ./tools/blockbench

# Benchmark all five query types and verify expected results.
# Defaults: 10 ms/request and 500 Mbps per stream.
/tmp/blockbench pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml --count=5

# Local CPU measurements, only tree queries; Go benchmark-format output.
/tmp/blockbench pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml \
  --filter='^tree' --latency=0s --bandwidth=0 --count=5

# Verify every checked-in golden without timed benchmark iterations.
for manifest in pkg/querybackend/testdata/samples/*/queries.yaml; do
  /tmp/blockbench "$manifest" --benchruns=0 --latency=0s --bandwidth=0
done

# Individual-profile exemplars, machine-readable metrics.
/tmp/blockbench pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml \
  --filter='^timeseries-individual$' --count=3 --output=json

# Ad-hoc span heatmap, no manifest needed.
/tmp/blockbench --block=pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/block.bin \
  --query='{}' --query-type=heatmap-span --group-by=service_name --step=15

# Explicitly regenerate a snapshot after reviewing an intentional result change.
/tmp/blockbench pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml \
  --update-golden --benchruns=0 --latency=0s --bandwidth=0

# The checked-in manifests are also exercised automatically by this test.
go test ./tools/blockbench/bench -run '^TestSampleManifests$'
```

## Repeated samples for benchstat

`--benchruns` is the number of query executions averaged into each measurement.
`--count` repeats the suite and emits independent measurements under the same
benchmark names. Warmup and golden verification run for each sample, outside timing.

```sh
go run ./tools/blockbench/ pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml --benchruns=3 --count=10 > before.txt
# Run the same command with the candidate build, writing after.txt.
benchstat before.txt after.txt
```

Use `--benchruns=0` for verification-only runs; `--count` must be at least 1.
