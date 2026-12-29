package pyroscope

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/gorilla/mux"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/grpcutil"
	"github.com/grafana/dskit/kv/memberlist"
	dslog "github.com/grafana/dskit/log"
	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/runtimeconfig"
	"github.com/grafana/dskit/server"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/signals"
	"github.com/grafana/dskit/spanlogger"
	"github.com/grafana/pyroscope-go"
	"github.com/grafana/pyroscope-go/upstream/remote"
	grpcgw "github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/version"
	"github.com/samber/lo"
	"google.golang.org/grpc/health"

	"github.com/grafana/pyroscope/v2/pkg/api"
	apiversion "github.com/grafana/pyroscope/v2/pkg/api/version"
	"github.com/grafana/pyroscope/v2/pkg/cfg"
	"github.com/grafana/pyroscope/v2/pkg/compactionworker"
	"github.com/grafana/pyroscope/v2/pkg/compactor"
	"github.com/grafana/pyroscope/v2/pkg/debuginfo"
	"github.com/grafana/pyroscope/v2/pkg/distributor"
	"github.com/grafana/pyroscope/v2/pkg/distributor/writepath"
	"github.com/grafana/pyroscope/v2/pkg/embedded/grafana"
	"github.com/grafana/pyroscope/v2/pkg/frontend"
	asyncquery "github.com/grafana/pyroscope/v2/pkg/frontend/async"
	"github.com/grafana/pyroscope/v2/pkg/frontend/readpath/queryfrontend"
	"github.com/grafana/pyroscope/v2/pkg/frontend/readpath/queryfrontend/diagnostics"
	"github.com/grafana/pyroscope/v2/pkg/ingester"
	"github.com/grafana/pyroscope/v2/pkg/metastore"
	metastoreadmin "github.com/grafana/pyroscope/v2/pkg/metastore/admin"
	metastoreclient "github.com/grafana/pyroscope/v2/pkg/metastore/client"
	phlareobj "github.com/grafana/pyroscope/v2/pkg/objstore"
	objstoreclient "github.com/grafana/pyroscope/v2/pkg/objstore/client"
	"github.com/grafana/pyroscope/v2/pkg/operations/v2/querydiagnostics"
	"github.com/grafana/pyroscope/v2/pkg/phlaredb"
	"github.com/grafana/pyroscope/v2/pkg/profiledump"
	"github.com/grafana/pyroscope/v2/pkg/querier"
	"github.com/grafana/pyroscope/v2/pkg/querier/worker"
	"github.com/grafana/pyroscope/v2/pkg/querybackend"
	querybackendclient "github.com/grafana/pyroscope/v2/pkg/querybackend/client"
	"github.com/grafana/pyroscope/v2/pkg/scheduler"
	"github.com/grafana/pyroscope/v2/pkg/scheduler/schedulerdiscovery"
	"github.com/grafana/pyroscope/v2/pkg/segmentwriter"
	segmentwriterclient "github.com/grafana/pyroscope/v2/pkg/segmentwriter/client"
	placement "github.com/grafana/pyroscope/v2/pkg/segmentwriter/client/distributor/placement/adaptiveplacement"
	"github.com/grafana/pyroscope/v2/pkg/settings"
	recordingrulesclient "github.com/grafana/pyroscope/v2/pkg/settings/recording/client"
	"github.com/grafana/pyroscope/v2/pkg/storegateway"
	"github.com/grafana/pyroscope/v2/pkg/tenant"
	"github.com/grafana/pyroscope/v2/pkg/tracing"
	"github.com/grafana/pyroscope/v2/pkg/usagestats"
	"github.com/grafana/pyroscope/v2/pkg/util"
	"github.com/grafana/pyroscope/v2/pkg/util/cli"
	httputil "github.com/grafana/pyroscope/v2/pkg/util/http"
	"github.com/grafana/pyroscope/v2/pkg/validation"
	"github.com/grafana/pyroscope/v2/pkg/validation/exporter"
)

type Config struct {
	Target            flagext.StringSliceCSV  `yaml:"target,omitempty"`
	API               api.Config              `yaml:"api"`
	Server            server.Config           `yaml:"server,omitempty"`
	Metastore         metastore.Config        `yaml:"metastore"`
	Distributor       distributor.Config      `yaml:"distributor,omitempty"`
	Frontend          frontend.Config         `yaml:"frontend,omitempty"`
	QueryBackend      querybackend.Config     `yaml:"query_backend"`
	AdaptivePlacement placement.Config        `yaml:"adaptive_placement"`
	Worker            worker.Config           `yaml:"frontend_worker"`
	LimitsConfig      validation.Limits       `yaml:"limits"`
	SegmentWriter     segmentwriter.Config    `yaml:"segment_writer"`
	MemberlistKV      memberlist.KVConfig     `yaml:"memberlist"`
	PhlareDB          phlaredb.Config         `yaml:"pyroscopedb,omitempty"`
	Tracing           tracing.Config          `yaml:"tracing"`
	OverridesExporter exporter.Config         `yaml:"overrides_exporter"`
	RuntimeConfig     runtimeconfig.Config    `yaml:"runtime_config"`
	ProfileDump       profiledump.Config      `yaml:"profile_dump"`
	CompactionWorker  compactionworker.Config `yaml:"compaction_worker"`
	TenantSettings    settings.Config         `yaml:"tenant_settings"`

	Storage       StorageConfig       `yaml:"storage"`
	SelfProfiling SelfProfilingConfig `yaml:"self_profiling,omitempty"`

	MultitenancyEnabled bool              `yaml:"multitenancy_enabled,omitempty"`
	Analytics           usagestats.Config `yaml:"analytics"`
	ShowBanner          bool              `yaml:"show_banner,omitempty"`
	ShutdownDelay       time.Duration     `yaml:"shutdown_delay,omitempty"`
	ArchitectureStorage StorageLayer      `yaml:"architecture_storage,omitempty"`

	AdminServer     AdminServerConfig `yaml:"admin_server,omitempty"`
	EmbeddedGrafana grafana.Config    `yaml:"embedded_grafana,omitempty"`

	ConfigFile      string `yaml:"-"`
	ConfigExpandEnv bool   `yaml:"-"`
	// ConfigFileHash is the hex encoded sha256 of the config file, set when the
	// file is loaded, and exposed as pyroscope_config_hash.
	ConfigFileHash string `yaml:"-"`

	DebugInfo debuginfo.Config    `yaml:"-"`
	SetFlags  map[string]struct{} `yaml:"-"`

	// Legacy v1
	Querier        querier.Config      `yaml:"querier,omitempty"`
	Ingester       ingester.Config     `yaml:"ingester,omitempty"`
	Compactor      compactor.Config    `yaml:"compactor"`
	StoreGateway   storegateway.Config `yaml:"store_gateway,omitempty"`
	QueryScheduler scheduler.Config    `yaml:"query_scheduler"`
}

