package bus

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/nglong14/CodeDuel/internal/proto"
)

func TestHeaderValueMatchesNonCanonicalKeys(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers nats.Header
	}{
		{name: "lowercase", headers: nats.Header{"traceparent": {"lower"}}},
		{name: "mixed case", headers: nats.Header{"TraceParent": {"mixed"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := headerValue(tc.headers, proto.HeaderTraceparent); got == "" {
				t.Fatal("case-insensitive header lookup returned empty value")
			}
		})
	}
}

func TestMoveDeadLetterRejectsInvalidAdvisory(t *testing.T) {
	b := &JetStream{}
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{name: "malformed JSON", payload: "{"},
		{name: "wrong stream", payload: `{"stream":"OTHER","consumer":"judge","stream_seq":1,"deliveries":1}`},
		{name: "wrong consumer", payload: `{"stream":"SUBMISSIONS","consumer":"other","stream_seq":1,"deliveries":1}`},
		{name: "missing sequence", payload: `{"stream":"SUBMISSIONS","consumer":"judge","deliveries":1}`},
		{name: "missing attempts", payload: `{"stream":"SUBMISSIONS","consumer":"judge","stream_seq":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := b.moveDeadLetter(context.Background(), []byte(tc.payload), nil)
			if !errors.Is(err, errInvalidAdvisory) {
				t.Fatalf("moveDeadLetter(%s) error = %v, want %v", tc.payload, err, errInvalidAdvisory)
			}
		})
	}
}
