package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Setup configures an opt-in process-local export. Spans never leave the
// process through an exporter connection and have a bounded queue.
func Setup(service string) (func(), error) {
	if os.Getenv("PAYPROOF_TRACE_STDERR") != "1" {
		return func() {}, nil
	}
	exporter, err := stdouttrace.New(stdouttrace.WithWriter(os.Stderr))
	if err != nil {
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", service))),
		sdktrace.WithBatcher(exporter, sdktrace.WithMaxQueueSize(256)),
	)
	otel.SetTracerProvider(provider)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := provider.Shutdown(ctx); err != nil {
			log.Print("PayProof trace export shutdown exceeded its deadline")
		}
	}, nil
}

func Start(ctx context.Context, operation string) (context.Context, trace.Span) {
	return otel.Tracer("payproof").Start(ctx, operation)
}

func HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("payproof").Start(r.Context(), "http.request", trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		observed := r.WithContext(ctx)
		next.ServeHTTP(w, observed)
		if observed.Pattern != "" {
			span.SetAttributes(attribute.String("http.route", observed.Pattern))
		}
	})
}

// InboxCorrelation links local acceptance and worker traces without storing a
// provider identifier in exported attributes. Retries hash to the same value.
func InboxCorrelation(span trace.Span, providerEventID string) {
	if span.IsRecording() && providerEventID != "" {
		digest := sha256.Sum256([]byte("stripe-inbox/" + providerEventID))
		span.SetAttributes(attribute.String("payproof.inbox.event_digest", hex.EncodeToString(digest[:])))
	}
}