func newDefaultConfig() *Config {
	defaultConfig := &Config{}
	defaultFS := flag.NewFlagSet("", flag.PanicOnError)
	defaultConfig.RegisterFlags(defaultFS)
	return defaultConfig
}

type StorageConfig struct {
	Bucket objstoreclient.Config `yaml:",inline"`
}

func (c *StorageConfig) RegisterFlags(f *flag.FlagSet) {
	c.Bucket.RegisterFlagsWithPrefix("storage.", f)
}

// AdminServerMode controls how the optional admin HTTP server behaves.
type AdminServerMode string

const (
	// AdminServerDisabled is the default: no secondary server, all routes on the main port.
	AdminServerDisabled AdminServerMode = "disabled"
	// AdminServerAdditional starts the admin server and registers operational
	// routes on both ports (main port keeps them too).
	AdminServerAdditional AdminServerMode = "additional"
	// AdminServerExclusive starts the admin server and moves operational routes
	// exclusively to it, removing them from the main port.
	AdminServerExclusive AdminServerMode = "exclusive"
)

func (m AdminServerMode) IsEnabled() bool {
	return m == AdminServerAdditional || m == AdminServerExclusive
}

func (m *AdminServerMode) String() string { return string(*m) }
func (m *AdminServerMode) Set(v string) error {
	switch AdminServerMode(v) {
	case AdminServerDisabled, AdminServerAdditional, AdminServerExclusive:
		*m = AdminServerMode(v)
		return nil
	default:
		return fmt.Errorf("invalid admin-server mode %q: must be disabled, additional, or exclusive", v)
	}
}

// AdminServerConfig configures an optional secondary HTTP server that exposes
// metrics, pprof/debug and admin/ops endpoints on a separate port so they can be
// firewalled independently from the public-facing API port.
type AdminServerConfig struct {
	Mode        AdminServerMode `yaml:"mode"`
	HTTPAddress string          `yaml:"http_listen_address"`
	HTTPPort    int             `yaml:"http_listen_port"`
}

func (c *AdminServerConfig) RegisterFlags(f *flag.FlagSet) {
	c.Mode = AdminServerDisabled
	f.Var(&c.Mode, "admin-server.mode",
		"Controls the admin server for metrics, pprof and admin endpoints. "+
			"'disabled': all routes on the main port (default). "+
			"'additional': admin server started, operational routes served on both ports. "+
			"'exclusive': admin server started, operational routes removed from main port.")
	f.StringVar(&c.HTTPAddress, "admin-server.http-listen-address", "localhost",
		"Address for the admin HTTP server. Defaults to localhost so the port is not exposed externally. Use :: or 0.0.0.0 to listen on all interfaces.")
	f.IntVar(&c.HTTPPort, "admin-server.http-listen-port", 4042,
		"Port for the admin HTTP server (metrics, pprof, admin).")
}

type SelfProfilingConfig struct {
	DisablePush          bool   `yaml:"disable_push,omitempty"`
	MutexProfileFraction int    `yaml:"mutex_profile_fraction,omitempty"`
	BlockProfileRate     int    `yaml:"block_profile_rate,omitempty"`
	UseK6Middleware      bool   `yaml:"use_k6_middleware,omitempty"`
	TenantID             string `yaml:"tenant_id,omitempty"`
}

func (c *SelfProfilingConfig) RegisterFlags(f *flag.FlagSet) {
	// these are values that worked well in OG Pyroscope Cloud without adding much overhead
	f.IntVar(&c.MutexProfileFraction, "self-profiling.mutex-profile-fraction", 5, "")
	f.IntVar(&c.BlockProfileRate, "self-profiling.block-profile-rate", 5, "")
	f.BoolVar(
		&c.DisablePush,
		"self-profiling.disable-push",
		false,
		"When running in single binary (--target=all) Pyroscope will push (Go SDK) profiles to itself. Set to true to disable self-profiling.",
	)
	f.BoolVar(
		&c.UseK6Middleware,
		"self-profiling.use-k6-middleware",
		false,
		"Read k6 labels from request headers and set them as dynamic profile tags.",
	)
	f.StringVar(
		&c.TenantID,
		"self-profiling.tenant-id",
		"",
		"Tenant ID for self-profiling data. If empty, no tenant header is sent (anonymous).",
	)
}

func (c *Config) RegisterFlags(f *flag.FlagSet) {
	c.RegisterFlagsWithContext(f)
}

