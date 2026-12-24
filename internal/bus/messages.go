// Package bus defines the messaging data shared by service roles and transport adapters.
package bus

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/propagation"

	"github.com/nglong14/CodeDuel/internal/proto"
)

// JudgeJob identifies durable work separately from its opaque delivery handle.
// Malformed deliveries retain their handle so the consumer can finalize them.
type JudgeJob struct {
	DeliveryID   string
	SubmissionID uuid.UUID
	DecodeErr    error
	Trace        propagation.MapCarrier
}

// Notification carries a logical event and the users who should receive it.
type Notification struct {
	Recipients []uuid.UUID
	Event      proto.Event
}

type PublishNotification func(context.Context, Notification) error

// ClientNotification carries notifications whose broker contracts have yet
// to be defined (match_end and matchmaking errors).
func ClientNotification(recipient uuid.UUID, typ string, data any) (Notification, error) {
	payload, err := proto.Encode(typ, data)
	if err != nil {
		return Notification{}, err
	}
	return Notification{
		Recipients: []uuid.UUID{recipient},
		Event:      proto.Event{Name: typ, Payload: payload},
	}, nil
}

// ClientPayload translates broker contracts to the existing WebSocket protocol.
func (n Notification) ClientPayload() ([]byte, error) {
	switch n.Event.Name {
	case proto.EventMatchCreatedV1:
		data, err := proto.DecodeMatchCreatedV1(n.Event)
		if err != nil {
			return nil, err
		}
		return proto.Encode(proto.TypeMatchStart, data.MatchStartData)
	case proto.EventJudgeCompletedV1:
		data, err := proto.DecodeJudgeCompletedV1(n.Event)
		if err != nil {
			return nil, err
		}
		return proto.Encode(proto.TypeResult, data.ResultData)
	case proto.TypeMatchEnd, proto.TypeError:
		return n.Event.Payload, nil
	default:
		return nil, fmt.Errorf("unsupported notification event %q", n.Event.Name)
	}
}

// UserDelivery contains a client-ready message and its optional trace metadata.
type UserDelivery struct {
	Payload   []byte
	Trace     propagation.MapCarrier
	Traced    bool
	DecodeErr error
}

type UserSubscription interface {
	Messages() <-chan UserDelivery
	Close() error
}

type SubscribeUser func(context.Context, uuid.UUID) (UserSubscription, error)
