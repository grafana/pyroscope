package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	gprofile "github.com/google/pprof/profile"
	"github.com/grafana/dskit/runutil"
	"github.com/klauspost/compress/gzip"
	"github.com/olekukonko/tablewriter"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
)

const (
	outputConsole = "console"
	outputPprof   = "pprof="
	outputJSON    = "json"
)

func newTableWriter(w io.Writer) *tablewriter.Table {
	t := tablewriter.NewWriter(w)
	t.SetAutoFormatHeaders(false)
	return t
}

func outputSeries(ctx context.Context, result []*typesv1.Labels, format string, from, to time.Time) error {
	switch format {
	case outputJSON:
		return outputSeriesJSON(ctx, result, from, to)
	default:
		return outputSeriesTable(ctx, result)
	}
}

func outputSeriesJSON(ctx context.Context, result []*typesv1.Labels, from, to time.Time) error {
	type jsonOutput struct {
		From   time.Time           `json:"from"`
		To     time.Time           `json:"to"`
		Series []map[string]string `json:"series"`
	}
	out := jsonOutput{
		From:   from,
		To:     to,
		Series: make([]map[string]string, len(result)),
	}
	for i, s := range result {
		m := make(map[string]string, len(s.Labels))
		for _, l := range s.Labels {
			m[l.Name] = l.Value
		}
		out.Series[i] = m
	}
	enc := json.NewEncoder(output(ctx))
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func outputSeriesTable(ctx context.Context, result []*typesv1.Labels) error {
	if len(result) == 0 {
		return nil
	}

	// Collect all unique label names in a stable order.
	seen := make(map[string]struct{})
	var colNames []string
	for _, s := range result {
		for _, l := range s.Labels {
			if _, ok := seen[l.Name]; !ok {
				seen[l.Name] = struct{}{}
				colNames = append(colNames, l.Name)
			}
		}
	}
	sort.Strings(colNames)

	table := newTableWriter(output(ctx))
	table.SetHeader(colNames)
	for _, s := range result {
		vals := make(map[string]string, len(s.Labels))
		for _, l := range s.Labels {
			vals[l.Name] = l.Value
		}
		row := make([]string, len(colNames))
		for i, name := range colNames {
			row[i] = vals[name]
		}
		table.Append(row)
	}
	table.Render()
	return nil
}

func outputMergeProfile(ctx context.Context, outputFlag string, force bool, profile *googlev1.Profile) error {
	if outputFlag == outputConsole {
		buf, err := profile.MarshalVT()
		if err != nil {
			return fmt.Errorf("failed to marshal protobuf: %w", err)
		}

		p, err := gprofile.Parse(bytes.NewReader(buf))
		if err != nil {
			return fmt.Errorf("failed to parse profile: %w", err)
		}

		fmt.Fprintln(output(ctx), p.String())
		return nil

	}

	if strings.HasPrefix(outputFlag, outputPprof) {
		filePath := strings.TrimPrefix(outputFlag, outputPprof)
		if filePath == "" {
			return errors.New("no file path specified after pprof=")
		}
		buf, err := profile.MarshalVT()
		if err != nil {
			return fmt.Errorf("failed to marshal protobuf: %w", err)
		}

		// open new file, fail when the file already exists unless force is set
		flags := os.O_RDWR | os.O_CREATE
		if force {
			flags |= os.O_TRUNC
		} else {
			flags |= os.O_EXCL
		}
		f, err := os.OpenFile(filePath, flags, 0644)
		if err != nil {
			return fmt.Errorf("failed to create pprof file: %w", err)
		}
		return writePprof(f, buf)
	}

	return fmt.Errorf("unknown output %s", outputFlag)
}

// writePprof writes buf gzipped to w and closes w.
// The result is named because the deferred closes add their errors to it.
func writePprof(w io.WriteCloser, buf []byte) (err error) {
	defer runutil.CloseWithErrCapture(&err, w, "failed to close pprof file")

	gzipWriter := gzip.NewWriter(w)
	defer runutil.CloseWithErrCapture(&err, gzipWriter, "failed to close pprof gzip writer")

	if _, err := io.Copy(gzipWriter, bytes.NewReader(buf)); err != nil {
		return fmt.Errorf("failed to write pprof: %w", err)
	}

	return nil
}
