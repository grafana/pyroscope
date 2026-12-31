package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/grpcclient"
	"github.com/grafana/dskit/services"
	"github.com/parquet-go/parquet-go"
	"github.com/prometheus/prometheus/model/labels"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	metastorev1 "github.com/grafana/pyroscope/api/gen/proto/go/metastore/v1"
	"github.com/grafana/pyroscope/v2/pkg/block"
	metastoreclient "github.com/grafana/pyroscope/v2/pkg/metastore/client"
	"github.com/grafana/pyroscope/v2/pkg/metastore/discovery"
	phlaremodel "github.com/grafana/pyroscope/v2/pkg/model"
	phlareobj "github.com/grafana/pyroscope/v2/pkg/objstore"
	"github.com/grafana/pyroscope/v2/pkg/operations"
	schemav1 "github.com/grafana/pyroscope/v2/pkg/phlaredb/schemas/v1"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb/symdb"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
)

type replayDumpParams struct {
	*bucketParams
	ReplayBucket *bucketParams

	MetastoreAddress string
	Tenant           string
	Query            string
	From             string
	To               string
	Output           string
	OutputObject     string
	SkipIfExists     bool
	Force            bool
	AnonymizeSalt    string
}

func addReplayDumpParams(cmd commander) *replayDumpParams {
	params := &replayDumpParams{}
	params.bucketParams = addBucketParams(cmd)
	params.ReplayBucket = addReplayBucketParams(cmd)

	cmd.Flag("metastore.address", "Address of the source cell's metastore (host:port). Accepts a comma-separated list of peers.").
		Default("localhost:9095").StringVar(&params.MetastoreAddress)
	// NOTE: only a single tenant is supported for now. The replay push side
	// sends everything to one destination tenant (X-Scope-OrgID), so dumping
	// multiple tenants at once would silently merge them into one on replay.
	cmd.Flag("tenant-id", "Tenant ID to dump from the source cell. Only a single tenant is supported for now.").
		Required().StringVar(&params.Tenant)
	cmd.Flag("query", "Label selector to query.").Default("{}").StringVar(&params.Query)
	cmd.Flag("from", "Beginning of the dump window.").Default("now-1h").StringVar(&params.From)
	cmd.Flag("to", "End of the dump window.").Default("now").StringVar(&params.To)
	cmd.Flag("output", "Path to write the replay dump file to. Exactly one of --output and --output-object is required.").Short('o').StringVar(&params.Output)
	cmd.Flag("output-object", "Object name to write the replay dump to in the bucket configured with the --replay.storage.* flags. Exactly one of --output and --output-object is required.").StringVar(&params.OutputObject)
	cmd.Flag("skip-if-exists", "Exit successfully without dumping if the output already exists. Cannot be combined with --force.").BoolVar(&params.SkipIfExists)
	cmd.Flag("force", "Overwrite the output file if it already exists.").Short('f').Default("false").BoolVar(&params.Force)
	cmd.Flag("anonymize-salt", "Anonymize labels and symbols with this salt (64-character SHA-256 hex hashes); preserve profile-type labels. An empty salt disables anonymization.").StringVar(&params.AnonymizeSalt)
	return params
}

func (p *replayDumpParams) parseFromTo() (from, to time.Time, err error) {
	from, err = operations.ParseTime(p.From)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("failed to parse from: %w", err)
	}
	to, err = operations.ParseTime(p.To)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("failed to parse to: %w", err)
	}
	if to.Before(from) {
		return time.Time{}, time.Time{}, fmt.Errorf("from (%s) cannot be after to (%s)", from, to)
	}
	return from, to, nil
}

type flagPrefixCommander struct {
	commander
	prefix string
}

func (c flagPrefixCommander) Flag(name, help string) *kingpin.FlagClause {
	return c.commander.Flag(c.prefix+name, help)
}

func addReplayBucketParams(cmd commander) *bucketParams {
	return addBucketParams(flagPrefixCommander{commander: cmd, prefix: "replay."})
}

