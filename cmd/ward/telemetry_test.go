package main

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var (
	landSpans = tracetest.NewInMemoryExporter()
	traceOnce sync.Once
	// spanEnded runs after the exporter holds a span that ended: ward reports the end of a land before the span of its run ends.
	spanEnded atomic.Pointer[func()]
)

type signalExporter struct{ *tracetest.InMemoryExporter }

func (e signalExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.InMemoryExporter.ExportSpans(ctx, spans)
	if f := spanEnded.Load(); f != nil {
		(*f)()
	}
	return err
}

func traceInMemory() {
	traceOnce.Do(func() {
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(signalExporter{landSpans})))
	})
}

// checkLandSpans fails the test unless the land with id l recorded its request, queue and step spans.
func (h *harness) checkLandSpans(l string) {
	h.t.Helper()
	wake := func() { h.note("span", "") }
	spanEnded.Store(&wake)
	defer spanEnded.Store(nil)
	h.waitFor("the span of the run", func() bool {
		for _, s := range landSpans.GetSpans() {
			for _, kv := range s.Attributes {
				if s.Name == "ward.land.train" && kv.Key == "land_id" && kv.Value.AsString() == l {
					return true
				}
			}
		}
		return false
	})
	var run, runTrace string
	for _, s := range landSpans.GetSpans() {
		for _, kv := range s.Attributes {
			if kv.Key == "land_id" && kv.Value.AsString() == l && s.Name == "ward.land.train" {
				run, runTrace = s.SpanContext.SpanID().String(), s.SpanContext.TraceID().String()
			}
		}
	}
	got := map[string]string{}
	for _, s := range landSpans.GetSpans() {
		if s.SpanContext.TraceID().String() == runTrace || s.Name == "ward.land.enqueue" || s.Name == "ward.serve POST /v1/lands" {
			got[s.Name] = s.Parent.SpanID().String()
		}
	}
	for _, name := range []string{"ward.serve POST /v1/lands", "ward.land.enqueue", "ward.land.train"} {
		if _, ok := got[name]; !ok {
			h.t.Errorf("no span %q", name)
		}
	}
	for _, name := range []string{"ward.land.trial", "ward.land.send"} {
		if run == "" || got[name] != run {
			h.t.Errorf("span %q has parent %q, want the run %q", name, got[name], run)
		}
	}
}
