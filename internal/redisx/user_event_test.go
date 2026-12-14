package redisx

import (
	"bytes"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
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
	gotCtx, gotPayload, wrapped, err := DecodeUserEvent(t.Context(), raw)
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
			gotCtx, payload, wrapped, err := DecodeUserEvent(ctx, []byte(tt.raw))
			if err != nil || wrapped != tt.wrapped || string(payload) != "{}" || trace.SpanContextFromContext(gotCtx).IsValid() {
				t.Fatalf("decoded payload = %q, wrapped %t, context %v, error %v", payload, wrapped, gotCtx, err)
			}
		})
	}
}