// newMetastoreClient builds a metastore client from a comma-separated list of
// addresses. It relies on plaintext (non-TLS) gRPC, matching the default
// configuration of the metastore.
func newMetastoreClient(ctx context.Context, address string) (*metastoreclient.Client, error) {
	disc, err := discovery.NewDiscovery(logger, address, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create metastore discovery: %w", err)
	}

	// Populate default gRPC client settings (e.g. max message sizes), as the
	// zero-value grpcclient.Config has them disabled (set to 0).
	var grpcClientConfig grpcclient.Config
	grpcClientConfig.RegisterFlags(flag.NewFlagSet("", flag.ContinueOnError))

	client := metastoreclient.New(logger, grpcClientConfig, disc)
	if err := services.StartAndAwaitRunning(ctx, client.Service()); err != nil {
		return nil, fmt.Errorf("failed to start metastore client: %w", err)
	}
	return client, nil
}

func replayDump(ctx context.Context, params *replayDumpParams) (err error) {
	if (params.Output == "") == (params.OutputObject == "") {
		return errors.New("exactly one of --output and --output-object is required")
	}
	if params.SkipIfExists && params.Force {
		return errors.New("--skip-if-exists and --force are mutually exclusive")
	}
	from, to, err := params.parseFromTo()
	if err != nil {
		return err
	}

	matchers, err := phlaremodel.ParseMetricSelector(params.Query)
	if err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}

	anonymizer := replayAnonymizer(params.AnonymizeSalt)
	header := anonymizer.header(replayHeader{
		SourceQuery: params.Query,
		Tenants:     []string{params.Tenant},
		From:        from.UnixMilli(),
		To:          to.UnixMilli(),
		CreatedAt:   time.Now().UnixMilli(),
	})
	level.Info(logger).Log("msg", "starting replay dump",
		"metastore", params.MetastoreAddress, "tenant", params.Tenant,
		"query", params.Query, "from", from, "to", to, "output", params.outputName())

	var replayBucket phlareobj.Bucket
	if params.OutputObject != "" {
		replayBucket, err = params.ReplayBucket.initClient(ctx)
		if err != nil {
			return fmt.Errorf("failed to create replay bucket client: %w", err)
		}
	}
	exists, err := replayDumpExists(ctx, params, replayBucket)
	if err != nil {
		return err
	}
	if exists {
		if params.SkipIfExists {
			level.Info(logger).Log("msg", "replay dump already exists, skipping", "output", params.outputName())
			return nil
		}
		if !params.Force {
			return fmt.Errorf("output %s already exists (use --force to overwrite or --skip-if-exists to skip)", params.outputName())
		}
	}

	bucket, err := params.initClient(ctx)
	if err != nil {
		return fmt.Errorf("failed to create bucket client: %w", err)
	}

	mc, err := newMetastoreClient(ctx, params.MetastoreAddress)
	if err != nil {
		return err
	}
	defer func() {
		_ = services.StopAndAwaitTerminated(context.Background(), mc.Service())
	}()

	resp, err := mc.QueryMetadata(ctx, &metastorev1.QueryMetadataRequest{
		TenantId:  []string{params.Tenant},
		StartTime: from.UnixMilli(),
		EndTime:   to.UnixMilli(),
		Query:     params.Query,
	})
	if err != nil {
		return fmt.Errorf("failed to query metastore: %w", err)
	}
	level.Info(logger).Log("msg", "found blocks matching query", "count", len(resp.Blocks))

	// Write to a temporary file alongside the destination and atomically
	// rename it into place only on success, so a failed or interrupted dump
	// never leaves a partial/corrupt file at the destination path.
	outDir, outName := filepath.Dir(params.Output), filepath.Base(params.Output)
	if replayBucket != nil {
		outDir, outName = os.TempDir(), filepath.Base(params.OutputObject)
	}
	f, err := os.CreateTemp(outDir, outName+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary output file: %w", err)
	}
	tmpName := f.Name()
	renamed := false
	defer func() {
		_ = f.Close()
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	rw, err := newReplayWriter(f, header)
	if err != nil {
		return fmt.Errorf("failed to write replay header: %w", err)
	}

	startNanos := from.UnixNano()
	endNanos := to.UnixNano()

	totalProfiles, err := dumpBlocks(ctx, bucket, resp.Blocks, matchers, startNanos, endNanos, rw, outDir, anonymizer)
	if err != nil {
		return err
	}

	if err := rw.Flush(); err != nil {
		return fmt.Errorf("failed to flush replay dump: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close temporary output file: %w", err)
	}
	if replayBucket != nil {
		if err := uploadReplayDump(ctx, replayBucket, params.OutputObject, tmpName); err != nil {
			return err
		}
	} else {
		if err := os.Rename(tmpName, params.Output); err != nil {
			return fmt.Errorf("failed to move dump into place: %w", err)
		}
		renamed = true
	}

	level.Info(logger).Log("msg", "replay dump complete",
		"blocks", len(resp.Blocks), "profiles", totalProfiles, "output", params.outputName())
	return nil
}

