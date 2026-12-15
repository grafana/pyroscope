package org.example.rideshare;

import io.opentelemetry.api.trace.Span;
import io.opentelemetry.api.trace.Tracer;
import io.opentelemetry.context.Scope;

import java.time.Duration;

public class OrderService {

    private static final Duration OP_DURATION = Duration.ofMillis(200);

    private static volatile long sink;

    private final Tracer tracer;

    public OrderService(Tracer tracer) {
        this.tracer = tracer;
    }

    public void findNearestVehicle(int searchRadius, String vehicle) {
        Span span = tracer.spanBuilder("findNearestVehicle").setAttribute("vehicle", vehicle).startSpan();
        try (Scope ignored = span.makeCurrent()) {
            burnCpu(OP_DURATION.multipliedBy(searchRadius));
            if (vehicle.equals("car")) {
                checkDriverAvailability(searchRadius);
            }
        } finally {
            span.end();
        }
    }

    private void checkDriverAvailability(int searchRadius) {
        Span span = tracer.spanBuilder("checkDriverAvailability").startSpan();
        try (Scope ignored = span.makeCurrent()) {
            burnCpu(OP_DURATION.multipliedBy(searchRadius));
        } finally {
            span.end();
        }
    }

    private static void burnCpu(Duration duration) {
        long end = System.nanoTime() + duration.toNanos();
        long acc = 0;
        while (System.nanoTime() < end) {
            for (int i = 0; i < 1_000_000; i++) {
                acc = acc * 31 + i;
            }
        }
        sink = acc;
    }
}
