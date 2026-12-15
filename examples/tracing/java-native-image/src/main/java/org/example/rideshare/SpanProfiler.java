package org.example.rideshare;

import jdk.jfr.Recording;
import jdk.jfr.consumer.RecordedEvent;
import jdk.jfr.consumer.RecordedStackTrace;
import jdk.jfr.consumer.RecordedThread;
import jdk.jfr.consumer.RecordingFile;

import java.io.IOException;
import java.io.InputStream;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.StandardCopyOption;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;

public class SpanProfiler implements AutoCloseable {

    private static final String EXECUTION_SAMPLE = "jdk.ExecutionSample";
    private static final String SPAN_START = "org.example.rideshare.SpanStart";
    private static final String SPAN_END = "org.example.rideshare.SpanEnd";
    private static final Duration LAG = Duration.ofSeconds(2);

    private final PyroscopeClient client;
    private final Duration samplingPeriod;
    private final Duration uploadInterval;
    private final Recording recording = new Recording();
    private final ScheduledExecutorService uploader = Executors.newSingleThreadScheduledExecutor(r -> {
        Thread t = new Thread(r, "span-profiler-upload");
        t.setDaemon(true);
        return t;
    });

    private final Map<Long, String> spanByThread = new HashMap<>();
    private final Map<String, Long> threadBySpan = new HashMap<>();
    private Path snapshot;
    private Instant windowStart;

    public SpanProfiler(PyroscopeClient client, Duration samplingPeriod, Duration uploadInterval) {
        this.client = client;
        this.samplingPeriod = samplingPeriod;
        this.uploadInterval = uploadInterval;
    }

    public void start() throws IOException {
        snapshot = Files.createTempFile("span-profiler", ".jfr");
        recording.enable(EXECUTION_SAMPLE).withPeriod(samplingPeriod).withStackTrace();
        recording.enable(JfrSpanProcessor.SpanStartEvent.class);
        recording.enable(JfrSpanProcessor.SpanEndEvent.class);
        recording.setToDisk(true);
        recording.setMaxAge(Duration.ofMinutes(1));
        windowStart = Instant.now();
        recording.start();
        uploader.scheduleAtFixedRate(this::uploadSafely, uploadInterval.toMillis(), uploadInterval.toMillis(), TimeUnit.MILLISECONDS);
    }

    private void uploadSafely() {
        try {
            upload();
        } catch (Exception e) {
            System.err.println("span profiler upload failed: " + e);
        }
    }

    private void upload() throws Exception {
        Instant from = windowStart;
        Instant to = Instant.now().minus(LAG);
        windowStart = to;

        List<RecordedEvent> events = readEvents(from, to);
        events.sort(Comparator.comparing(RecordedEvent::getStartTime));

        PprofBuilder profile = new PprofBuilder(samplingPeriod.toNanos());
        for (RecordedEvent event : events) {
            switch (event.getEventType().getName()) {
                case SPAN_START -> spanStarted(event.getThread().getJavaThreadId(), event.getString("spanId"));
                case SPAN_END -> spanEnded(event.getString("spanId"));
                case EXECUTION_SAMPLE -> {
                    RecordedThread thread = event.getThread("sampledThread");
                    RecordedStackTrace stackTrace = event.getStackTrace();
                    if (thread != null && stackTrace != null) {
                        profile.addSample(stackTrace, spanByThread.get(thread.getJavaThreadId()));
                    }
                }
                default -> {
                }
            }
        }
        if (!profile.isEmpty()) {
            client.push(profile.encode(from, to));
        }
    }

    private List<RecordedEvent> readEvents(Instant from, Instant to) throws IOException {
        try (Recording copy = recording.copy(true); InputStream in = copy.getStream(from, to)) {
            if (in == null) {
                return new ArrayList<>();
            }
            Files.copy(in, snapshot, StandardCopyOption.REPLACE_EXISTING);
        }
        List<RecordedEvent> events = new ArrayList<>();
        try (RecordingFile file = new RecordingFile(snapshot)) {
            while (file.hasMoreEvents()) {
                RecordedEvent event = file.readEvent();
                Instant t = event.getStartTime();
                if (!t.isBefore(from) && t.isBefore(to)) {
                    events.add(event);
                }
            }
        }
        return events;
    }

    private void spanStarted(long threadId, String spanId) {
        String previous = spanByThread.put(threadId, spanId);
        if (previous != null) {
            threadBySpan.remove(previous);
        }
        threadBySpan.put(spanId, threadId);
    }

    private void spanEnded(String spanId) {
        Long threadId = threadBySpan.remove(spanId);
        if (threadId != null) {
            spanByThread.remove(threadId, spanId);
        }
    }

    @Override
    public void close() {
        uploader.shutdown();
        recording.close();
    }
}