// RegisterFlagsWithContext registers flag.
func (c *Config) RegisterFlagsWithContext(f *flag.FlagSet) {
	// Set the default module list to 'all'
	c.Target = []string{All}
	f.StringVar(&c.ConfigFile, "config.file", "", "yaml file to load")
	f.Var(&c.Target, "target", "Comma-separated list of Pyroscope modules to load. "+
		"The alias 'all' can be used in the list to load a number of core modules and will enable single-binary mode. ")
	f.BoolVar(
		&c.MultitenancyEnabled,
		"auth.multitenancy-enabled",
		false,
		"When set to true, incoming HTTP requests must specify tenant ID in HTTP X-Scope-OrgId header. When set to false, tenant ID anonymous is used instead.",
	)
	f.BoolVar(
		&c.ConfigExpandEnv,
		"config.expand-env",
		false,
		"Expands ${var} in config according to the values of the environment variables.",
	)
	f.BoolVar(&c.ShowBanner, "config.show_banner", true, "Prints the application banner at startup.")
	f.DurationVar(&c.ShutdownDelay, "shutdown-delay", 0, "Wait time before shutting down after a termination signal.")
	c.ArchitectureStorage = V1V2Dual
	f.Var(&c.ArchitectureStorage, "architecture.storage", "Storage architecture layer. Use 'v1' to use legacy ingester-based storage, 'v2' for new storage, and 'v1-v2-dual' to use new storage while being able to query old data.")

	c.registerServerFlagsWithChangedDefaultValues(f)
	c.MemberlistKV.RegisterFlags(f)
	c.PhlareDB.RegisterFlags(f)
	c.Tracing.RegisterFlags(f)
	c.SelfProfiling.RegisterFlags(f)
	c.RuntimeConfig.RegisterFlags(f)
	c.ProfileDump.RegisterFlags(f)
	c.Analytics.RegisterFlags(f)
	c.LimitsConfig.RegisterFlags(f)
	c.API.RegisterFlags(f)
	c.AdminServer.RegisterFlags(f)
	c.EmbeddedGrafana.RegisterFlags(f)
	c.TenantSettings.RegisterFlags(f)

	// Legacy flags
	c.StoreGateway.RegisterFlags(f, util.Logger)
	c.Querier.RegisterFlags(f)
	c.Compactor.RegisterFlags(f, log.NewLogfmtLogger(os.Stderr))
	markV1StorageOnlyFlagUsage(f)
}

const v1StorageOnlyFlagUsagePrefix = "[v1 storage only] "

var v1StorageOnlyFlagPrefixes = []string{
	"compactor.",
	"ingester.",
	"pyroscopedb.",
}

func markV1StorageOnlyFlagUsage(f *flag.FlagSet) {
	f.VisitAll(func(flag *flag.Flag) {
		for _, prefix := range v1StorageOnlyFlagPrefixes {
			if strings.HasPrefix(flag.Name, prefix) {
				if !strings.HasPrefix(flag.Usage, v1StorageOnlyFlagUsagePrefix) {
					flag.Usage = v1StorageOnlyFlagUsagePrefix + flag.Usage
				}
				return
			}
		}
	})
}

func (c *Config) RecordSetFlag(name string) {
	if c.SetFlags == nil {
		c.SetFlags = map[string]struct{}{}
	}
	c.SetFlags[name] = struct{}{}
}

func (c *Config) setV1StorageOnlyFlags() []string {
	var flags []string
	for flagName := range c.SetFlags {
		for _, prefix := range v1StorageOnlyFlagPrefixes {
			if strings.HasPrefix(flagName, prefix) {
				flags = append(flags, flagName)
				break
			}
		}
	}
	sort.Strings(flags)
	return flags
}

func (c *Config) warnAboutV1StorageOnlyFlags(logger log.Logger) {
	if c.ArchitectureStorage != V2 {
		return
	}
	for _, flagName := range c.setV1StorageOnlyFlags() {
		level.Warn(logger).Log(
			"msg", "v1 storage only flag is set while using v2 storage architecture; flag has no effect",
			"flag", flagName,
		)
	}
}

// registerServerFlagsWithChangedDefaultValues registers *Config.Server flags, but overrides some defaults set by the dskit package.
func (c *Config) registerServerFlagsWithChangedDefaultValues(fs *flag.FlagSet) {
	throwaway := flag.NewFlagSet("throwaway", flag.PanicOnError)

	// Register to throwaway flags first. Default values are remembered during registration and cannot be changed,
	// but we can take values from throwaway flag set and reregister into supplied flags with new default values.
	c.Storage.RegisterFlags(throwaway)
	c.Server.RegisterFlags(throwaway)
	c.Distributor.RegisterFlags(throwaway, log.NewLogfmtLogger(os.Stderr))
	c.Frontend.RegisterFlags(throwaway, log.NewLogfmtLogger(os.Stderr))
	c.Worker.RegisterFlags(throwaway)
	c.OverridesExporter.RegisterFlags(throwaway, log.NewLogfmtLogger(os.Stderr))
	c.Metastore.RegisterFlags(throwaway)
	c.SegmentWriter.RegisterFlags(throwaway)
	c.QueryBackend.RegisterFlags(throwaway)
	c.CompactionWorker.RegisterFlags(throwaway)
	c.AdaptivePlacement.RegisterFlags(throwaway)
	c.LimitsConfig.WritePathOverrides.RegisterFlags(throwaway)
	c.LimitsConfig.ReadPathOverrides.RegisterFlags(throwaway)
	c.LimitsConfig.AdaptivePlacementLimits.RegisterFlags(throwaway)
	c.LimitsConfig.Retention.RegisterFlags(throwaway)
	c.LimitsConfig.RecordingRules.RegisterFlags(throwaway)
	c.DebugInfo.RegisterFlags(throwaway)

	// Legacy modules
	c.QueryScheduler.RegisterFlags(throwaway, log.NewLogfmtLogger(os.Stderr))
	c.Ingester.RegisterFlags(throwaway)

	overrides := map[string]string{
		"server.http-listen-port":                                "4040",
		"server.grpc-max-recv-msg-size-bytes":                    "104857600",
		"server.grpc-max-send-msg-size-bytes":                    "104857600",
		"server.grpc.keepalive.min-time-between-pings":           "1s",
		"server.grpc.keepalive.ping-without-stream-allowed":      "true",
		"segment-writer.grpc-client-config.connect-timeout":      "1s",
		"segment-writer.num-tokens":                              "4",
		"segment-writer.heartbeat-timeout":                       "1m",
		"segment-writer.unregister-on-shutdown":                  "false",
		"segment-writer.min-ready-duration":                      "30s",
		"compaction-worker.metrics-exporter.rules-source.static": "[]",
		// Legacy overrides
		"distributor.replication-factor":         "1",
		"query-scheduler.service-discovery-mode": schedulerdiscovery.ModeRing,
	}

	// Keep primary and dedicated async-query storage HTTP defaults consistent.
	for _, prefix := range []string{"storage.", "query-frontend.async-queries.storage."} {
		for name, value := range map[string]string{
			"s3.http.idle-conn-timeout":         "10m",
			"s3.max-idle-connections-per-host":  "1000",
			"gcs.http.idle-conn-timeout":        "10m",
			"gcs.max-idle-connections-per-host": "1000",
		} {
			overrides[prefix+name] = value
		}
	}

	throwaway.VisitAll(func(f *flag.Flag) {
		if v, ok := overrides[f.Name]; ok {
			// Ignore errors when setting new values. We have a test to verify that it works.
			_ = f.Value.Set(v)
		}
		fs.Var(f.Value, f.Name, f.Usage)
	})
}

