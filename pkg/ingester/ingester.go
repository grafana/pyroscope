package ingester

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	"github.com/grafana/dskit/multierror"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	ingesterv1 "github.com/grafana/pyroscope/api/gen/proto/go/ingester/v1"
	pushv1 "github.com/grafana/pyroscope/api/gen/proto/go/push/v1"
	phlareobj "github.com/grafana/pyroscope/v2/pkg/objstore"
	phlareobjclient "github.com/grafana/pyroscope/v2/pkg/objstore/client"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
	phlarecontext "github.com/grafana/pyroscope/v2/pkg/pyroscope/context"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/usagestats"
	"github.com/grafana/pyroscope/v2/pkg/util"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

// +checklocksignore: Read only object
var activeTenantsStats = usagestats.NewInt("ingester_active_tenants")

type Config struct {
	LifecyclerConfig ring.LifecyclerConfig `yaml:"lifecycler,omitempty"`
}

// RegisterFlags registers the flags.
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.LifecyclerConfig.RegisterFlags(f, util.Logger)
}

func (cfg *Config) Validate() error {
	return nil
}

type Ingester struct {
	services.Service

	cfg      Config
	dbConfig phlaredb.Config
	logger   log.Logger
	// +checklocksignore: Read only field
	phlarectx context.Context

	lifecycler         *ring.Lifecycler
	subservices        *services.Manager
	subservicesWatcher *services.FailureWatcher

	// +checklocksignore: Read only field
	localBucket phlareobj.Bucket
	// +checklocksignore: Read only field
	storageBucket phlareobj.Bucket

	instancesMtx sync.RWMutex
	// +checklocks:instancesMtx
	instances map[string]*instance

	limits              Limits
	reg                 prometheus.Registerer
	usageGroupEvaluator *validation.UsageGroupEvaluator
}

type ingesterFlusherCompat struct {
	*Ingester
}

func (i *ingesterFlusherCompat) Flush() {
	_, err := i.Ingester.Flush(context.TODO(), connect.NewRequest(&ingesterv1.FlushRequest{}))
	if err != nil {
		level.Error(i.Ingester.logger).Log("msg", "flush failed", "err", err)
	}
}

func New(phlarectx context.Context, cfg Config, dbConfig phlaredb.Config, storageBucket phlareobj.Bucket, limits Limits, queryStoreAfter time.Duration) (*Ingester, error) {
	i := &Ingester{
		cfg:           cfg,
		phlarectx:     phlarectx,
		logger:        phlarecontext.Logger(phlarectx),
		reg:           phlarecontext.Registry(phlarectx),
		instances:     map[string]*instance{},
		dbConfig:      dbConfig,
		storageBucket: storageBucket,
		limits:        limits,
	}

	// initialise the local bucket client
	var (
		localBucketCfg phlareobjclient.Config
		err            error
	)
	localBucketCfg.Backend = phlareobjclient.Filesystem
	localBucketCfg.Filesystem.Directory = dbConfig.DataPath
	i.localBucket, err = phlareobjclient.NewBucket(phlarectx, localBucketCfg, "local")
	if err != nil {
		return nil, err
	}

	i.usageGroupEvaluator = validation.NewUsageGroupEvaluator(i.logger)

	i.lifecycler, err = ring.NewLifecycler(
		cfg.LifecyclerConfig,
		&ingesterFlusherCompat{i},
		"ingester",
		"ring",
		true,
		i.logger, prometheus.WrapRegistererWithPrefix("pyroscope_", i.reg))
	if err != nil {
		return nil, err
	}

	retentionPolicy := defaultRetentionPolicy()

	if dbConfig.EnforcementInterval > 0 {
		retentionPolicy.EnforcementInterval = dbConfig.EnforcementInterval
	}
	if dbConfig.MinFreeDisk > 0 {
		retentionPolicy.MinFreeDisk = dbConfig.MinFreeDisk
	}
	if dbConfig.MinDiskAvailablePercentage > 0 {
		retentionPolicy.MinDiskAvailablePercentage = dbConfig.MinDiskAvailablePercentage
	}
	if queryStoreAfter > 0 {
		retentionPolicy.Expiry = queryStoreAfter
	}

	if dbConfig.DisableEnforcement {
		i.subservices, err = services.NewManager(i.lifecycler)
	} else {
		dc := newDiskCleaner(phlarecontext.Logger(phlarectx), i, retentionPolicy, dbConfig)
		i.subservices, err = services.NewManager(i.lifecycler, dc)
	}
	if err != nil {
		return nil, fmt.Errorf("services manager: %w", err)
	}
	i.subservicesWatcher = services.NewFailureWatcher()
	i.subservicesWatcher.WatchManager(i.subservices)
	i.Service = services.NewBasicService(i.starting, i.running, i.stopping)
	return i, nil
}

