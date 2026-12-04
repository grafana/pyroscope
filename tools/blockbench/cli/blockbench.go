package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/dustin/go-humanize"
	"go.yaml.in/yaml/v3"

	blockbench "github.com/grafana/pyroscope/v2/tools/blockbench/bench"
)

const (
	blockBenchOutputBench = "bench"
	blockBenchOutputTable = "table"
	blockBenchOutputJSON  = "json"
	blockBenchOutputYAML  = "yaml"
)

type blockBenchParams struct {
	ManifestPath      string
	BlockPath         string
	Query             string
	QueryType         string
	Step              float64
	GroupBy           []string
	Limit             int64
	MaxNodes          int64
	ProfileIDSelector []string
	SpanSelector      []string
	TraceIDSelector   []string
	Latency           time.Duration
	Bandwidth         string
	Count             int
	BenchRuns         int
	Warmup            int
	Filter            string
	Verify            bool
	UpdateGolden      bool
	Output            string
	CPUProfile        string
	MemProfile        string
}

func addBlockBenchParams(cmd *kingpin.CmdClause) *blockBenchParams {
	p := &blockBenchParams{}
	queryTypeChoices := append(append([]string(nil), blockbench.AllQueryTypes...), "timeseries-indivdual")
	cmd.Arg("manifest", "Optional path to a queries.yaml manifest file.").StringVar(&p.ManifestPath)
	cmd.Flag("block", "Path to a local block.bin (overrides manifest.block, or used with --query for ad-hoc benchmarks).").StringVar(&p.BlockPath)
	cmd.Flag("query", "Ad-hoc label selector when running without a manifest.").Default("{}").StringVar(&p.Query)
	cmd.Flag("query-type", "Ad-hoc query type when running without a manifest: tree, tree-full-symbols, timeseries, timeseries-individual, or heatmap-span.").Default(blockbench.QueryTypeTree).EnumVar(&p.QueryType, queryTypeChoices...)
	cmd.Flag("step", "Step in seconds for ad-hoc timeseries, timeseries-individual, or heatmap-span queries.").Default("15").Float64Var(&p.Step)
	cmd.Flag("group-by", "Group-by label name for ad-hoc timeseries or heatmap-span queries (repeatable).").StringsVar(&p.GroupBy)
	cmd.Flag("limit", "Maximum series limit for ad-hoc heatmap-span queries (0 for unlimited).").Default("0").Int64Var(&p.Limit)
	cmd.Flag("max-nodes", "Maximum tree nodes for ad-hoc tree or tree-full-symbols queries.").Default("1024").Int64Var(&p.MaxNodes)
	cmd.Flag("profile-id", "Profile ID selector for ad-hoc tree or tree-full-symbols queries (repeatable).").StringsVar(&p.ProfileIDSelector)
	cmd.Flag("span-selector", "Span ID selector for ad-hoc tree or tree-full-symbols queries (repeatable).").StringsVar(&p.SpanSelector)
	cmd.Flag("trace-selector", "Trace ID selector for ad-hoc tree or tree-full-symbols queries (repeatable).").StringsVar(&p.TraceIDSelector)
	cmd.Flag("latency", "Simulated per-request object-store TTFB latency floor (e.g. 10ms, 0s).").Default("10ms").DurationVar(&p.Latency)
	cmd.Flag("bandwidth", "Simulated per-stream download bandwidth (e.g. 500Mbps, 62.5MB/s, 0 for unlimited).").Default("500Mbps").StringVar(&p.Bandwidth)
	cmd.Flag("count", "Number of independent benchmark samples to print per query.").Default("1").IntVar(&p.Count)
	cmd.Flag("benchruns", "Query executions per benchmark sample (0 runs only warmup/verification).").Default("1").IntVar(&p.BenchRuns)
	cmd.Flag("warmup", "Number of untimed warmup iterations per query before timing.").Default("1").IntVar(&p.Warmup)
	cmd.Flag("filter", "Regular expression filtering manifest query names.").StringVar(&p.Filter)
	cmd.Flag("verify", "Verify query outputs against expected_file entries in the manifest.").Default("true").BoolVar(&p.Verify)
	cmd.Flag("update-golden", "Write query outputs to expected_file entries in the manifest.").Default("false").BoolVar(&p.UpdateGolden)
	cmd.Flag("output", "Output format: bench (Go benchmark format), table, json, or yaml.").Short('o').Default(blockBenchOutputBench).EnumVar(&p.Output, blockBenchOutputBench, blockBenchOutputTable, blockBenchOutputJSON, blockBenchOutputYAML)
	cmd.Flag("cpuprofile", "Write a Go CPU profile to this file during benchmark execution.").StringVar(&p.CPUProfile)
	cmd.Flag("memprofile", "Write a Go heap allocation profile to this file after benchmark execution.").StringVar(&p.MemProfile)
	return p
}

