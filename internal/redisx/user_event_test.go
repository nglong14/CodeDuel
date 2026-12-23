package redisx

import (
	"bytes"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/telemetry"
)

func TestUserEventPropagation(t *testing.T) {
	provider := sdktrace.NewTracerProvider()
	ctx, span := provider.Tracer("test").Start(t.Context(), "publish")
	defer span.End()
	payload := []byte(`{ "type": "result", "data": {} }`)
	raw, err := EncodeUserEvent(ctx, payload)
	if err != nil {
		t.Fatal(err)
	}
	delivery := decodeUserDelivery(raw)
	gotCtx := telemetry.Extract(t.Context(), delivery.Trace)
	gotPayload, wrapped, err := delivery.Payload, delivery.Traced, delivery.DecodeErr
	if err != nil || !wrapped || !bytes.Equal(gotPayload, payload) {
		t.Fatalf("decoded user event = %q, wrapped %t, error %v", gotPayload, wrapped, err)
	}
	gotParent := trace.SpanContextFromContext(gotCtx)
	wantParent := span.SpanContext()
	if !gotParent.IsRemote() || gotParent.TraceID() != wantParent.TraceID() || gotParent.SpanID() != wantParent.SpanID() {
		t.Fatalf("got parent %v, want remote copy of %v", gotParent, wantParent)
	}
}

func TestUserEventWithMissingOrInvalidTrace(t *testing.T) {
	for _, tt := range []struct {
		name    string
		raw     string
		wrapped bool
	}{
		{"legacy", "{}", false},
		{"missing trace", `{"codeduel_event_version":1,"payload":"e30="}`, true},
		{"invalid trace parent", `{"codeduel_event_version":1,"payload":"e30=","trace":{"traceparent":"bad"}}`, true},
		{"invalid trace field", `{"codeduel_event_version":1,"payload":"e30=","trace":{"traceparent":42}}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			delivery := decodeUserDelivery([]byte(tt.raw))
			gotCtx := telemetry.Extract(ctx, delivery.Trace)
			payload, wrapped, err := delivery.Payload, delivery.Traced, delivery.DecodeErr
			if err != nil || wrapped != tt.wrapped || string(payload) != "{}" || trace.SpanContextFromContext(gotCtx).IsValid() {
				t.Fatalf("decoded payload = %q, wrapped %t, context %v, error %v", payload, wrapped, gotCtx, err)
			}
		})
	}
}
