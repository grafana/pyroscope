package org.example.rideshare;

import jdk.jfr.consumer.RecordedFrame;
import jdk.jfr.consumer.RecordedStackTrace;

import java.time.Instant;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;

public class PprofBuilder {

    private record SampleKey(List<Long> locations, String spanId) {
    }

    private final long periodNanos;
    private final List<String> strings = new ArrayList<>(List.of(""));
    private final Map<String, Long> stringIds = new HashMap<>(Map.of("", 0L));
    private final Map<String, Long> functionIds = new LinkedHashMap<>();
    private final Map<List<Long>, Long> locationIds = new LinkedHashMap<>();
    private final Map<SampleKey, Long> samples = new LinkedHashMap<>();

    public PprofBuilder(long periodNanos) {
        this.periodNanos = periodNanos;
    }

    public void addSample(RecordedStackTrace stackTrace, String spanId) {
        List<Long> locations = new ArrayList<>();
        for (RecordedFrame frame : stackTrace.getFrames()) {
            String function = frame.getMethod().getType().getName() + "." + frame.getMethod().getName();
            long functionId = functionIds.computeIfAbsent(function, f -> (long) functionIds.size() + 1);
            long line = Math.max(frame.getLineNumber(), 0);
            locations.add(locationIds.computeIfAbsent(List.of(functionId, line), l -> (long) locationIds.size() + 1));
        }
        samples.merge(new SampleKey(locations, spanId), periodNanos, Long::sum);
    }

    public boolean isEmpty() {
        return samples.isEmpty();
    }

    public byte[] encode(Instant from, Instant to) {
        long cpu = string("cpu");
        long nanoseconds = string("nanoseconds");
        long spanIdKey = string("span_id");

        ProtoWriter profile = new ProtoWriter();
        profile.message(1, new ProtoWriter().uint64(1, cpu).uint64(2, nanoseconds));
        for (Map.Entry<SampleKey, Long> sample : samples.entrySet()) {
            ProtoWriter s = new ProtoWriter()
                    .packed(1, sample.getKey().locations())
                    .packed(2, List.of(sample.getValue()));
            if (sample.getKey().spanId() != null) {
                s.message(3, new ProtoWriter().uint64(1, spanIdKey).uint64(2, string(sample.getKey().spanId())));
            }
            profile.message(2, s);
        }
        profile.message(3, new ProtoWriter().uint64(1, 1).bool(7, true));
        for (Map.Entry<List<Long>, Long> location : locationIds.entrySet()) {
            profile.message(4, new ProtoWriter()
                    .uint64(1, location.getValue())
                    .uint64(2, 1)
                    .message(4, new ProtoWriter()
                            .uint64(1, location.getKey().get(0))
                            .uint64(2, location.getKey().get(1))));
        }
        for (Map.Entry<String, Long> function : functionIds.entrySet()) {
            long name = string(function.getKey());
            profile.message(5, new ProtoWriter().uint64(1, function.getValue()).uint64(2, name).uint64(3, name));
        }
        for (String s : strings) {
            profile.string(6, s);
        }
        profile.uint64(9, toNanos(from));
        profile.uint64(10, toNanos(to) - toNanos(from));
        profile.message(11, new ProtoWriter().uint64(1, cpu).uint64(2, nanoseconds));
        profile.uint64(12, periodNanos);
        return profile.toByteArray();
    }

    private long string(String s) {
        Objects.requireNonNull(s);
        return stringIds.computeIfAbsent(s, k -> {
            strings.add(k);
            return (long) strings.size() - 1;
        });
    }

    private static long toNanos(Instant t) {
        return t.getEpochSecond() * 1_000_000_000L + t.getNano();
    }
}
