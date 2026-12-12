package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestTraceKeepsRouteAndCorrelationWithoutRawReferences(t *testing.T) {
	export := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(export))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /example/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, span := Start(r.Context(), "stripe.inbox.accept")
		InboxCorrelation(span, r.PathValue("id"))
		span.End()
		w.WriteHeader(http.StatusNoContent)
	})
	HTTP(mux).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/example/evt_fixture", nil))
	spans := export.GetSpans()
	if len(spans) != 2 || spans[0].Parent.SpanID() != spans[1].SpanContext.SpanID() {
		t.Fatalf("expected API parent and operation span, got %d", len(spans))
	}
	if attrs := spans[1].Attributes; len(attrs) != 1 || attrs[0].Value.AsString() != "GET /example/{id}" {
		t.Fatalf("unexpected HTTP trace attributes: %v", attrs)
	}
	if attrs := spans[0].Attributes; len(attrs) != 1 || len(attrs[0].Value.AsString()) != 64 {
		t.Fatalf("unexpected operation trace attributes: %v", attrs)
	}
}
