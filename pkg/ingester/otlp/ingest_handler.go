package otlp

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	"github.com/grafana/dskit/server"
	"github.com/grafana/dskit/tenant"
	pprofileotlp "go.opentelemetry.io/proto/otlp/collector/profiles/v1development"
	v1 "go.opentelemetry.io/proto/otlp/common/v1"
	otelProfile "go.opentelemetry.io/proto/otlp/profiles/v1development"

	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	distributormodel "github.com/grafana/pyroscope/v2/pkg/distributor/model"
	"github.com/grafana/pyroscope/v2/pkg/model"
	"github.com/grafana/pyroscope/v2/pkg/pprof"
	httputil "github.com/grafana/pyroscope/v2/pkg/util/http"
	"github.com/grafana/pyroscope/v2/pkg/util/tracecontext"
	"github.com/grafana/pyroscope/v2/pkg/validation"
)

type ingestHandler struct {
	pprofileotlp.UnimplementedProfilesServiceServer
	svc     PushService
	log     log.Logger
	handler http.Handler
	limits  Limits
}

type Handler interface {
	http.Handler
	pprofileotlp.ProfilesServiceServer
}

type PushService interface {
	PushBatch(ctx context.Context, req *distributormodel.PushRequest) error
}

type Limits interface {
	IngestionBodyLimitBytes(tenantID string) int64
}

func NewOTLPIngestHandler(cfg server.Config, svc PushService, l log.Logger, limits Limits) Handler {
	h := &ingestHandler{
		svc:    svc,
		log:    l,
		limits: limits,
	}

	grpcServer := newGrpcServer(cfg)
	pprofileotlp.RegisterProfilesServiceServer(grpcServer, h)

	h.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}

		// Handle HTTP/JSON and HTTP/Protobuf requests
		contentType := r.Header.Get("Content-Type")
		if contentType == "application/json" || contentType == "application/x-protobuf" || contentType == "application/protobuf" {
			h.handleHTTPRequest(w, r)
			return
		}

		http.Error(w, fmt.Sprintf("Unsupported Content-Type: %s", contentType), http.StatusUnsupportedMediaType)
	})

	return h
}

func newGrpcServer(cfg server.Config) *grpc.Server {
	grpcKeepAliveOptions := keepalive.ServerParameters{
		MaxConnectionIdle:     cfg.GRPCServerMaxConnectionIdle,
		MaxConnectionAge:      cfg.GRPCServerMaxConnectionAge,
		MaxConnectionAgeGrace: cfg.GRPCServerMaxConnectionAgeGrace,
		Time:                  cfg.GRPCServerTime,
		Timeout:               cfg.GRPCServerTimeout,
	}

	grpcKeepAliveEnforcementPolicy := keepalive.EnforcementPolicy{
		MinTime:             cfg.GRPCServerMinTimeBetweenPings,
		PermitWithoutStream: cfg.GRPCServerPingWithoutStreamAllowed,
	}

	grpcOptions := []grpc.ServerOption{
		grpc.KeepaliveParams(grpcKeepAliveOptions),
		grpc.KeepaliveEnforcementPolicy(grpcKeepAliveEnforcementPolicy),
		grpc.MaxRecvMsgSize(cfg.GRPCServerMaxRecvMsgSize),
		grpc.MaxSendMsgSize(cfg.GRPCServerMaxSendMsgSize),
		grpc.MaxConcurrentStreams(uint32(cfg.GRPCServerMaxConcurrentStreams)),
		grpc.NumStreamWorkers(uint32(cfg.GRPCServerNumWorkers)),
		grpc.ChainUnaryInterceptor(tracecontext.UnaryServerInterceptor),
	}

	grpcOptions = append(grpcOptions, cfg.GRPCOptions...)

	return grpc.NewServer(grpcOptions...)
}

func (h *ingestHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.handler.ServeHTTP(w, r)
}

func isHTTPRequestBodyTooLarge(err error) error {
	herr := new(http.MaxBytesError)
	if errors.As(err, &herr) {
		return validation.NewErrorf(validation.BodySizeLimit, "profile payload size exceeds limit of %s", humanize.Bytes(uint64(herr.Limit)))
	}
	return nil
}

func isKnownValidationError(err error) bool {
	return validation.ReasonOf(err) != validation.Unknown
}

