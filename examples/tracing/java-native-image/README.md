# Span Profiles for a GraalVM Native Image with JFR

The [Java span profiles integration](https://github.com/grafana/otel-profiling-java) relies on async-profiler,
which runs inside a HotSpot JVM. A GraalVM Native Image has no HotSpot, but it supports JFR when built with
`--enable-monitoring=jfr`. This example links trace spans to profiles using only JFR.

The docker compose consists of:
- The Rideshare app, compiled to a native image
- A load generator
- Tempo
- Pyroscope
- Grafana

### How it works

1. [`JfrSpanProcessor`](src/main/java/org/example/rideshare/JfrSpanProcessor.java), an OpenTelemetry SDK
   `SpanProcessor`, sets the `pyroscope.profile.id` attribute on every local root span to the span's ID.
   It also records custom `SpanStart` and `SpanEnd` JFR events on the thread that runs the span.
2. A JFR recording samples CPU with the standard `jdk.ExecutionSample` event every 10ms.
3. Every 10 seconds, [`SpanProfiler`](src/main/java/org/example/rideshare/SpanProfiler.java) reads the
   recording and gives each sample the span that was active on its thread at that time.
4. It builds a pprof profile with a `span_id` label on each sample (the 16-character hex span ID) and
   sends it to Pyroscope's push API.

Standard JFR events carry no span context, so a `LabelsSnapshot` sent with a JFR upload can't attach span IDs
to individual samples. That is why the samples are converted to pprof in the application.

### Build and run

```shell
# (optionally) pull latest pyroscope and grafana images:
docker pull grafana/pyroscope:latest
docker pull grafana/grafana:latest

# build and run the example
docker compose up --build
```

Navigate to the [Explore page](http://localhost:3000/explore?schemaVersion=1&panes=%7B%22f36%22:%7B%22datasource%22:%22tempo%22,%22queries%22:%5B%7B%22refId%22:%22A%22,%22datasource%22:%7B%22type%22:%22tempo%22,%22uid%22:%22tempo%22%7D,%22queryType%22:%22traceqlSearch%22,%22limit%22:20,%22tableType%22:%22traces%22,%22filters%22:%5B%7B%22id%22:%22e73a615e%22,%22operator%22:%22%3D%22,%22scope%22:%22span%22%7D,%7B%22id%22:%22service-name%22,%22tag%22:%22service.name%22,%22operator%22:%22%3D%22,%22scope%22:%22resource%22,%22value%22:%5B%22rideshare.java.native-image.app%22%5D,%22valueType%22:%22string%22%7D%5D%7D%5D,%22range%22:%7B%22from%22:%22now-15m%22,%22to%22:%22now%22%7D%7D%7D&orgId=1),
select a trace and click on the root span. It shows a "Profiles for this span" button and the span's flame graph.

The Tempo data source is configured the same way as in the [Java example](../java/README.md#grafana-tempo-configuration).

### Notes

- Only local root spans get a profile, like the default in otel-profiling-java. The root span's flame graph
  covers the whole request, including its child spans.
- Samples are matched to spans by thread. Work handed off to another thread isn't attributed to the span.
- `jdk.ExecutionSample` only samples threads running Java code, so CPU time spent in native code doesn't
  show up.
- Grafana looks for profiles from 30 seconds before to 30 seconds after the span, so keep the upload interval
  well below 30 seconds.
- With GraalVM CE 25.0.2, `RecordingStream` delivered `jdk.ExecutionSample` events without stack traces in a
  native image, so this example reads a stopped copy of the recording instead.
