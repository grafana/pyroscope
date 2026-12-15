package org.example.rideshare;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import io.opentelemetry.api.common.AttributeKey;
import io.opentelemetry.api.common.Attributes;
import io.opentelemetry.api.trace.Span;
import io.opentelemetry.api.trace.SpanKind;
import io.opentelemetry.api.trace.Tracer;
import io.opentelemetry.context.Scope;
import io.opentelemetry.exporter.otlp.http.trace.OtlpHttpSpanExporter;
import io.opentelemetry.sdk.OpenTelemetrySdk;
import io.opentelemetry.sdk.resources.Resource;
import io.opentelemetry.sdk.trace.SdkTracerProvider;
import io.opentelemetry.sdk.trace.export.BatchSpanProcessor;

import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.concurrent.Executors;

public class Main {

    public static void main(String[] args) throws IOException {
        String serviceName = env("OTEL_SERVICE_NAME", "rideshare.java.native-image.app");
        String otlpEndpoint = env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4318");
        String pyroscopeAddress = env("PYROSCOPE_SERVER_ADDRESS", "http://localhost:4040");

        SpanProfiler profiler = new SpanProfiler(
                new PyroscopeClient(pyroscopeAddress, serviceName),
                Duration.ofMillis(10),
                Duration.ofSeconds(10));
        profiler.start();

        SdkTracerProvider tracerProvider = SdkTracerProvider.builder()
                .setResource(Resource.getDefault().merge(Resource.create(
                        Attributes.of(AttributeKey.stringKey("service.name"), serviceName))))
                .addSpanProcessor(new JfrSpanProcessor())
                .addSpanProcessor(BatchSpanProcessor.builder(OtlpHttpSpanExporter.builder()
                        .setEndpoint(otlpEndpoint + "/v1/traces")
                        .build()).build())
                .build();
        OpenTelemetrySdk otel = OpenTelemetrySdk.builder().setTracerProvider(tracerProvider).build();
        Runtime.getRuntime().addShutdownHook(new Thread(() -> {
            otel.close();
            profiler.close();
        }));

        Tracer tracer = otel.getTracer("rideshare");
        OrderService orderService = new OrderService(tracer);

        HttpServer server = HttpServer.create(new InetSocketAddress(5000), 0);
        server.setExecutor(Executors.newFixedThreadPool(8));
        server.createContext("/bike", exchange -> order(tracer, exchange, () -> orderService.findNearestVehicle(1, "bike")));
        server.createContext("/scooter", exchange -> order(tracer, exchange, () -> orderService.findNearestVehicle(2, "scooter")));
        server.createContext("/car", exchange -> order(tracer, exchange, () -> orderService.findNearestVehicle(3, "car")));
        server.start();
        System.out.println("rideshare listening on :5000");
    }

    private static void order(Tracer tracer, HttpExchange exchange, Runnable handler) throws IOException {
        Span span = tracer.spanBuilder("GET " + exchange.getRequestURI().getPath())
                .setSpanKind(SpanKind.SERVER)
                .startSpan();
        try (Scope ignored = span.makeCurrent()) {
            handler.run();
            byte[] body = "ordered\n".getBytes(StandardCharsets.UTF_8);
            exchange.sendResponseHeaders(200, body.length);
            try (OutputStream os = exchange.getResponseBody()) {
                os.write(body);
            }
        } finally {
            span.end();
        }
    }

    private static String env(String key, String fallback) {
        String value = System.getenv(key);
        return value == null || value.isEmpty() ? fallback : value;
    }
}