func (p *replayDumpParams) outputName() string {
	if p.OutputObject != "" {
		return "object:" + p.OutputObject
	}
	return p.Output
}

func replayDumpExists(ctx context.Context, params *replayDumpParams, replayBucket phlareobj.Bucket) (bool, error) {
	if replayBucket != nil {
		exists, err := replayBucket.Exists(ctx, params.OutputObject)
		if err != nil {
			return false, fmt.Errorf("failed to check replay object %s: %w", params.OutputObject, err)
		}
		return exists, nil
	}
	if _, err := os.Stat(params.Output); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("failed to stat output file: %w", err)
	}
	return false, nil
}

func uploadReplayDump(ctx context.Context, bucket phlareobj.Bucket, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open dump for upload: %w", err)
	}
	defer f.Close()
	if err := bucket.Upload(ctx, name, f); err != nil {
		return fmt.Errorf("failed to upload replay dump to %s: %w", name, err)
	}
	return nil
}

func dumpBlock(
	ctx context.Context,
	bucket phlareobj.Bucket,
	md *metastorev1.BlockMeta,
	matchers []*labels.Matcher,
	startNanos, endNanos int64,
	rw replayRecordWriter,
	anonymizer replayAnonymizer,
) (int, error) {
	obj := block.NewObject(bucket, md)

	var count int
	for _, dsMeta := range md.Datasets {
		if block.DatasetFormat(dsMeta.Format) != block.DatasetFormat0 {
			// Skip tenant-wide dataset index entries: they do not carry
			// profile/tsdb/symbol sections of their own.
			continue
		}
		n, err := dumpDataset(ctx, obj, dsMeta, matchers, startNanos, endNanos, rw, anonymizer)
		if err != nil {
			return count, err
		}
		count += n
	}
	return count, nil
}

