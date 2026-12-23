package gateway

import (
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

func fanout(ch <-chan bus.UserDelivery, c *conn) {
	for msg := range ch {
		if msg.DecodeErr != nil {
			c.logger.Warn("discard invalid user event", "err", msg.DecodeErr)
			continue
		}
		c.deliveryMu.Lock()
		if msg.Traced {
			ctx := telemetry.Extract(c.ctx, msg.Trace)
			_, span := telemetry.Tracer.Start(ctx, "gateway.result.enqueue", trace.WithSpanKind(trace.SpanKindConsumer))
			if !c.Send(msg.Payload) {
				span.SetStatus(codes.Error, "websocket queue unavailable")
			}
			span.End()
		} else {
			c.Send(msg.Payload)
		}
		c.deliveryMu.Unlock()
	}
}
