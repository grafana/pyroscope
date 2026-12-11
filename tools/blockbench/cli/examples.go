package cli

const examples = `blockbench — benchmark and verify local Pyroscope block queries

Examples (run from the repository root):

  # Run all five query types and verify golden results.
  # Defaults: 10 ms/request latency, 500 Mbps per stream.
  go run ./tools/blockbench/ pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml --benchruns=3 --count=10

  # Measure local CPU performance, only tree queries (Go benchmark output).
  go run ./tools/blockbench/ pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml --filter='^tree' --latency=0s --bandwidth=0 --benchruns=3 --count=10

  # Verify golden results without timed iterations.
  go run ./tools/blockbench/ pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/queries.yaml --benchruns=0 --latency=0s --bandwidth=0

  # Run an ad-hoc query without a manifest.
  go run ./tools/blockbench/ --block=pkg/querybackend/testdata/samples/01JKT2S01VXGG0YS6TG8QC2JWD/block.bin --query='{}' --query-type=timeseries-individual --group-by=service_name --step=15

Query types: tree, tree-full-symbols, timeseries, timeseries-individual, heatmap-span
Output formats: bench (default), table, json, yaml (--output=FORMAT)

All options:
  go run ./tools/blockbench/ --help
`