func (c *Config) Validate() error {
	if len(c.Target) == 0 {
		return errors.New("no modules specified")
	}

	if err := c.Frontend.Validate(); err != nil {
		return err
	}

	if err := c.Worker.Validate(util.Logger); err != nil {
		return err
	}

	if err := c.ProfileDump.Cleaner.Validate(); err != nil {
		return fmt.Errorf("profile_dump cleaner: %w", err)
	}
	if err := c.ProfileDump.Recorder.Validate(); err != nil {
		return fmt.Errorf("profile_dump recorder: %w", err)
	}
	if c.LimitsConfig.ProfileDump != nil {
		return errors.New("profile_dump is only supported in per-tenant runtime overrides")
	}
	if err := c.LimitsConfig.Validate(); err != nil {
		return err
	}

	if err := c.QueryScheduler.Validate(); err != nil {
		return err
	}

	if err := c.Ingester.Validate(); err != nil {
		return err
	}

	if err := c.StoreGateway.Validate(c.LimitsConfig); err != nil {
		return err
	}

	if err := c.OverridesExporter.Validate(); err != nil {
		return err
	}

	if err := c.CompactionWorker.Validate(); err != nil {
		return err
	}

	if c.usesV1Storage() {
		if err := c.Compactor.Validate(c.PhlareDB.MaxBlockDuration); err != nil {
			return err
		}
	}

	if err := c.Storage.Bucket.Validate(util.Logger); err != nil {
		return err
	}

	if err := c.Frontend.AsyncQueries.Storage.Validate(util.Logger); err != nil {
		return fmt.Errorf("invalid async query storage configuration: %w", err)
	}

	if err := c.TenantSettings.Validate(); err != nil {
		return err
	}

	// Validate that V2 storage layers have a storage backend configured.
	if c.ArchitectureStorage != V1 && c.Storage.Bucket.Backend == objstoreclient.None {
		return fmt.Errorf("storage.backend is required for %s storage layer", c.ArchitectureStorage)
	}

	// Validate that write-path matches the storage layer.
	storageLayerRequirements := map[StorageLayer]writepath.WritePath{
		V1: writepath.IngesterPath,
		V2: writepath.SegmentWriterPath,
	}
	for layer, path := range storageLayerRequirements {
		if layer == c.ArchitectureStorage && c.LimitsConfig.WritePathOverrides.WritePath != path {
			return fmt.Errorf("write-path=%s is required for %s storage layer", path, layer)
		}
	}

	return nil
}

func (c *Config) usesV1Storage() bool {
	return c.ArchitectureStorage == V1 || c.ArchitectureStorage == V1V2Dual
}

func (c *Config) ApplyDynamicConfig() cfg.Source {
	c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store = "memberlist"
	c.SegmentWriter.LifecyclerConfig.RingConfig.KVStore.Store = "memberlist"
	c.Distributor.DistributorRing.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store
	c.OverridesExporter.Ring.Ring.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store
	c.Frontend.QuerySchedulerDiscovery.SchedulerRing.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store
	c.Worker.QuerySchedulerDiscovery.SchedulerRing.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store
	c.QueryScheduler.ServiceDiscovery.SchedulerRing.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store
	c.StoreGateway.ShardingRing.Ring.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store
	c.Compactor.ShardingRing.Common.KVStore.Store = c.Ingester.LifecyclerConfig.RingConfig.KVStore.Store

	return func(dst cfg.Cloneable) error {
		return nil
	}
}

// normalizeInstanceAddrs strips the square brackets from IPv6 instance addresses.
// Every component joins its address with a port, which adds the brackets, so
// "[::1]" would otherwise be advertised as the unusable "[[::1]]:4040".
func (c *Config) normalizeInstanceAddrs() {
	for _, addr := range []*string{
		&c.Ingester.LifecyclerConfig.Addr,
		&c.SegmentWriter.LifecyclerConfig.Addr,
		&c.Distributor.DistributorRing.InstanceAddr,
		&c.OverridesExporter.Ring.Ring.InstanceAddr,
		&c.Frontend.Addr,
		&c.Frontend.AddrOld,
		&c.Frontend.QuerySchedulerDiscovery.SchedulerRing.InstanceAddr,
		&c.Worker.QuerySchedulerDiscovery.SchedulerRing.InstanceAddr,
		&c.QueryScheduler.ServiceDiscovery.SchedulerRing.InstanceAddr,
		&c.StoreGateway.ShardingRing.Ring.InstanceAddr,
		&c.Compactor.ShardingRing.Common.InstanceAddr,
	} {
		*addr = util.TrimIPv6Brackets(*addr)
	}
}

