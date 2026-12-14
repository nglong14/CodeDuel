package gateway

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/redisx"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

func userChannel(userID uuid.UUID) string {
	return redisx.UserChannel(userID)
}

func subscribeUser(ctx context.Context, rdb *redis.Client, userID uuid.UUID) (*redis.PubSub, error) {
	sub := rdb.Subscribe(ctx, userChannel(userID))
	if _, err := sub.Receive(ctx); err != nil {
		_ = sub.Close()
		return nil, fmt.Errorf("subscribe user channel: %w", err)
	}
	return sub, nil
}

func fanout(ch <-chan *redis.Message, c *conn) {
	for msg := range ch {
		ctx, payload, wrapped, err := redisx.DecodeUserEvent(c.ctx, []byte(msg.Payload))
		if err != nil {
			c.logger.Warn("discard invalid user event", "err", err)
			continue
		}
		c.deliveryMu.Lock()
		if wrapped {
			_, span := telemetry.Tracer.Start(ctx, "gateway.result.enqueue", trace.WithSpanKind(trace.SpanKindConsumer))
			if !c.Send(payload) {
				span.SetStatus(codes.Error, "websocket queue unavailable")
			}
			span.End()
		} else {
			c.Send(payload)
		}
		c.deliveryMu.Unlock()
	}
}
