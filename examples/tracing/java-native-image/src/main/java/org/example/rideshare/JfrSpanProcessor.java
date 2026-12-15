package org.example.rideshare;

import io.opentelemetry.api.trace.SpanContext;
import io.opentelemetry.context.Context;
import io.opentelemetry.sdk.trace.ReadWriteSpan;
import io.opentelemetry.sdk.trace.ReadableSpan;
import io.opentelemetry.sdk.trace.SpanProcessor;
import jdk.jfr.Event;
import jdk.jfr.Label;
import jdk.jfr.Name;
import jdk.jfr.StackTrace;

public class JfrSpanProcessor implements SpanProcessor {

    static final String PROFILE_ID_ATTRIBUTE = "pyroscope.profile.id";

    @Name("org.example.rideshare.SpanStart")
    @Label("Span Start")
    @StackTrace(false)
    static class SpanStartEvent extends Event {
        @Label("Span ID")
        String spanId;
    }

    @Name("org.example.rideshare.SpanEnd")
    @Label("Span End")
    @StackTrace(false)
    static class SpanEndEvent extends Event {
        @Label("Span ID")
        String spanId;
    }

    @Override
    public void onStart(Context parentContext, ReadWriteSpan span) {
        if (!isLocalRoot(span)) {
            return;
        }
        String spanId = span.getSpanContext().getSpanId();
        span.setAttribute(PROFILE_ID_ATTRIBUTE, spanId);
        SpanStartEvent event = new SpanStartEvent();
        event.spanId = spanId;
        event.commit();
    }

    @Override
    public boolean isStartRequired() {
        return true;
    }

    @Override
    public void onEnd(ReadableSpan span) {
        if (!isLocalRoot(span)) {
            return;
        }
        SpanEndEvent event = new SpanEndEvent();
        event.spanId = span.getSpanContext().getSpanId();
        event.commit();
    }

    @Override
    public boolean isEndRequired() {
        return true;
    }

    private static boolean isLocalRoot(ReadableSpan span) {
        SpanContext parent = span.getParentSpanContext();
        return !parent.isValid() || parent.isRemote();
    }
}