func (c *Config) Clone() flagext.Registerer {
	return func(c Config) *Config {
		return &c
	}(*c)
}

type Pyroscope struct {
	Cfg    Config
	reg    prometheus.Registerer
	logger *logger
	tracer io.Closer

	ModuleManager *modules.Manager
	serviceMap    map[string]services.Service
	deps          map[string][]string

	API            *api.API
	Server         *server.Server
	adminRouter    *mux.Router
	SignalHandler  *signals.Handler
	MemberlistKV   *memberlist.KVInitService
	ingesterRing   *ring.Ring
	usageReport    *usagestats.Reporter
	RuntimeConfig  *runtimeconfig.Manager
	Overrides      *validation.Overrides
	Compactor      *compactor.MultitenantCompactor
	admin          api.AdminService
	versions       *apiversion.Service
	serviceManager *services.Manager

	TenantLimits validation.TenantLimits

	storageBucket       phlareobj.Bucket
	profileDumpRecorder *profiledump.Recorder

	grpcGatewayMux *grpcgw.ServeMux

	auth        connect.Option
	frontend    *frontend.Frontend
	distributor *distributor.Distributor

	segmentWriter         *segmentwriter.SegmentWriterService
	segmentWriterClient   *segmentwriterclient.Client
	segmentWriterRing     *ring.Ring
	placementAgent        *placement.Agent
	placementManager      *placement.Manager
	metastore             *metastore.Metastore
	metastoreClient       *metastoreclient.Client
	metastoreAdmin        *metastoreadmin.Admin
	queryFrontend         *queryfrontend.QueryFrontend
	queryBackendClient    *querybackendclient.Client
	compactionWorker      *compactionworker.Worker
	healthServer          *health.Server
	recordingRulesClient  *recordingrulesclient.Client
	queryDiagnosticsStore *diagnostics.Store
	queryDiagnosticsAdmin *querydiagnostics.Admin
	asyncQueryStore       *asyncquery.Store

	// legacy modules.
	ingester *ingester.Ingester
}

