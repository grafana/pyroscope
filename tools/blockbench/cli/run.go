package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/alecthomas/kingpin/v2"
	"github.com/olekukonko/tablewriter"
)

// Run parses command-line arguments and executes block benchmarks.
func Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		_, err := fmt.Fprint(output(ctx), examples)
		return err
	}
	app := kingpin.New("blockbench", "Benchmark and verify queries against local Pyroscope blocks.")
	cmd := app.Command("run", "Run a block benchmark manifest or ad-hoc query.").Default()
	params := addBlockBenchParams(cmd)
	if _, err := app.Parse(args); err != nil {
		return err
	}
	return runBlockBench(ctx, params)
}

type outputKey struct{}

func withOutput(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, outputKey{}, w)
}

func output(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(outputKey{}).(io.Writer); ok {
		return w
	}
	return os.Stdout
}

func newTableWriter(w io.Writer) *tablewriter.Table {
	t := tablewriter.NewWriter(w)
	t.SetAutoFormatHeaders(false)
	return t
}