func dumpDataset(
	ctx context.Context,
	obj *block.Object,
	dsMeta *metastorev1.Dataset,
	matchers []*labels.Matcher,
	startNanos, endNanos int64,
	rw replayRecordWriter,
	anonymizer replayAnonymizer,
) (int, error) {
	ds := block.NewDataset(dsMeta, obj)
	if err := ds.Open(ctx, block.SectionTSDB, block.SectionProfiles, block.SectionSymbols); err != nil {
		return 0, fmt.Errorf("failed to open dataset: %w", err)
	}

	var columns schemav1.SampleColumns
	if err := columns.Resolve(ds.Profiles().Schema()); err != nil {
		_ = ds.Close()
		return 0, fmt.Errorf("failed to resolve sample columns: %w", err)
	}

	it, err := block.NewProfileRowIterator(ds)
	if err != nil {
		_ = ds.Close()
		return 0, fmt.Errorf("failed to create profile row iterator: %w", err)
	}
	defer it.Close()

	// Keep each full symbol partition (including its stacktrace trees) loaded
	// until all rows have been processed. Rows are series-, not partition-ordered.
	symbols := &replaySymbols{source: ds.Symbols(), partitions: make(map[uint64]symdb.PartitionReader), anonymizer: anonymizer}
	defer symbols.Close()

	var count int
	for it.Next() {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		entry := it.At()

		if entry.Timestamp < startNanos || entry.Timestamp > endNanos {
			continue
		}
		if !matchesAll(matchers, entry.Labels) {
			continue
		}

		pprofBytes, err := buildPprofForRow(ctx, symbols, &columns, entry, anonymizer)
		if err != nil {
			// Skip individual profiles that fail to reconstruct/marshal rather
			// than aborting the whole dump: a best-effort dump of the
			// remaining profiles is more useful than none.
			level.Warn(logger).Log("msg", "skipping profile that failed to reconstruct",
				"timestamp", entry.Timestamp, "labels", anonymizer.labels(entry.Labels).ToPrometheusLabels().String(), "err", err)
			continue
		}

		if err := rw.WriteRecord(replayRecord{
			Labels:         anonymizer.labels(entry.Labels),
			TimestampNanos: entry.Timestamp,
			Pprof:          pprofBytes,
		}); err != nil {
			return count, fmt.Errorf("failed to write replay record: %w", err)
		}
		count++
	}
	if err := it.Err(); err != nil {
		return count, fmt.Errorf("failed to iterate profiles: %w", err)
	}
	return count, nil
}

func matchesAll(matchers []*labels.Matcher, ls phlaremodel.Labels) bool {
	for _, m := range matchers {
		if !m.Matches(ls.Get(m.Name)) {
			return false
		}
	}
	return true
}

// buildPprofForRow reconstructs a standalone pprof profile (gzip-compressed
// bytes) from a single profile row, resolving its stack traces via the
// dataset's symbol table. Rows without span or trace IDs use a new
// symdb.Resolver per profile, as documented on symdb.Resolver.
func buildPprofForRow(
	ctx context.Context,
	symbols symdb.SymbolsReader,
	columns *schemav1.SampleColumns,
	entry block.ProfileEntry,
	anonymizer replayAnonymizer,
) ([]byte, error) {
	var stacktraceIDs, values []parquet.Value
	entry.Row.ForStacktraceIdsAndValues(func(s, v []parquet.Value) {
		stacktraceIDs, values = s, v
	})

	var profile *googlev1.Profile
	var err error
	partition := entry.Row.StacktracePartitionID()
	if spans, traces := replaySampleIDs(entry.Row, columns, len(stacktraceIDs)); spans != nil || traces != nil {
		profile, err = buildPprofWithSampleIDs(ctx, symbols, partition, stacktraceIDs, values, spans, traces, anonymizer)
	} else {
		resolver := symdb.NewResolver(ctx, symbols)
		defer resolver.Release()
		resolver.AddSamplesFromParquetRow(partition, stacktraceIDs, values)
		profile, err = resolver.Pprof()
	}
	if err != nil {
		return nil, err
	}

	if profileType := entry.Labels.Get(phlaremodel.LabelNameProfileType); profileType != "" {
		if t, err := phlaremodel.ParseProfileTypeSelector(profileType); err == nil {
			pprof.SetProfileMetadata(profile, t, entry.Timestamp, 0)
		}
	}
	profile.TimeNanos = entry.Timestamp

	data, err := pprof.Marshal(profile, true)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal reconstructed pprof: %w", err)
	}
	return data, nil
}

// replaySampleIDs returns the span and trace IDs of n samples, or nil when no
// sample has one. Missing IDs are zero.
func replaySampleIDs(row schemav1.ProfileRow, columns *schemav1.SampleColumns, n int) (spans []uint64, traces [][16]byte) {
	spanColumn, traceColumn := -1, -1
	if columns.HasSpanID() {
		spanColumn = columns.SpanID.ColumnIndex
	}
	if columns.HasTraceID() {
		traceColumn = columns.TraceID.ColumnIndex
	}
	var spanIdx, traceIdx int
	for _, v := range row {
		switch v.Column() {
		case spanColumn:
			i := spanIdx
			spanIdx++
			if v.IsNull() || i >= n || v.Uint64() == 0 {
				continue
			}
			if spans == nil {
				spans = make([]uint64, n)
			}
			spans[i] = v.Uint64()
		case traceColumn:
			i := traceIdx
			traceIdx++
			if v.IsNull() || i >= n || len(v.ByteArray()) != 16 {
				continue
			}
			if traces == nil {
				traces = make([][16]byte, n)
			}
			copy(traces[i][:], v.ByteArray())
		}
	}
	return spans, traces
}