func New(cfg Config) (*Pyroscope, error) {
	logger := initLogger(cfg.Server.LogFormat, cfg.Server.LogLevel)
	cfg.Server.Log = logger
	cfg.warnAboutV1StorageOnlyFlags(logger)
	cfg.normalizeInstanceAddrs()
	usagestats.Edition("oss")

	phlare := &Pyroscope{
		Cfg:    cfg,
		logger: logger,
		reg:    prometheus.DefaultRegisterer,
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := phlare.setupModuleManager(); err != nil {
		return nil, err
	}

	runtime.SetMutexProfileFraction(cfg.SelfProfiling.MutexProfileFraction)
	runtime.SetBlockProfileRate(cfg.SelfProfiling.BlockProfileRate)

	initTracePropagation()
	if cfg.Tracing.Enabled {
		name := os.Getenv("OTEL_SERVICE_NAME")
		if name == "" {
			name = os.Getenv("JAEGER_SERVICE_NAME")
		}
		if name == "" {
			name = fmt.Sprintf("pyroscope-%s", cfg.Target)
		}
		trace, err := initTracing(name, logger, cfg.Tracing.ProfilingEnabled)
		if err != nil {
			level.Error(logger).Log("msg", "error in initializing tracing. tracing will not be enabled", "err", err)
		}
		phlare.tracer = trace
	}

	phlare.auth = connect.WithInterceptors(tenant.NewAuthInterceptor(cfg.MultitenancyEnabled))
	phlare.Cfg.API.HTTPAuthMiddleware = httputil.AuthenticateUser(cfg.MultitenancyEnabled)
	phlare.Cfg.API.GrpcAuthMiddleware = phlare.auth

	return phlare, nil
}

func (f *Pyroscope) setupModuleManager() error {
	mm := modules.NewManager(f.logger)

	mm.RegisterModule(Storage, f.initStorage, modules.UserInvisibleModule)
	mm.RegisterModule(ProfileDumpCleaner, f.initProfileDumpCleaner, modules.UserInvisibleModule)
	mm.RegisterModule(ProfileDumpRecorder, f.initProfileDumpRecorder, modules.UserInvisibleModule)
	mm.RegisterModule(GRPCGateway, f.initGRPCGateway, modules.UserInvisibleModule)
	mm.RegisterModule(MemberlistKV, f.initMemberlistKV, modules.UserInvisibleModule)
	mm.RegisterModule(IngesterRing, f.initIngesterRing, modules.UserInvisibleModule)
	mm.RegisterModule(RuntimeConfig, f.initRuntimeConfig, modules.UserInvisibleModule)
	mm.RegisterModule(Overrides, f.initOverrides, modules.UserInvisibleModule)
	mm.RegisterModule(OverridesExporter, f.initOverridesExporter)
	mm.RegisterModule(Server, f.initServer, modules.UserInvisibleModule)
	mm.RegisterModule(AdminServer, f.initAdminServer, modules.UserInvisibleModule)
	mm.RegisterModule(API, f.initAPI, modules.UserInvisibleModule)
	mm.RegisterModule(Version, f.initVersion, modules.UserInvisibleModule)
	mm.RegisterModule(Metastore, f.initMetastore)
	mm.RegisterModule(MetastoreClient, f.initMetastoreClient, modules.UserInvisibleModule)
	mm.RegisterModule(MetastoreAdmin, f.initMetastoreAdmin, modules.UserInvisibleModule)
	mm.RegisterModule(Distributor, f.initDistributor)
	mm.RegisterModule(PlacementAgent, f.initPlacementAgent, modules.UserInvisibleModule)
	mm.RegisterModule(PlacementManager, f.initPlacementManager, modules.UserInvisibleModule)
	mm.RegisterModule(SegmentWriter, f.initSegmentWriter)
	mm.RegisterModule(SegmentWriterRing, f.initSegmentWriterRing, modules.UserInvisibleModule)
	mm.RegisterModule(SegmentWriterClient, f.initSegmentWriterClient, modules.UserInvisibleModule)
	mm.RegisterModule(CompactionWorker, f.initCompactionWorker)
	mm.RegisterModule(UsageReport, f.initUsageReport)
	mm.RegisterModule(QueryFrontend, f.initQueryFrontend)
	mm.RegisterModule(QueryBackend, f.initQueryBackend)
	mm.RegisterModule(QueryBackendClient, f.initQueryBackendClient, modules.UserInvisibleModule)
	mm.RegisterModule(Admin, f.initAdmin)
	mm.RegisterModule(All, nil)
	mm.RegisterModule(TenantSettings, f.initTenantSettings)
	mm.RegisterModule(AdHocProfiles, f.initAdHocProfiles)
	mm.RegisterModule(EmbeddedGrafana, f.initEmbeddedGrafana)
	mm.RegisterModule(FeatureFlags, f.initFeatureFlags)
	mm.RegisterModule(HealthServer, f.initHealthServer, modules.UserInvisibleModule)
	mm.RegisterModule(RecordingRulesClient, f.initRecordingRulesClient, modules.UserInvisibleModule)
	mm.RegisterModule(QueryDiagnosticsStore, f.initQueryDiagnosticsStore, modules.UserInvisibleModule)
	mm.RegisterModule(QueryDiagnosticsAdmin, f.initQueryDiagnosticsAdmin, modules.UserInvisibleModule)
	mm.RegisterModule(AsyncQueryStore, f.initAsyncQueryStore, modules.UserInvisibleModule)

	// Add dependencies
	deps := map[string][]string{
		All: {
			Metastore,
			Distributor,
			SegmentWriter,
			CompactionWorker,
			QueryFrontend,
			QueryBackend,
			Admin,
			TenantSettings,
			AdHocProfiles,
		},

		Server:                {GRPCGateway, HealthServer},
		AdminServer:           {},
		API:                   {Server, AdminServer},
		Metastore:             {Overrides, API, MetastoreClient, Storage, PlacementManager},
		MetastoreAdmin:        {API, MetastoreClient},
		Distributor:           {Overrides, SegmentWriterClient, API, UsageReport, Storage, IngesterRing},
		PlacementAgent:        {Overrides, API, Storage},
		PlacementManager:      {Overrides, API, Storage},
		SegmentWriter:         {Overrides, API, MemberlistKV, Storage, UsageReport, MetastoreClient},
		SegmentWriterRing:     {Overrides, API, MemberlistKV},
		SegmentWriterClient:   {Overrides, API, SegmentWriterRing, PlacementAgent},
		CompactionWorker:      {Overrides, API, Storage, MetastoreClient, RecordingRulesClient},
		QueryFrontend:         {OverridesExporter, API, MemberlistKV, UsageReport, Version, FeatureFlags, MetastoreClient, QueryBackendClient, QueryDiagnosticsStore, AsyncQueryStore},
		QueryBackend:          {Overrides, API, Storage, QueryBackendClient},
		QueryDiagnosticsStore: {Storage},
		ProfileDumpRecorder:   {Storage, Overrides},
		ProfileDumpCleaner:    {Storage},
		QueryDiagnosticsAdmin: {QueryDiagnosticsStore, API, MetastoreClient},
		UsageReport:           {Storage, MemberlistKV},
		Overrides:             {RuntimeConfig},
		OverridesExporter:     {Overrides, MemberlistKV},
		RuntimeConfig:         {API},
		IngesterRing:          {API, MemberlistKV},
		MemberlistKV:          {API},
		Admin:                 {API, Storage, MetastoreAdmin, QueryDiagnosticsAdmin},
		Version:               {API, MemberlistKV},
		TenantSettings:        {API, Overrides, Storage},
		AdHocProfiles:         {API, Overrides, Storage},
		EmbeddedGrafana:       {API},
		FeatureFlags:          {API},
		AsyncQueryStore:       {Storage},
	}

	// Profile capture and cleanup both require architecture.storage=v2.
	if f.Cfg.ArchitectureStorage == V2 {
		deps[Distributor] = append(deps[Distributor], ProfileDumpRecorder)
		deps[Admin] = append(deps[Admin], ProfileDumpCleaner)
	}

	if f.Cfg.ArchitectureStorage == V1V2Dual || f.Cfg.ArchitectureStorage == V1 {
		// add v1 modules if legacy or dual storage mode
		mm.RegisterModule(Ingester, f.initIngester)
		mm.RegisterModule(Compactor, f.initCompactor)
		mm.RegisterModule(Querier, f.initQuerier)
		mm.RegisterModule(StoreGateway, f.initStoreGateway)
		mm.RegisterModule(QueryScheduler, f.initQueryScheduler)

		legacyModules := map[string][]string{
			Ingester:       {Overrides, API, MemberlistKV, Storage, UsageReport, Version},
			Compactor:      {API, Storage, Overrides, MemberlistKV, UsageReport},
			QueryScheduler: {Overrides, API, MemberlistKV, UsageReport},
			Querier:        {Overrides, API, MemberlistKV, IngesterRing, UsageReport, Version, FeatureFlags},
			StoreGateway:   {API, Storage, Overrides, MemberlistKV, UsageReport, Admin, Version},
		}
		for k, v := range legacyModules {
			deps[k] = v
		}

		deps[All] = append(deps[All], Ingester, Compactor, QueryScheduler, Querier, StoreGateway)
	}
	if f.Cfg.ArchitectureStorage == V1 {
		// disable v2 features
		f.Cfg.DebugInfo.Enabled = false

		// remove v2 modules if using legacy storage
		v2Modules := []string{QueryBackend, SegmentWriter, CompactionWorker, Metastore}
		deps[All] = slices.DeleteFunc(deps[All], func(s string) bool {
			return slices.Contains(v2Modules, s)
		})
		deps[Admin] = []string{API, Storage}
		deps[Distributor] = []string{Overrides, API, UsageReport, Storage, IngesterRing}
		deps[QueryFrontend] = []string{OverridesExporter, API, MemberlistKV, UsageReport, Version, FeatureFlags}
	}

	for mod, targets := range deps {
		if err := mm.AddDependency(mod, targets...); err != nil {
			return err
		}
	}

	f.deps = deps
	f.ModuleManager = mm

	return nil
}

// made here https://patorjk.com/software/taag/#p=display&f=Doom&t=grafana%20pyroscope
// also needed to replace all ` with '
var banner = `
                  __                                                                   
                 / _|                                                                  
  __ _ _ __ __ _| |_ __ _ _ __   __ _   _ __  _   _ _ __ ___  ___  ___ ___  _ __   ___ 
 / _' | '__/ _' |  _/ _' | '_ \ / _' | | '_ \| | | | '__/ _ \/ __|/ __/ _ \| '_ \ / _ \
| (_| | | | (_| | || (_| | | | | (_| | | |_) | |_| | | | (_) \__ \ (_| (_) | |_) |  __/
 \__, |_|  \__,_|_| \__,_|_| |_|\__,_| | .__/ \__, |_|  \___/|___/\___\___/| .__/ \___|
  __/ |                                | |     __/ |                       | |         
 |___/                                 |_|    |___/                        |_|         
 `

func (f *Pyroscope) Run() error {
	if f.Cfg.ShowBanner {
		_ = cli.GradientBanner(banner, os.Stderr)
	}

	serviceMap, err := f.ModuleManager.InitModuleServices(f.Cfg.Target...)
	if err != nil {
		return err
	}

	f.serviceMap = serviceMap
	var servs []services.Service
	for _, s := range serviceMap {
		servs = append(servs, s)
	}

	sm, err := services.NewManager(servs...)
	if err != nil {
		return err
	}
	f.serviceManager = sm

	f.API.RegisterReadyHandler(f.readyHandler(sm))
	RegisterHealthServer(f.Server.HTTP, grpcutil.WithManager(sm))
	healthy := func() {
		level.Info(f.logger).Log("msg", "Pyroscope started", "version", version.Info())
		if os.Getenv("PYROSCOPE_PRINT_ROUTES") != "" {
			printRoutes(f.Server.HTTP)
		}

		// Start profiling when Pyroscope is ready
		if !f.Cfg.SelfProfiling.DisablePush && slices.Contains(f.Cfg.Target, All) {
			serverAddress := fmt.Sprintf("http://%s:%d", "localhost", f.Cfg.Server.HTTPListenPort)
			// Self-push uses the pyroscope-go client SDK over HTTP. With a unix-only
			// listener there is no TCP port to dial, and the SDK offers no
			// unix dialer — so inject an HTTP client (via the SDK's public
			// HTTPClient hook) whose transport dials the socket path instead.
			// The URL host is unused by the custom dialer.
			var httpClient remote.HTTPClient
			if f.Cfg.Server.HTTPListenNetwork == "unix" {
				socketPath := f.Cfg.Server.HTTPListenAddress
				httpClient = &http.Client{
					Transport: &http.Transport{
						DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
							return net.Dial("unix", socketPath)
						},
					},
				}
			}
			_, err := pyroscope.Start(pyroscope.Config{
				ApplicationName: "pyroscope",
				ServerAddress:   serverAddress,
				HTTPClient:      httpClient,
				TenantID:        f.Cfg.SelfProfiling.TenantID,
				Tags: map[string]string{
					"hostname":           os.Getenv("HOSTNAME"),
					"target":             "all",
					"service_git_ref":    serviceGitRef(),
					"service_repository": "https://github.com/grafana/pyroscope",
				},
				ProfileTypes: []pyroscope.ProfileType{
					pyroscope.ProfileCPU,
					pyroscope.ProfileAllocObjects,
					pyroscope.ProfileAllocSpace,
					pyroscope.ProfileInuseObjects,
					pyroscope.ProfileInuseSpace,
					pyroscope.ProfileGoroutines,
					pyroscope.ProfileMutexCount,
					pyroscope.ProfileMutexDuration,
					pyroscope.ProfileBlockCount,
					pyroscope.ProfileBlockDuration,
				},
			})
			if err != nil {
				level.Warn(f.logger).Log("msg", "failed to start pyroscope", "err", err)
			}
		}
	}

	// only query-frontend, query-backend, querier and target all should register the UI
	if slices.Contains(f.Cfg.Target, All) ||
		slices.Contains(f.Cfg.Target, QueryFrontend) ||
		slices.Contains(f.Cfg.Target, QueryBackend) ||
		slices.Contains(f.Cfg.Target, Querier) {

		if err = f.API.RegisterCatchAll(); err != nil {
			return err
		}
	} else {
		f.API.RegisterRedirectToAdmin()
	}

	serviceFailed := func(service services.Service) {
		// if any service fails, stop entire Pyroscope
		sm.StopAsync()

		// let's find out which module failed
		for m, s := range serviceMap {
			if s == service {
				if service.FailureCase() == modules.ErrStopProcess {
					level.Info(f.logger).
						Log("msg", "received stop signal via return error", "module", m, "error", service.FailureCase())
				} else {
					level.Error(f.logger).Log("msg", "module failed", "module", m, "error", service.FailureCase())
				}
				return
			}
		}

		level.Error(f.logger).Log("msg", "module failed", "module", "unknown", "error", service.FailureCase())
	}

	sm.AddListener(services.NewManagerListener(healthy, f.stopped, serviceFailed))

	// Setup signal handler. If signal arrives, we stop the manager, which stops all the services.
	f.SignalHandler = signals.NewHandler(f.Server.Log)
	go func() {
		f.SignalHandler.Loop()
		if f.Cfg.ShutdownDelay > 0 {
			level.Info(f.logger).Log("msg", "shutdown delayed", "delay", f.Cfg.ShutdownDelay)
			time.Sleep(f.Cfg.ShutdownDelay)
		}
		sm.StopAsync()
	}()

	// Start all services. This can really only fail if some service is already
	// in other state than New, which should not be the case.
	err = sm.StartAsync(context.Background())
	if err == nil {
		// Wait until service manager stops. It can stop in two ways:
		// 1) Signal is received and manager is stopped.
		// 2) Any service fails.
		err = sm.AwaitStopped(context.Background())
		// The server drains requests after other services stop, so close the client after it.
		if f.queryBackendClient != nil {
			err = errors.Join(err, f.queryBackendClient.Close())
		}
	}
	if f.versions != nil {
		f.versions.Shutdown()
	}
	// If there is no error yet (= service manager started and then stopped without problems),
	// but any service failed, report that failure as an error to caller.
	if err == nil {
		if failed := sm.ServicesByState()[services.Failed]; len(failed) > 0 {
			for _, f := range failed {
				if f.FailureCase() != modules.ErrStopProcess {
					// Details were reported via failure listener before
					err = errors.New("failed services")
					break
				}
			}
		}
	}

	return err
}