func (h *ingestHandler) handleHTTPRequest(w http.ResponseWriter, r *http.Request) {
	tenantID, err := tenant.TenantID(r.Context())
	if err != nil {
		httputil.ErrorWithStatus(w, err, http.StatusUnauthorized)
		return
	}
	maxBodyBytes := h.limits.IngestionBodyLimitBytes(tenantID)

	defer r.Body.Close()

	var (
		errMsgBodyRead = "failed to read request body"
		reader         = r.Body
	)

	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gzipReader, gzipErr := gzip.NewReader(r.Body)
		if gzipErr != nil {
			level.Error(h.log).Log("msg", "failed to create gzip reader", "err", gzipErr)
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		defer gzipReader.Close()
		errMsgBodyRead = "failed to read gzip-compressed request body"

		reader = gzipReader
		// Limit after decompression size
		if maxBodyBytes > 0 {
			reader = io.NopCloser(io.LimitReader(reader, maxBodyBytes+1))
		}
	}

	body, err := io.ReadAll(reader)
	if maxBodyBytes > 0 && int64(len(body)) > maxBodyBytes {
		validation.DiscardedBytes.WithLabelValues(string(validation.BodySizeLimit), tenantID).Add(float64(maxBodyBytes))
		validation.DiscardedProfiles.WithLabelValues(string(validation.BodySizeLimit), tenantID).Add(1)
		err := validation.NewErrorf(validation.BodySizeLimit, "uncompressed profile payload size exceeds limit of %s", humanize.Bytes(uint64(maxBodyBytes)))
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		level.Error(h.log).Log("msg", errMsgBodyRead, "err", err)
		// handle if body size limit is hit with correct status code
		if herr := isHTTPRequestBodyTooLarge(err); herr != nil {
			validation.DiscardedBytes.WithLabelValues(string(validation.BodySizeLimit), tenantID).Add(float64(maxBodyBytes))
			validation.DiscardedProfiles.WithLabelValues(string(validation.BodySizeLimit), tenantID).Add(1)
			http.Error(w, herr.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, errMsgBodyRead, http.StatusBadRequest)
		return
	}

	req := &pprofileotlp.ExportProfilesServiceRequest{}

	isJSONRequest := r.Header.Get("Content-Type") == "application/json"
	if isJSONRequest {
		if err := protojson.Unmarshal(body, req); err != nil {
			level.Error(h.log).Log("msg", "failed to unmarshal JSON request", "err", err)
			http.Error(w, "Failed to parse JSON request", http.StatusBadRequest)
			return
		}
	} else {
		if err := proto.Unmarshal(body, req); err != nil {
			level.Error(h.log).Log("msg", "failed to unmarshal protobuf request", "err", err)
			http.Error(w, "Failed to parse protobuf request", http.StatusBadRequest)
			return
		}
	}

	resp, err := h.export(r.Context(), req)
	if err != nil {
		switch {
		case isKnownValidationError(err), connect.CodeOf(err) == connect.CodeInvalidArgument:
			level.Warn(h.log).Log("msg", "rejecting invalid profiles", "err", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
		case connect.CodeOf(err) == connect.CodeResourceExhausted:
			level.Warn(h.log).Log("msg", "rejecting profiles over ingestion limit", "err", err)
			http.Error(w, err.Error(), http.StatusTooManyRequests)
		case connect.CodeOf(err) == connect.CodeUnavailable:
			level.Warn(h.log).Log("msg", "rejecting profiles, instance is over capacity", "err", err)
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		default:
			level.Error(h.log).Log("msg", "failed to process profiles", "err", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	respBytes, err := proto.Marshal(resp)
	if err != nil {
		level.Error(h.log).Log("msg", "failed to marshal response", "err", err)
		http.Error(w, "Failed to marshal response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(respBytes); err != nil {
		level.Error(h.log).Log("msg", "failed to write response", "err", err)
	}
}

func (h *ingestHandler) Export(ctx context.Context, er *pprofileotlp.ExportProfilesServiceRequest) (*pprofileotlp.ExportProfilesServiceResponse, error) {
	resp, err := h.export(ctx, er)
	if err != nil {
		return resp, toGRPCStatus(err)
	}
	return resp, nil
}

// toGRPCStatus maps push errors that carry a Connect code (e.g. ResourceExhausted
// when a tenant exceeds its ingestion limit) to the matching gRPC status; errors
// that already carry a gRPC status pass through unchanged.
func toGRPCStatus(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Code(connect.CodeOf(err)), err.Error())
}

func (h *ingestHandler) export(ctx context.Context, er *pprofileotlp.ExportProfilesServiceRequest) (*pprofileotlp.ExportProfilesServiceResponse, error) {
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return &pprofileotlp.ExportProfilesServiceResponse{}, status.Errorf(codes.Unauthenticated, "failed to extract tenant ID from context: %s", err.Error())
	}

	dc := er.Dictionary
	if dc == nil {
		return &pprofileotlp.ExportProfilesServiceResponse{}, status.Errorf(codes.InvalidArgument, "missing profile metadata dictionary")
	}

	rps := er.ResourceProfiles
	if rps == nil {
		return &pprofileotlp.ExportProfilesServiceResponse{}, status.Errorf(codes.InvalidArgument, "missing resource profiles")
	}

	req := &distributormodel.PushRequest{
		RawProfileType: distributormodel.RawProfileTypeOTEL,
	}
	var (
		accepted, rejected int64
		firstRejection     error
	)
	for _, rp := range rps {
		serviceName := getServiceNameFromAttributes(rp.Resource.GetAttributes(), dc)
		language := getLanguageFromAttributes(rp.Resource.GetAttributes(), dc)
		for _, sp := range rp.ScopeProfiles {
			for _, p := range sp.Profiles {
				sz := proto.Size(p)
				pprofProfiles, err := ConvertOtelToGoogle(p, dc)
				if err != nil {
					// Reject only this profile. The rest of the request is still
					// ingested and the rejection is reported through partial_success.
					// Its bytes count as discarded, not received. Only the first
					// error is kept so the message stays bounded.
					rejected++
					if firstRejection == nil {
						firstRejection = err
					}
					validation.DiscardedProfiles.WithLabelValues(string(validation.MalformedProfile), tenantID).Add(1)
					validation.DiscardedBytes.WithLabelValues(string(validation.MalformedProfile), tenantID).Add(float64(sz))
					continue
				}
				accepted++
				req.ReceivedCompressedProfileSize += sz
				req.ReceivedDecompressedProfileSize += sz
				profileID := otlpProfileID(p.ProfileId)

				for samplesServiceName, pprofProfile := range pprofProfiles {
					labels := getDefaultLabels()
					labels = append(labels, pprofProfile.name)
					processedKeys := map[string]bool{model.LabelNameProfileName: true}
					labels = appendAttributesUnique(labels, rp.Resource.GetAttributes(), processedKeys, dc)
					labels = appendAttributesUnique(labels, sp.Scope.GetAttributes(), processedKeys, dc)
					svc := samplesServiceName
					if svc == "" {
						svc = serviceName
					}
					labels = append(labels, &typesv1.LabelPair{
						Name:  model.LabelNameServiceName,
						Value: svc,
					})

					s := &distributormodel.ProfileSeries{
						Labels:            labels,
						RawProfile:        nil,
						Profile:           pprof.RawFromProto(pprofProfile.profile),
						ID:                profileID,
						OriginalTimeNanos: int64(p.TimeUnixNano),
						Language:          language,
					}
					req.Series = append(req.Series, s)
				}
			}
		}
	}

	resp := &pprofileotlp.ExportProfilesServiceResponse{}
	if rejected > 0 {
		msg := fmt.Sprintf("rejected %d malformed profile(s), first error: failed to convert otel profile: %s", rejected, firstRejection.Error())
		// Log once per request rather than once per profile to avoid log spam.
		level.Warn(h.log).Log("msg", "rejecting malformed otel profiles", "tenant", tenantID, "rejected", rejected, "accepted", accepted, "err", firstRejection)
		if accepted == 0 {
			// Nothing in the request could be ingested, so reject it as a client
			// error. A validation error keeps the HTTP path on 400.
			return resp, connect.NewError(connect.CodeInvalidArgument, validation.NewErrorf(validation.MalformedProfile, "%s", msg))
		}
		resp.PartialSuccess = &pprofileotlp.ExportProfilesPartialSuccess{
			RejectedProfiles: rejected,
			ErrorMessage:     msg,
		}
	}

	if len(req.Series) == 0 {
		return resp, nil
	}

	if err := h.svc.PushBatch(ctx, req); err != nil {
		h.log.Log("msg", "failed to push profile", "err", err)
		// Note: Validation metrics are already tracked by the distributor for errors
		// returned from PushBatch, so we don't track them here to avoid double-counting.
		return &pprofileotlp.ExportProfilesServiceResponse{}, fmt.Errorf("failed to make a GRPC request: %w", err)
	}

	return resp, nil
}

func otlpProfileID(profileID []byte) string {
	id, err := uuid.FromBytes(profileID)
	if err != nil || id == uuid.Nil {
		return ""
	}
	return id.String()
}

// getServiceNameFromAttributes extracts service name from OTLP resource attributes.
// according to otel spec https://github.com/open-telemetry/opentelemetry-go/blob/ecfb73581f1b05af85fc393c3ce996a90cf2a5e2/semconv/v1.30.0/attribute_group.go#L10011-L10025
// Returns "unknown_service:$process_name" if no service.name, but there is a process.executable.name
// Returns "unknown_service" if no service.name and no process.executable.name
func getServiceNameFromAttributes(attrs []*v1.KeyValue, dc *otelProfile.ProfilesDictionary) string {
	fallback := model.AttrServiceNameFallback
	for _, attr := range attrs {
		key := attributeKey(attr, dc)
		if key == string(model.AttrServiceName) {
			if sv := stringValueFromAnyValue(attr.GetValue(), dc); sv != "" {
				return sv
			}
		}
		if key == string(model.AttrProcessExecutableName) {
			if sv := stringValueFromAnyValue(attr.GetValue(), dc); sv != "" {
				fallback += ":" + sv
			}
		}

	}
	return fallback
}

// getLanguageFromAttributes extracts the profile language from the OTLP
// resource attribute "telemetry.sdk.language", as defined by the semantic
// conventions: https://opentelemetry.io/docs/specs/semconv/resource/#telemetry-sdk
func getLanguageFromAttributes(attrs []*v1.KeyValue, dc *otelProfile.ProfilesDictionary) string {
	for _, attr := range attrs {
		if attributeKey(attr, dc) == string(model.AttrTelemetrySDKLanguage) {
			return stringValueFromAnyValue(attr.GetValue(), dc)
		}
	}
	return ""
}

// getDefaultLabels returns the required base labels for Pyroscope profiles
func getDefaultLabels() []*typesv1.LabelPair {
	return []*typesv1.LabelPair{
		{
			Name:  model.LabelNameDelta,
			Value: "false",
		},
		{
			Name:  model.LabelNameOTEL,
			Value: "true",
		},
	}
}

func appendAttributesUnique(labels []*typesv1.LabelPair, attrs []*v1.KeyValue, processedKeys map[string]bool, dc *otelProfile.ProfilesDictionary) []*typesv1.LabelPair {
	for _, attr := range attrs {
		key := attributeKey(attr, dc)
		// Skip attributes without a name, and keys we've already seen at any level
		if key == "" || processedKeys[key] {
			continue
		}

		if sv := stringValueFromAnyValue(attr.GetValue(), dc); sv != "" {
			labels = append(labels, &typesv1.LabelPair{
				Name:  key,
				Value: sv,
			})
			processedKeys[key] = true
		}
	}
	return labels
}

// attributeKey returns the attribute key. Senders may put the key in the
// profiles dictionary string table (key_strindex) instead of inline. Index 0
// is the empty-string sentinel, and an unresolvable index yields "".
func attributeKey(attr *v1.KeyValue, dc *otelProfile.ProfilesDictionary) string {
	if attr.Key != "" || attr.GetKeyStrindex() == 0 {
		return attr.Key
	}
	key, _ := at(dc.GetStringTable(), attr.GetKeyStrindex())
	return key
}

func decodeSingleAnyValue(v *v1.AnyValue, dc *otelProfile.ProfilesDictionary) string {
	if v == nil {
		return ""
	}

	switch value := v.Value.(type) {
	case *v1.AnyValue_StringValue:
		return value.StringValue
	case *v1.AnyValue_StringValueStrindex:
		s, _ := at(dc.GetStringTable(), value.StringValueStrindex)
		return s
	case *v1.AnyValue_IntValue:
		return strconv.FormatInt(value.IntValue, 10)
	default:
		return ""
	}
}

func stringValueFromAnyValue(v *v1.AnyValue, dc *otelProfile.ProfilesDictionary) string {
	if v == nil {
		return ""
	}
	if decoded := decodeSingleAnyValue(v, dc); decoded != "" {
		return decoded
	}
	if av := v.GetArrayValue(); av != nil {
		values := av.GetValues()
		if len(values) == 1 {
			return decodeSingleAnyValue(values[0], dc)
		}
	}
	return ""
}