func runBlockBench(ctx context.Context, p *blockBenchParams) (err error) {
	if p.Count < 1 {
		return errors.New("count must be at least 1")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.ManifestPath == "" && p.BlockPath == "" {
		return errors.New("specify either a <manifest> YAML file or --block")
	}

	if p.CPUProfile != "" {
		f, createErr := os.Create(p.CPUProfile)
		if createErr != nil {
			return fmt.Errorf("create cpuprofile: %w", createErr)
		}
		if startErr := pprof.StartCPUProfile(f); startErr != nil {
			_ = f.Close()
			return fmt.Errorf("start cpuprofile: %w", startErr)
		}
		defer func() {
			pprof.StopCPUProfile()
			err = errors.Join(err, f.Close())
		}()
	}

	for range p.Count {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runBlockBenchSample(ctx, p); err != nil {
			return err
		}
	}

	if p.MemProfile != "" {
		f, createErr := os.Create(p.MemProfile)
		if createErr != nil {
			return fmt.Errorf("create memprofile: %w", createErr)
		}
		runtime.GC()
		if closeErr := errors.Join(pprof.Lookup("allocs").WriteTo(f, 0), f.Close()); closeErr != nil {
			return fmt.Errorf("write memprofile: %w", closeErr)
		}
	}
	return nil
}

func runBlockBenchSample(ctx context.Context, p *blockBenchParams) (err error) {
	bandwidthBps, err := blockbench.ParseBandwidth(p.Bandwidth)
	if err != nil {
		return err
	}

	opts := blockbench.RunOptions{
		Latency:      p.Latency,
		BandwidthBps: bandwidthBps,
		Iterations:   p.BenchRuns,
		Warmup:       p.Warmup,
		Filter:       p.Filter,
		VerifyGolden: p.Verify && !p.UpdateGolden,
		UpdateGolden: p.UpdateGolden,
	}

	var suite *blockbench.SuiteResult
	if p.ManifestPath != "" {
		suite, err = blockbench.RunManifest(ctx, p.ManifestPath, p.BlockPath, opts)
		if err != nil {
			return err
		}
	} else {
		env, openErr := blockbench.OpenBlockEnv(p.BlockPath, "", blockbench.NetworkModel{
			Latency:      p.Latency,
			BandwidthBps: bandwidthBps,
		})
		if openErr != nil {
			return openErr
		}
		defer func() { err = errors.Join(err, env.Close()) }()

		adhoc := []blockbench.QueryCase{{
			Name:              p.QueryType,
			LabelSelector:     p.Query,
			QueryType:         p.QueryType,
			Step:              p.Step,
			GroupBy:           p.GroupBy,
			Limit:             p.Limit,
			MaxNodes:          p.MaxNodes,
			ProfileIDSelector: p.ProfileIDSelector,
			SpanSelector:      p.SpanSelector,
			TraceIDSelector:   p.TraceIDSelector,
		}}
		suite, err = blockbench.RunCases(ctx, env, "", adhoc, opts)
		if err != nil {
			return err
		}
	}

	return renderBlockBenchSuite(output(ctx), suite, p.Output)
}

func renderBlockBenchSuite(w io.Writer, suite *blockbench.SuiteResult, format string) error {
	switch format {
	case blockBenchOutputBench:
		if _, err := fmt.Fprintf(w, "goos: %s\ngoarch: %s\npkg: github.com/grafana/pyroscope/v2/tools/blockbench\nblock: %s\nlatency: %s\nbandwidth: %d B/s\n", runtime.GOOS, runtime.GOARCH, suite.BlockID, suite.Latency, suite.BandwidthBps); err != nil {
			return err
		}
		for _, r := range suite.Results {
			name := strings.Join(strings.Fields(r.Name), "_")
			if r.Iterations == 0 {
				if _, err := fmt.Fprintf(w, "# %s: golden %s\n", name, r.GoldenStatus); err != nil {
					return err
				}
				continue
			}
			if _, err := fmt.Fprintf(w, "BenchmarkBlock/%s/%s-%d\t%d\t%.0f ns/op\t%.0f B/op\t%.0f allocs/op\t%.2f requests/op\t%.0f range-B/op\t%.0f read-B/op\n", name, r.QueryType, runtime.GOMAXPROCS(0), r.Iterations, float64(r.Mean), r.AllocBytesOp, r.AllocsPerOp, r.RequestsPerOp, r.RangeBytesOp, r.ReadBytesOp); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintln(w, "PASS")
		return err
	case blockBenchOutputJSON:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(suite)
	case blockBenchOutputYAML:
		enc := yaml.NewEncoder(w)
		enc.SetIndent(2)
		if err := enc.Encode(suite); err != nil {
			return err
		}
		return enc.Close()
	case blockBenchOutputTable:
		_, _ = fmt.Fprintf(
			w,
			"Block: %s (%s, %d datasets, tenants=%v, latency=%s, bandwidth=%s)\n",
			suite.BlockID,
			humanize.IBytes(suite.BlockBytes),
			suite.Datasets,
			suite.Tenants,
			suite.Latency,
			blockbench.FormatBandwidth(suite.BandwidthBps),
		)
		tbl := newTableWriter(w)
		tbl.SetAutoWrapText(false)
		tbl.SetHeader([]string{
			"Query", "Type", "Iters", "Median", "Min", "Max",
			"Reqs/op", "Range/op", "Alloc/op", "Allocs/op", "Golden",
		})
		for _, r := range suite.Results {
			tbl.Append([]string{
				r.Name,
				r.QueryType,
				strconv.Itoa(r.Iterations),
				formatBenchDuration(r.Median, r.Iterations),
				formatBenchDuration(r.Min, r.Iterations),
				formatBenchDuration(r.Max, r.Iterations),
				formatBenchFloat(r.RequestsPerOp, r.Iterations),
				formatBenchBytes(r.RangeBytesOp, r.Iterations),
				formatBenchBytes(r.AllocBytesOp, r.Iterations),
				formatBenchCount(r.AllocsPerOp, r.Iterations),
				r.GoldenStatus,
			})
		}
		tbl.Render()
		return nil
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
}

func formatBenchDuration(d time.Duration, iters int) string {
	if iters == 0 {
		return "-"
	}
	return d.Round(time.Microsecond).String()
}

func formatBenchFloat(v float64, iters int) string {
	if iters == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v)
}

func formatBenchCount(v float64, iters int) string {
	if iters == 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f", v)
}

func formatBenchBytes(v float64, iters int) string {
	if iters == 0 || v < 0 {
		return "-"
	}
	return humanize.IBytes(uint64(v))
}
