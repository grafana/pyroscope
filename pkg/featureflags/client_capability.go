package featureflags

import (
	"context"
	"mime"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/middleware"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/pyroscope/v2/pkg/util"
)

const (
	// Capability names - update parseClientCapabilities and setSpanAttributes
	// below when new capabilities added
	allowUtf8LabelNamesCapabilityName string = "allow-utf8-labelnames"
)

// Define a custom context key type to avoid collisions
type contextKey struct{}

type ClientCapabilities struct {
	AllowUtf8LabelNames bool
}

func WithClientCapabilities(ctx context.Context, clientCapabilities ClientCapabilities) context.Context {
	return context.WithValue(ctx, contextKey{}, clientCapabilities)
}

func GetClientCapabilities(ctx context.Context) (ClientCapabilities, bool) {
	value, ok := ctx.Value(contextKey{}).(ClientCapabilities)
	return value, ok
}

func ClientCapabilitiesGRPCMiddleware() grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (interface{}, error) {
		// Extract metadata from context
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return handler(ctx, req)
		}

		// Convert metadata to http.Header for reuse of existing parsing logic
		httpHeader := make(http.Header)
		for key, values := range md {
			// gRPC metadata keys are lowercase, HTTP headers are case-insensitive
			httpHeader[http.CanonicalHeaderKey(key)] = values
		}

		// Reuse existing HTTP header parsing
		clientCapabilities, err := parseClientCapabilities(httpHeader)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}

		setSpanAttributes(ctx, clientCapabilities)
		enhancedCtx := WithClientCapabilities(ctx, clientCapabilities)
		return handler(enhancedCtx, req)
	}
}

// ClientCapabilitiesHttpMiddleware creates middleware that extracts and parses the
// `Accept` header for capabilities the client supports
func ClientCapabilitiesHttpMiddleware() middleware.Interface {
	return middleware.Func(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clientCapabilities, err := parseClientCapabilities(r.Header)
			if err != nil {
				http.Error(w, "Invalid header format: "+err.Error(), http.StatusBadRequest)
				return
			}

			setSpanAttributes(r.Context(), clientCapabilities)
			ctx := WithClientCapabilities(r.Context(), clientCapabilities)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
}

// setSpanAttributes records disabled capabilities too, so traces can show
// which clients do not send them.
func setSpanAttributes(ctx context.Context, capabilities ClientCapabilities) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool("client_capability.allow_utf8_labelnames", capabilities.AllowUtf8LabelNames),
	)
}

func parseClientCapabilities(header http.Header) (ClientCapabilities, error) {
	acceptHeaderValues := header.Values("Accept")

	var capabilities ClientCapabilities

	for _, acceptHeaderValue := range acceptHeaderValues {
		if acceptHeaderValue != "" {
			accepts := splitAcceptHeader(acceptHeaderValue)

			for _, accept := range accepts {
				if strings.TrimSpace(accept) == "" {
					continue
				}
				if _, params, err := mime.ParseMediaType(accept); err != nil {
					return capabilities, err
				} else {
					for k, v := range params {
						switch k {
						case allowUtf8LabelNamesCapabilityName:
							if v == "true" {
								capabilities.AllowUtf8LabelNames = true
							}
						default:
							level.Debug(util.Logger).Log(
								"msg", "unknown capability parsed from Accept header",
								"acceptHeaderKey", k,
								"acceptHeaderValue", v)
						}
					}
				}
			}
		}
	}
	return capabilities, nil
}

func splitAcceptHeader(value string) []string {
	var elements []string
	start := 0
	inQuotes, escaped := false, false
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case escaped:
			escaped = false
		case inQuotes && c == '\\':
			escaped = true
		case c == '"':
			inQuotes = !inQuotes
		case c == ',' && !inQuotes:
			elements = append(elements, value[start:i])
			start = i + 1
		}
	}
	return append(elements, value[start:])
}