func (f *Pyroscope) readyHandler(sm *services.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !sm.IsHealthy() {
			msg := bytes.Buffer{}
			msg.WriteString("Some services are not Running:\n")

			byState := map[services.State][]string{}
			for name, svc := range f.serviceMap {
				state := svc.State()
				byState[state] = append(byState[state], name)
			}

			states := lo.Keys(byState)
			sort.Slice(states, func(i, j int) bool { return states[i] < states[j] })

			for _, st := range states {
				sort.Strings(byState[st])
				msg.WriteString(fmt.Sprintf("%v: %v\n", st, byState[st]))
			}

			http.Error(w, msg.String(), http.StatusServiceUnavailable)
			return
		}

		if f.metastore != nil {
			if err := f.metastore.CheckReady(r.Context()); err != nil {
				http.Error(w, "Metastore not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}

		if f.ingester != nil {
			if err := f.ingester.CheckReady(r.Context()); err != nil {
				http.Error(w, "Ingester not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}

		if f.segmentWriter != nil {
			if err := f.segmentWriter.CheckReady(r.Context()); err != nil {
				http.Error(w, "Segment Writer not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}

		if f.frontend != nil {
			if err := f.frontend.CheckReady(r.Context()); err != nil {
				http.Error(w, "Query Frontend not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}

		if f.distributor != nil {
			if err := f.distributor.CheckReady(r.Context()); err != nil {
				http.Error(w, "Distributor not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}

		httputil.WriteTextResponse(w, "ready")
	}
}

func (f *Pyroscope) Stop() func(context.Context) error {
	if f.serviceManager == nil {
		return func(context.Context) error { return nil }
	}
	f.serviceManager.StopAsync()
	return f.serviceManager.AwaitStopped
}

func (f *Pyroscope) stopped() {
	level.Info(f.logger).Log("msg", "Pyroscope stopped")
	if f.tracer != nil {
		if err := f.tracer.Close(); err != nil {
			level.Error(f.logger).Log("msg", "error closing tracing", "err", err)
		}
	}
	if err := f.logger.w.Close(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error closing log writer: %v\n", err)
	}
}

func initLogger(logFormat string, logLevel dslog.Level) *logger {
	w := util.NewAsyncWriter(os.Stderr, // Flush after:
		256<<10, 20, // 256KiB buffer is full (keep 20 buffers).
		1<<10, // 1K writes or 100ms.
		100*time.Millisecond,
	)

	// Use UTC timestamps and skip 5 stack frames.
	l := dslog.NewGoKitWithWriter(logFormat, w)
	l = log.With(l, "ts", log.DefaultTimestampUTC, "caller", spanlogger.Caller(5))

	// Must put the level filter last for efficiency.
	l = level.NewFilter(l, logLevel.Option)

	return &logger{w: w, Logger: l}
}

type logger struct {
	w io.WriteCloser
	log.Logger
}

func (f *Pyroscope) initAPI() (services.Service, error) {
	a, err := api.New(f.Cfg.API, f.Server, f.grpcGatewayMux, f.Server.Log)
	if err != nil {
		return nil, err
	}
	if f.adminRouter != nil {
		a.SetAdminRouter(f.adminRouter, string(f.Cfg.AdminServer.Mode))
	}
	f.API = a

	if err := f.API.RegisterAPI(f.statusService()); err != nil {
		return nil, err
	}

	return nil, nil
}

func (f *Pyroscope) initVersion() (services.Service, error) {
	var err error
	f.versions, err = apiversion.New(f.Cfg.Distributor.DistributorRing, f.logger, f.reg)
	if err != nil {
		return nil, err
	}
	f.API.RegisterVersion(f.versions)
	return f.versions, nil
}

func printRoutes(r *mux.Router) {
	err := r.Walk(func(route *mux.Route, router *mux.Router, ancestors []*mux.Route) error {
		path, err := route.GetPathRegexp()
		if err != nil {
			fmt.Printf("failed to get path regexp %s\n", err)
			return nil
		}
		method, err := route.GetMethods()
		if err != nil {
			method = []string{"*"}
		}
		fmt.Printf("%s %s\n", strings.Join(method, ","), path)
		return nil
	})
	if err != nil {
		fmt.Printf("failed to walk routes %s\n", err)
	}
}

// serviceGitRef attempts to find the git revision of the service. Default to HEAD.
func serviceGitRef() string {
	if version.Revision != "" {
		return version.Revision
	}
	buildInfo, ok := debug.ReadBuildInfo()
	if ok {
		for _, setting := range buildInfo.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}
	return "HEAD"
}