func (i *Ingester) starting(ctx context.Context) error {
	return services.StartManagerAndAwaitHealthy(ctx, i.subservices)
}

func (i *Ingester) running(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-i.subservicesWatcher.Chan(): // handle lifecycler errors
		return fmt.Errorf("lifecycler failed: %w", err)
	}
}

func (i *Ingester) stopping(_ error) error {
	errs := multierror.New()
	errs.Add(services.StopManagerAndAwaitStopped(context.Background(), i.subservices))
	// stop all instances
	i.instancesMtx.RLock()
	defer i.instancesMtx.RUnlock()
	for _, inst := range i.instances {
		errs.Add(inst.Stop())
	}
	return errs.Err()
}

func (i *Ingester) getOrCreateInstance(tenantID string) (*instance, error) {
	inst, ok := i.getInstanceByID(tenantID)
	if ok {
		return inst, nil
	}

	i.instancesMtx.Lock()
	defer i.instancesMtx.Unlock()
	inst, ok = i.instances[tenantID]
	if !ok {
		var err error

		inst, err = newInstance(i.phlarectx, i.dbConfig, tenantID, i.localBucket, i.storageBucket, NewLimiter(tenantID, i.limits, i.lifecycler, i.cfg.LifecyclerConfig.RingConfig.ReplicationFactor))
		if err != nil {
			return nil, err
		}
		i.instances[tenantID] = inst
		activeTenantsStats.Set(int64(len(i.instances)))
	}
	return inst, nil
}

func (i *Ingester) hasLocalBlocks(tenantID string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(i.dbConfig.DataPath, tenantID, "local"))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

func (i *Ingester) getOrOpenInstance(tenantID string) (*instance, error) {
	inst, ok := i.getInstanceByID(tenantID)
	if ok {
		return inst, nil
	}

	i.instancesMtx.Lock()
	defer i.instancesMtx.Unlock()
	inst, ok = i.instances[tenantID]
	if ok {
		return inst, nil
	}

	hasLocalBlocks, err := i.hasLocalBlocks(tenantID)
	if err != nil {
		return nil, err
	}
	if !hasLocalBlocks {
		return nil, nil
	}

	limiter := NewLimiter(tenantID, i.limits, i.lifecycler, i.cfg.LifecyclerConfig.RingConfig.ReplicationFactor)
	inst, err = newInstance(i.phlarectx, i.dbConfig, tenantID, i.localBucket, i.storageBucket, limiter)
	if err != nil {
		return nil, err
	}

	i.instances[tenantID] = inst
	activeTenantsStats.Set(int64(len(i.instances)))
	return inst, nil
}

func (i *Ingester) getInstanceByID(id string) (*instance, bool) {
	i.instancesMtx.RLock()
	defer i.instancesMtx.RUnlock()

	inst, ok := i.instances[id]
	return inst, ok
}

func push[T any](ctx context.Context, i *Ingester, f func(*instance) (T, error)) (T, error) {
	var res T
	tenantID, err := tenant.ExtractTenantIDFromContext(ctx)
	if err != nil {
		return res, connect.NewError(connect.CodeInvalidArgument, err)
	}
	instance, err := i.getOrCreateInstance(tenantID)
	if err != nil {
		return res, connect.NewError(connect.CodeInternal, err)
	}
	return f(instance)
}