type replaySampleKey struct {
	stacktraceID uint32
	spanID       uint64
	traceID      [16]byte
}

// buildPprofWithSampleIDs keeps samples with distinct span or trace IDs apart
// and restores the span_id and trace_id labels that ingestion reads.
func buildPprofWithSampleIDs(
	ctx context.Context,
	symbols symdb.SymbolsReader,
	partition uint64,
	stacktraceIDs, values []parquet.Value,
	spans []uint64,
	traces [][16]byte,
	anonymizer replayAnonymizer,
) (*googlev1.Profile, error) {
	p, err := symbols.Partition(ctx, partition)
	if err != nil {
		return nil, err
	}
	defer p.Release()
	s := p.Symbols()

	// The builder emits one sample per stack trace, in the appender's order.
	appender := symdb.NewSampleAppender()
	for i, sid := range stacktraceIDs {
		appender.Append(sid.Uint32(), values[i].Uint64())
	}
	profile, err := s.Pprof(ctx, appender, 0, symdb.SelectStackTraces(s, nil))
	if err != nil {
		return nil, err
	}
	ids := appender.Samples().StacktraceIDs
	if len(ids) != len(profile.Sample) {
		return nil, fmt.Errorf("resolved %d samples for %d stack traces", len(profile.Sample), len(ids))
	}
	locations := make(map[uint32][]uint64, len(ids))
	for i, sid := range ids {
		if profile.Sample[i] != nil {
			locations[sid] = profile.Sample[i].LocationId
		}
	}

	labelKey := func(name string) int64 {
		if i := pprof.LabelID(profile, name); i > 0 {
			return i
		}
		profile.StringTable = append(profile.StringTable, name)
		return int64(len(profile.StringTable) - 1)
	}
	spanKey, traceKey := labelKey(pprof.SpanIDLabelName), labelKey(pprof.TraceIDLabelName)
	strs := make(map[string]int64)
	str := func(v string) int64 {
		if i, ok := strs[v]; ok {
			return i
		}
		i := int64(len(profile.StringTable))
		profile.StringTable = append(profile.StringTable, v)
		strs[v] = i
		return i
	}

	samples := make(map[replaySampleKey]*googlev1.Sample, len(stacktraceIDs))
	profile.Sample = profile.Sample[:0]
	for i, sid := range stacktraceIDs {
		locs, ok := locations[sid.Uint32()]
		if !ok || values[i].Int64() == 0 {
			continue
		}
		key := replaySampleKey{stacktraceID: sid.Uint32()}
		if spans != nil {
			key.spanID = spans[i]
		}
		if traces != nil {
			key.traceID = traces[i]
		}
		if sample, ok := samples[key]; ok {
			sample.Value[0] += values[i].Int64()
			continue
		}
		sample := &googlev1.Sample{LocationId: locs, Value: []int64{values[i].Int64()}}
		if key.spanID != 0 {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], key.spanID)
			sample.Label = append(sample.Label, &googlev1.Label{
				Key: spanKey,
				Str: str(anonymizer.sampleID(hex.EncodeToString(b[:]))),
			})
		}
		if key.traceID != ([16]byte{}) {
			sample.Label = append(sample.Label, &googlev1.Label{
				Key: traceKey,
				Str: str(anonymizer.sampleID(hex.EncodeToString(key.traceID[:]))),
			})
		}
		samples[key] = sample
		profile.Sample = append(profile.Sample, sample)
	}
	return profile, nil
}
