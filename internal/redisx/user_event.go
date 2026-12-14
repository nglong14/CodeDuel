package redisx

import (
	"context"
	"encoding/json"
	"errors"

	"go.opentelemetry.io/otel/propagation"

	"github.com/nglong14/CodeDuel/internal/telemetry"
)

const userEventVersion = 1

// The byte payload preserves the producer's exact client message across the envelope.
type userEvent struct {
	Version int             `json:"codeduel_event_version"`
	Payload []byte          `json:"payload"`
	Trace   json.RawMessage `json:"trace"`
}

func EncodeUserEvent(ctx context.Context, payload []byte) ([]byte, error) {
	carrier := telemetry.Inject(ctx)
	if len(carrier) == 0 {
		return payload, nil
	}
	fields, err := json.Marshal(carrier)
	if err != nil {
		return nil, err
	}
	return json.Marshal(userEvent{Version: userEventVersion, Payload: payload, Trace: fields})
}

// DecodeUserEvent also accepts the raw client messages used by legacy publishers.
func DecodeUserEvent(ctx context.Context, raw []byte) (context.Context, []byte, bool, error) {
	var event userEvent
	err := json.Unmarshal(raw, &event)
	if event.Version == 0 {
		return ctx, raw, false, nil
	}
	if err != nil || event.Version != userEventVersion || len(event.Payload) == 0 {
		return ctx, nil, false, errors.New("invalid user event envelope")
	}
	var fields propagation.MapCarrier
	if err := json.Unmarshal(event.Trace, &fields); err == nil {
		ctx = telemetry.Extract(ctx, fields)
	}
	return ctx, event.Payload, true, nil
}