// forInstanceUnary executes the given function for the instance with the given tenant ID in the context.
func forInstanceUnary[T any](ctx context.Context, i *Ingester, f func(*instance) (*connect.Response[T], error)) (*connect.Response[T], error) {
	tenantID, err := tenant.ExtractTenantIDFromContext(ctx)
	if err != nil {
		return connect.NewResponse[T](new(T)), connect.NewError(connect.CodeInvalidArgument, err)
	}
	instance, err := i.getOrOpenInstance(tenantID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if instance != nil {
		return f(instance)
	}
	return connect.NewResponse[T](new(T)), nil
}

func forInstanceStream[Req, Resp any](ctx context.Context, i *Ingester, stream *connect.BidiStream[Req, Resp], f func(*instance) error) error {
	tenantID, err := tenant.ExtractTenantIDFromContext(ctx)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	instance, err := i.getOrOpenInstance(tenantID)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if instance != nil {
		return f(instance)
	}
	// The client blocks awaiting the response.
	if _, err = stream.Receive(); err != nil {
		if errors.Is(err, io.EOF) {
			return connect.NewError(connect.CodeCanceled, errors.New("client closed stream"))
		}
		return err
	}
	if err = stream.Send(new(Resp)); err != nil {
		return err
	}
	return stream.Send(new(Resp))
}

func (i *Ingester) evictBlock(tenantID string, b ulid.ULID, fn func() error) (err error) {
	// We lock instances map for writes to ensure that no new instances are
	// created during the procedure. Otherwise, during initialization, the
	// new PhlareDB instance may try to load a block that has already been
	// deleted, or is being deleted.
	i.instancesMtx.RLock()
	defer i.instancesMtx.RUnlock()
	// The map only contains PhlareDB instances that has been initialized since
	// the process start, therefore there is no guarantee that we will find the
	// discovered candidate block there. If it is the case, we have to ensure that
	// the block won't be accessed, before and during deleting it from the disk.
	var evicted bool
	if tenantInstance, ok := i.instances[tenantID]; ok {
		if evicted, err = tenantInstance.Evict(b, fn); err != nil {
			return fmt.Errorf("failed to evict block %s/%s: %w", tenantID, b, err)
		}
	}
	// If the instance is not found, or the querier is not aware of the block,
	// and thus the callback has not been invoked, do it now.
	if !evicted {
		return fn()
	}
	return nil
}

func (i *Ingester) Push(ctx context.Context, req *connect.Request[pushv1.PushRequest]) (*connect.Response[pushv1.PushResponse], error) {
	return push(ctx, i, func(instance *instance) (*connect.Response[pushv1.PushResponse], error) {
		usageGroups := i.limits.DistributorUsageGroups(instance.tenantID)

		for _, series := range req.Msg.Series {
			groups := i.usageGroupEvaluator.GetMatch(instance.tenantID, usageGroups, series.Labels)

			for _, sample := range series.Samples {
				err := pprof.FromBytes(sample.RawProfile, func(p *profilev1.Profile, size int) error {
					id, err := uuid.Parse(sample.ID)
					if err != nil {
						return err
					}
					if err = instance.Ingest(ctx, p, id, series.Annotations, series.Labels...); err != nil {
						reason := validation.ReasonOf(err)
						if reason != validation.Unknown {
							validation.DiscardedProfiles.WithLabelValues(string(reason), instance.tenantID).Add(float64(1))
							validation.DiscardedBytes.WithLabelValues(string(reason), instance.tenantID).Add(float64(size))
							groups.CountDiscardedBytes(string(reason), int64(size))

							switch validation.ReasonOf(err) {
							case validation.SeriesLimit:
								return connect.NewError(connect.CodeResourceExhausted, err)
							}
						}
					}
					return err
				})
				if err != nil {
					return nil, err
				}
			}
		}
		return connect.NewResponse(&pushv1.PushResponse{}), nil
	})
}

func (i *Ingester) Flush(ctx context.Context, req *connect.Request[ingesterv1.FlushRequest]) (*connect.Response[ingesterv1.FlushResponse], error) {
	i.instancesMtx.RLock()
	defer i.instancesMtx.RUnlock()
	for _, inst := range i.instances {
		if err := inst.Flush(ctx, true, "api"); err != nil {
			return nil, err
		}
	}

	return connect.NewResponse(&ingesterv1.FlushResponse{}), nil
}

func (i *Ingester) TransferOut(ctx context.Context) error {
	return ring.ErrTransferDisabled
}

// CheckReady is used to indicate to k8s when the ingesters are ready for
// the addition removal of another ingester. Returns 204 when the ingester is
// ready, 500 otherwise.
func (i *Ingester) CheckReady(ctx context.Context) error {
	if s := i.State(); s != services.Running && s != services.Stopping {
		return fmt.Errorf("ingester not ready: %v", s)
	}
	err := i.lifecycler.CheckReady(ctx)
	if err != nil && err.Error() == fmt.Sprintf("waiting for %v after being ready", i.cfg.LifecyclerConfig.MinReadyDuration) {
		return fmt.Errorf("%w (the wait slows rolling updates so the rest of the cluster can pick up this instance; set -ingester.min-ready-duration=0 to disable it, which is safe for local or single-instance setups)", err)
	}
	return err
}
